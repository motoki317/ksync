package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/kustomize/api/konfig"
	"sigs.k8s.io/yaml"
)

type Config struct {
	// AllowedContexts accepts literal context names and path.Match globs. Keep globs narrow:
	// a wildcard can admit contexts the operator never intended to target.
	AllowedContexts []string `json:"allowedContexts"`
	// ImageLoad imports images into a separate cluster store. Omit it for a shared daemon.
	ImageLoad   ImageLoad    `json:"imageLoad,omitempty"`
	BuildGroups []BuildGroup `json:"buildGroups,omitempty"`
	Apps        []App        `json:"apps"`

	baseDir string
}

// Dir is the absolute config directory used for ${KSYNC_WORKDIR} in patches.
func (c *Config) Dir() string { return c.baseDir }

// ImageLoad runs serial batches via sh -c. The command must load every newline-separated
// ref in $KSYNC_IMAGES. $KSYNC_IMAGE holds the first ref.
type ImageLoad struct {
	Command string `json:"command"`
}

type BuildGroup struct {
	Name string `json:"name"`
	// Command runs via sh -c in the shared build context. It must produce every temporary ref
	// in the newline-separated $KSYNC_IMAGES, which includes only dirty group members.
	Command string `json:"command"`
	// Parallel allows this group’s command to overlap across apps. Leave it false unless
	// the command can safely run alongside another invocation of itself.
	Parallel bool `json:"parallel,omitempty"`
}

type App struct {
	// Name defaults to the path basename and must be a valid Kubernetes tracking label value.
	Name string `json:"name,omitempty"`
	// Path is relative to the config directory unless absolute.
	Path string `json:"path"`
	// Namespace applies to resources without a rendered namespace.
	Namespace       string `json:"namespace,omitempty"`
	CreateNamespace bool   `json:"createNamespace,omitempty"`
	// Needs lists apps that must be synced before this one.
	Needs    []string `json:"needs,omitempty"`
	Profiles []string `json:"profiles,omitempty"`
	Build    []Build  `json:"build,omitempty"`
	// Patches set environment-specific fields after render and before image injection.
	Patches []Patch `json:"patches,omitempty"`
	// ClientRender keeps cluster capabilities but skips server-side dry-run and Helm lookup.
	// Use it when a chart ships both a CRD and resources that need that CRD to exist.
	ClientRender bool `json:"clientRender,omitempty"`
}

// PatchTarget must match exactly one object by literal kind and name. Empty group, version
// or namespace matches any. Namespace matches the rendered value, not the sync default.
type PatchTarget struct {
	Group     string `json:"group,omitempty"`
	Version   string `json:"version,omitempty"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
}

// Patch holds inline RFC 6902 ops in YAML or JSON. At sync, only value strings expand
// environment variables and ${KSYNC_WORKDIR}. Undefined variables need a default.
type Patch struct {
	Target PatchTarget `json:"target"`
	Patch  string      `json:"patch"`
}

type BuildRef struct {
	App   string
	Index int
	Image string
}

type Build struct {
	// Image must match the rendered image name without a tag or digest.
	Image string `json:"image"`
	// Name labels this build in the picker and progress output. It defaults to the image’s
	// last path segment and must be unique within the app.
	Name string `json:"name,omitempty"`
	// Context resolves relative to the config directory.
	Context string `json:"context"`
	// Dockerfile resolves relative to Context and defaults to "Dockerfile". Command ignores it.
	Dockerfile string `json:"dockerfile,omitempty"`
	// Watch narrows the watched paths within Context. By default the whole context is
	// watched except for ignored paths.
	Watch []string `json:"watch,omitempty"`
	// WatchIgnore uses .dockerignore patterns relative to Context. Unlike .dockerignore,
	// it lets Docker COPY build outputs without their writes triggering another build.
	WatchIgnore []string `json:"watchIgnore,omitempty"`
	// Command runs via sh -c in Context instead of docker build. It must leave
	// $KSYNC_IMAGE in the local daemon.
	Command string `json:"command,omitempty"`
	// Group delegates the build to the named bulk command. Set neither Command nor
	// Dockerfile for a group member. Context and Watch still determine what dirties it.
	Group string `json:"group,omitempty"`
}

// BuildBatches takes valid indices into a.Build. Ungrouped entries build alone,
// group members build together, and the first occurrence sets batch order.
func (a *App) BuildBatches(indices []int) [][]int {
	var batches [][]int
	groupAt := make(map[string]int)
	for _, j := range indices {
		g := a.Build[j].Group
		if g == "" {
			batches = append(batches, []int{j})
			continue
		}
		if at, ok := groupAt[g]; ok {
			batches[at] = append(batches[at], j)
			continue
		}
		groupAt[g] = len(batches)
		batches = append(batches, []int{j})
	}
	return batches
}

// Load validates the config and checks app and build inputs on disk.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("no config file at %s — create a ksync.yaml here, or pass -f <path>; run 'ksync help config' for the format", path)
		}
		return nil, err
	}
	baseDir, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	cfg, err := Parse(data, baseDir)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var errs []error
	for i, app := range cfg.Apps {
		if !hasKustomizationFile(app.Path) {
			errs = append(errs, fmt.Errorf("apps[%d] (%s): no kustomization file in %s", i, app.Name, app.Path))
		}
		for j, b := range app.Build {
			where := fmt.Sprintf("apps[%d] (%s) build[%d]", i, app.Name, j)
			if st, err := os.Stat(b.Context); err != nil || !st.IsDir() {
				errs = append(errs, fmt.Errorf("%s: build context %s is not a directory", where, b.Context))
				continue
			}
			if b.Command == "" && b.Group == "" {
				if st, err := os.Stat(b.Dockerfile); err != nil || st.IsDir() {
					errs = append(errs, fmt.Errorf("%s: no Dockerfile at %s (set dockerfile: or command:)", where, b.Dockerfile))
				}
			}
		}
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("%s: %w", path, multiErr(errs))
	}
	return cfg, nil
}

type multiErr []error

func (m multiErr) Error() string {
	if len(m) == 1 {
		return m[0].Error()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d problems:", len(m))
	for _, e := range m {
		fmt.Fprintf(&b, "\n  - %s", e.Error())
	}
	return b.String()
}

func (m multiErr) Unwrap() []error { return m }

var profileName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]+$`)

// Parse resolves relative paths against baseDir and reports validation errors together.
func Parse(data []byte, baseDir string) (*Config, error) {
	var cfg Config
	if err := yaml.UnmarshalStrict(data, &cfg); err != nil {
		return nil, err
	}
	cfg.baseDir = baseDir

	var errs []error
	if len(cfg.AllowedContexts) == 0 {
		errs = append(errs, errors.New("allowedContexts must list at least one kubectl context"))
	}
	for i, c := range cfg.AllowedContexts {
		if strings.TrimSpace(c) == "" {
			errs = append(errs, fmt.Errorf("allowedContexts[%d]: empty context name", i))
			continue
		}
		if _, err := path.Match(c, ""); err != nil {
			errs = append(errs, fmt.Errorf("allowedContexts[%d] (%q): invalid glob pattern: %v", i, c, err))
		}
	}
	if len(cfg.Apps) == 0 {
		errs = append(errs, errors.New("at least one app is required"))
	}

	names := make(map[string]bool, len(cfg.Apps))
	paths := make(map[string]bool, len(cfg.Apps))
	for i := range cfg.Apps {
		app := &cfg.Apps[i]
		if app.Path == "" {
			errs = append(errs, fmt.Errorf("apps[%d]: path is required", i))
			continue
		}
		if !filepath.IsAbs(app.Path) {
			app.Path = filepath.Join(baseDir, app.Path)
		}
		app.Path = filepath.Clean(app.Path)
		if app.Name == "" {
			app.Name = filepath.Base(app.Path)
		}
		if msgs := validation.IsValidLabelValue(app.Name); len(msgs) > 0 {
			errs = append(errs, fmt.Errorf("apps[%d]: name %q must be a valid Kubernetes label value (it becomes the ksync tracking label): %s",
				i, app.Name, strings.Join(msgs, "; ")))
		}
		if app.CreateNamespace && app.Namespace == "" {
			errs = append(errs, fmt.Errorf("apps[%d] (%s): createNamespace: true requires namespace", i, app.Name))
		}
		if app.Namespace != "" {
			if msgs := validation.IsDNS1123Label(app.Namespace); len(msgs) > 0 {
				errs = append(errs, fmt.Errorf("apps[%d] (%s): namespace %q is not a valid namespace name: %s",
					i, app.Name, app.Namespace, strings.Join(msgs, "; ")))
			}
		}
		profiles := make(map[string]bool, len(app.Profiles))
		for _, p := range app.Profiles {
			if !profileName.MatchString(p) {
				errs = append(errs, fmt.Errorf("apps[%d] (%s): invalid profile %q (must match %s)", i, app.Name, p, profileName))
			}
			if profiles[p] {
				errs = append(errs, fmt.Errorf("apps[%d] (%s): duplicate profile %q; remove the duplicate", i, app.Name, p))
			}
			profiles[p] = true
		}
		for j, p := range app.Patches {
			if err := p.Validate(); err != nil {
				errs = append(errs, fmt.Errorf("apps[%d] (%s) patches[%d]: %w", i, app.Name, j, err))
			}
		}
		if names[app.Name] {
			errs = append(errs, fmt.Errorf("apps[%d]: duplicate name %q", i, app.Name))
		}
		names[app.Name] = true
		if paths[app.Path] {
			errs = append(errs, fmt.Errorf("apps[%d] (%s): duplicate path %q", i, app.Name, app.Path))
		}
		paths[app.Path] = true
	}

	knownGroups := make(map[string]bool, len(cfg.BuildGroups))
	groupContext := make(map[string]string, len(cfg.BuildGroups))
	groupUsed := make(map[string]bool, len(cfg.BuildGroups))
	for i := range cfg.BuildGroups {
		g := &cfg.BuildGroups[i]
		switch {
		case g.Name == "":
			errs = append(errs, fmt.Errorf("buildGroups[%d]: name is required", i))
		case knownGroups[g.Name]:
			errs = append(errs, fmt.Errorf("buildGroups[%d]: duplicate group name %q", i, g.Name))
		default:
			knownGroups[g.Name] = true
		}
		if g.Command == "" {
			errs = append(errs, fmt.Errorf("buildGroups[%d] (%s): command is required (it must produce every $KSYNC_IMAGES ref)", i, g.Name))
		}
	}

	imageOwner := make(map[string]string)
	for i := range cfg.Apps {
		app := &cfg.Apps[i]
		seenNames := make(map[string]bool, len(app.Build))
		for j := range app.Build {
			b := &app.Build[j]
			where := fmt.Sprintf("apps[%d] (%s) build[%d]", i, app.Name, j)
			switch {
			case b.Image == "":
				errs = append(errs, fmt.Errorf("%s: image is required", where))
			case !validImageName(b.Image):
				errs = append(errs, fmt.Errorf("%s: image %q must be the bare image name as the manifests reference it, without a tag or digest (ksync manages the tag)", where, b.Image))
			case imageOwner[b.Image] != "":
				errs = append(errs, fmt.Errorf("%s: image %q already has a build definition under app %q", where, b.Image, imageOwner[b.Image]))
			default:
				imageOwner[b.Image] = app.Name
			}
			if b.Name == "" && b.Image != "" {
				b.Name = imageBaseName(b.Image)
			}
			if b.Name != "" {
				if seenNames[b.Name] {
					errs = append(errs, fmt.Errorf("%s: build name %q is already used in this app (set a distinct name:)", where, b.Name))
				}
				seenNames[b.Name] = true
			}
			if b.Context == "" {
				errs = append(errs, fmt.Errorf("%s: context is required", where))
				continue
			}
			if !filepath.IsAbs(b.Context) {
				b.Context = filepath.Join(baseDir, b.Context)
			}
			b.Context = filepath.Clean(b.Context)
			for k, w := range b.Watch {
				b.Watch[k] = resolveAgainst(b.Context, w)
			}
			if b.Group != "" {
				if b.Command != "" || b.Dockerfile != "" {
					errs = append(errs, fmt.Errorf("%s: a grouped build sets neither command nor dockerfile (group %q builds it)", where, b.Group))
				}
				if !knownGroups[b.Group] {
					errs = append(errs, fmt.Errorf("%s: unknown build group %q (declare it under buildGroups)", where, b.Group))
				} else {
					groupUsed[b.Group] = true
					if prev, ok := groupContext[b.Group]; ok && prev != b.Context {
						errs = append(errs, fmt.Errorf("%s: build group %q mixes contexts %q and %q (its command runs in one directory)", where, b.Group, prev, b.Context))
					}
					groupContext[b.Group] = b.Context
				}
				continue
			}
			if b.Command != "" && b.Dockerfile != "" {
				errs = append(errs, fmt.Errorf("%s: command and dockerfile are mutually exclusive (a command build must produce $KSYNC_IMAGE itself)", where))
			}
			if b.Command == "" && b.Dockerfile == "" {
				b.Dockerfile = "Dockerfile"
			}
			if b.Dockerfile != "" {
				b.Dockerfile = resolveAgainst(b.Context, b.Dockerfile)
			}
		}
	}
	for i := range cfg.BuildGroups {
		if g := cfg.BuildGroups[i]; g.Name != "" && knownGroups[g.Name] && !groupUsed[g.Name] {
			errs = append(errs, fmt.Errorf("buildGroups[%d] (%s): no build entry joins this group", i, g.Name))
		}
	}

	for i := range cfg.Apps {
		app := &cfg.Apps[i]
		seen := make(map[string]bool, len(app.Needs))
		for _, dep := range app.Needs {
			if !names[dep] {
				errs = append(errs, fmt.Errorf("apps[%d] (%s): needs unknown app %q", i, app.Name, dep))
			}
			if seen[dep] {
				errs = append(errs, fmt.Errorf("apps[%d] (%s): duplicate needs entry %q", i, app.Name, dep))
			}
			seen[dep] = true
		}
	}
	if cycle := findCycle(cfg.Apps); cycle != "" {
		errs = append(errs, fmt.Errorf("dependency cycle: %s", cycle))
	}

	if len(errs) > 0 {
		return nil, multiErr(errs)
	}
	return &cfg, nil
}

// SelectContext never consults the host-global current-context. An override must match
// the allowlist. Without one, only a single literal entry identifies a safe target.
func (c *Config) SelectContext(override string) (string, error) {
	allowed := strings.Join(c.AllowedContexts, ", ")
	if override != "" {
		for _, pat := range c.AllowedContexts {
			if ok, _ := path.Match(pat, override); ok {
				return override, nil
			}
		}
		return "", fmt.Errorf("--context %q is not in allowedContexts (%s)", override, allowed)
	}
	if len(c.AllowedContexts) == 1 && !isGlob(c.AllowedContexts[0]) {
		return c.AllowedContexts[0], nil
	}
	if len(c.AllowedContexts) == 1 {
		return "", fmt.Errorf("no kubectl context selected: the sole allowedContexts entry %q is a glob, not a concrete context; pass --context", c.AllowedContexts[0])
	}
	return "", fmt.Errorf("no kubectl context selected: allowedContexts lists %d contexts (%s); pass --context to choose one", len(c.AllowedContexts), allowed)
}

func isGlob(s string) bool {
	return strings.ContainsAny(s, "*?[")
}

// MatchedViaGlob lets the CLI warn when only a pattern admits the selected context.
func (c *Config) MatchedViaGlob(name string) bool {
	if slices.Contains(c.AllowedContexts, name) {
		return false
	}
	for _, pat := range c.AllowedContexts {
		if !isGlob(pat) {
			continue
		}
		if ok, _ := path.Match(pat, name); ok {
			return true
		}
	}
	return false
}

// NeededBuilds includes images from direct needs even when their owners are not selected.
func (c *Config) NeededBuilds(app App) []BuildRef {
	var refs []BuildRef
	for _, name := range app.Needs {
		for _, owner := range c.Apps {
			if owner.Name != name {
				continue
			}
			for i, b := range owner.Build {
				refs = append(refs, BuildRef{App: owner.Name, Index: i, Image: b.Image})
			}
			break
		}
	}
	return refs
}

// Select honors explicit names regardless of profiles. Profile selections must
// include every dependency before a command can touch the cluster.
func (c *Config) Select(names, profiles []string) ([]App, error) {
	byName := make(map[string]App, len(c.Apps))
	for _, app := range c.Apps {
		byName[app.Name] = app
	}
	if len(names) > 0 {
		apps := make([]App, 0, len(names))
		seen := make(map[string]bool)
		for _, name := range names {
			if seen[name] {
				continue
			}
			app, ok := byName[name]
			if !ok {
				return nil, fmt.Errorf("unknown app %q (not declared in the config)", name)
			}
			seen[name] = true
			apps = append(apps, app)
		}
		return apps, nil
	}

	declared := make(map[string]bool)
	var available []string
	for _, app := range c.Apps {
		for _, p := range app.Profiles {
			if !declared[p] {
				declared[p] = true
				available = append(available, p)
			}
		}
	}
	slices.Sort(available)
	active := make(map[string]bool, len(profiles))
	var errs []error
	for _, p := range profiles {
		if active[p] {
			continue
		}
		active[p] = true
		if p != "*" && !declared[p] {
			if len(available) == 0 {
				errs = append(errs, fmt.Errorf("unknown profile %q (no app declares profiles); clear --profile or KSYNC_PROFILES", p))
			} else {
				errs = append(errs, fmt.Errorf("unknown profile %q (declared profiles: %s); choose a declared profile with --profile", p, strings.Join(available, ", ")))
			}
		}
	}
	if len(errs) > 0 {
		return nil, multiErr(errs)
	}

	var apps []App
	selected := make(map[string]bool)
	for _, app := range c.Apps {
		if len(app.Profiles) == 0 || active["*"] || slices.ContainsFunc(app.Profiles, func(p string) bool { return active[p] }) {
			apps = append(apps, app)
			selected[app.Name] = true
		}
	}
	if len(apps) == 0 {
		return nil, fmt.Errorf("no apps selected: every app is in a profile; activate one with --profile (declared profiles: %s)", strings.Join(available, ", "))
	}
	for _, app := range apps {
		for _, dep := range app.Needs {
			if !selected[dep] {
				errs = append(errs, fmt.Errorf("app %q needs %q, which is not selected (its profiles: %s); activate one with --profile", app.Name, dep, strings.Join(byName[dep].Profiles, ", ")))
			}
		}
	}
	if len(errs) > 0 {
		return nil, multiErr(errs)
	}
	return apps, nil
}

// SortByNeeds takes a validated DAG and picks the earliest-declared runnable app at each step.
func SortByNeeds(apps []App) []App {
	indegree := make(map[string]int, len(apps))
	dependents := make(map[string][]string, len(apps))
	for _, a := range apps {
		indegree[a.Name] = 0
	}
	for _, a := range apps {
		for _, dep := range a.Needs {
			if _, ok := indegree[dep]; ok {
				indegree[a.Name]++
				dependents[dep] = append(dependents[dep], a.Name)
			}
		}
	}
	sorted := make([]App, 0, len(apps))
	placed := make(map[string]bool, len(apps))
	for len(sorted) < len(apps) {
		progressed := false
		for _, a := range apps {
			if placed[a.Name] || indegree[a.Name] != 0 {
				continue
			}
			placed[a.Name] = true
			for _, d := range dependents[a.Name] {
				indegree[d]--
			}
			sorted = append(sorted, a)
			progressed = true
			break
		}
		if !progressed {
			return apps
		}
	}
	return sorted
}

func findCycle(apps []App) string {
	byName := make(map[string]*App, len(apps))
	for i := range apps {
		if _, ok := byName[apps[i].Name]; !ok {
			byName[apps[i].Name] = &apps[i]
		}
	}

	const (
		unvisited = 0
		visiting  = 1
		done      = 2
	)
	state := make(map[string]int, len(apps))
	var stack []string

	var visit func(name string) string
	visit = func(name string) string {
		state[name] = visiting
		stack = append(stack, name)
		for _, dep := range byName[name].Needs {
			if _, ok := byName[dep]; !ok {
				continue
			}
			switch state[dep] {
			case visiting:
				for j, n := range stack {
					if n == dep {
						return strings.Join(append(stack[j:], dep), " -> ")
					}
				}
			case unvisited:
				if cycle := visit(dep); cycle != "" {
					return cycle
				}
			}
		}
		stack = stack[:len(stack)-1]
		state[name] = done
		return ""
	}

	for i := range apps {
		if state[apps[i].Name] == unvisited {
			if cycle := visit(apps[i].Name); cycle != "" {
				return cycle
			}
		}
	}
	return ""
}

// A colon before the last slash can denote a registry port, not an image tag.
func validImageName(ref string) bool {
	if strings.ContainsAny(ref, "@ \t") {
		return false
	}
	last := ref[strings.LastIndex(ref, "/")+1:]
	return last != "" && !strings.Contains(last, ":")
}

func imageBaseName(image string) string {
	if i := strings.LastIndexByte(image, '/'); i >= 0 {
		image = image[i+1:]
	}
	if i := strings.IndexByte(image, ':'); i >= 0 {
		image = image[:i]
	}
	return image
}

var rfc6902Ops = map[string]bool{"add": true, "remove": true, "replace": true, "move": true, "copy": true, "test": true}

// Validate checks patch structure at load time. Variable expansion needs the runtime
// environment and target matching needs the rendered objects, so both wait until sync.
func (p Patch) Validate() error {
	if strings.TrimSpace(p.Target.Kind) == "" {
		return errors.New("target.kind is required")
	}
	if strings.TrimSpace(p.Target.Name) == "" {
		return errors.New("target.name is required")
	}
	if p.Target.Namespace != "" {
		if msgs := validation.IsDNS1123Label(p.Target.Namespace); len(msgs) > 0 {
			return fmt.Errorf("target.namespace %q is not a valid namespace name: %s", p.Target.Namespace, strings.Join(msgs, "; "))
		}
	}
	ops, err := DecodePatchOps(p.Patch)
	if err != nil {
		return err
	}
	if len(ops) == 0 {
		return errors.New("patch has no operations")
	}
	for i, op := range ops {
		if err := validatePatchOp(op); err != nil {
			return fmt.Errorf("op[%d]: %w", i, err)
		}
	}
	return nil
}

// DecodePatchOps preserves explicit null, a valid RFC 6902 value distinct from a missing field.
func DecodePatchOps(patch string) ([]map[string]json.RawMessage, error) {
	j, err := yaml.YAMLToJSON([]byte(patch))
	if err != nil {
		return nil, fmt.Errorf("patch is not valid YAML/JSON: %w", err)
	}
	var ops []map[string]json.RawMessage
	if err := json.Unmarshal(j, &ops); err != nil {
		return nil, fmt.Errorf("patch must be a list of RFC 6902 operations: %w", err)
	}
	return ops, nil
}

func validatePatchOp(op map[string]json.RawMessage) error {
	var name string
	if raw, ok := op["op"]; ok {
		_ = json.Unmarshal(raw, &name)
	}
	if !rfc6902Ops[name] {
		return fmt.Errorf("unknown op %q (want add/remove/replace/move/copy/test)", name)
	}
	if err := requireJSONPointer(op, "path"); err != nil {
		return err
	}
	switch name {
	case "add", "replace", "test":
		if _, ok := op["value"]; !ok {
			return fmt.Errorf("%q requires a value", name)
		}
	case "move", "copy":
		if err := requireJSONPointer(op, "from"); err != nil {
			return err
		}
	}
	return nil
}

// RFC 6901 uses an empty pointer for the whole document. Other pointers start with a slash.
func requireJSONPointer(op map[string]json.RawMessage, field string) error {
	raw, ok := op[field]
	if !ok {
		return fmt.Errorf("missing %q", field)
	}
	var ptr string
	if err := json.Unmarshal(raw, &ptr); err != nil {
		return fmt.Errorf("%q must be a string", field)
	}
	if ptr != "" && !strings.HasPrefix(ptr, "/") {
		return fmt.Errorf("%q %q is not a JSON pointer (must be empty or start with /)", field, ptr)
	}
	return nil
}

func resolveAgainst(base, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(base, p)
}

func hasKustomizationFile(dir string) bool {
	for _, name := range konfig.RecognizedKustomizationFileNames() {
		if st, err := os.Stat(filepath.Join(dir, name)); err == nil && !st.IsDir() {
			return true
		}
	}
	return false
}
