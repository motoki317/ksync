// Package config loads and validates ksync.yaml — the single file declaring
// which directories are apps, the one kubectl context ksync may touch, and the
// dependency edges between apps. Model rationale:
// docs/ADR/20260612-app-model-and-config.md.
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

// Config is the validated content of a ksync.yaml.
type Config struct {
	// AllowedContexts is the allowlist of kubectl contexts ksync may target, and
	// also the source of the target: ksync never reads the kubeconfig
	// current-context (a host-global setting every other shell shares). When this
	// names exactly one concrete context, a run with no --context targets it
	// automatically; an explicit --context must match an entry here. A glob entry
	// or a second entry makes the target ambiguous, so a run without --context
	// fails closed rather than guess — there is no path by which a config acts on a
	// cluster it does not name. The allowlist is what lets one ksync.yaml serve
	// several interchangeable dev clusters (e.g. a shared-daemon Docker Desktop and
	// a separate-store local k3s), chosen per run with --context, while still
	// refusing production.
	//
	// Each entry is a shell-style glob (path.Match: `*`, `?`, `[…]`); a name with
	// no metacharacters matches exactly. A glob lets one entry cover a family of
	// clusters whose context names are not known up front — per-worktree/per-branch
	// microVMs named `k3s-feature-a`, `k3s-feature-b`, … all matched by `k3s-*`.
	// Globs only widen the allowlist, so keep them tight: `*` matches every
	// context, which defeats the safety gate.
	AllowedContexts []string `json:"allowedContexts"`
	// ImageLoad makes freshly built images visible to a cluster whose image
	// store is separate from the local docker daemon (k3d, kind, a remote
	// registry). Omit it for daemon-shared clusters (Docker Desktop).
	ImageLoad ImageLoad `json:"imageLoad,omitempty"`
	// BuildGroups batch several build entries into one bulk command (see
	// BuildGroup). Optional; a config can build every image individually.
	BuildGroups []BuildGroup `json:"buildGroups,omitempty"`
	Apps        []App        `json:"apps"`

	// baseDir is the absolute directory of the config file, the value of the
	// ${KSYNC_WORKDIR} patch anchor. Set by Parse; read via Dir.
	baseDir string
}

// Dir is the absolute directory of the loaded config file. It is what the
// ${KSYNC_WORKDIR} anchor in a patch resolves to, so an app.patches value can
// name a path relative to the worktree (which differs per deploy environment:
// a microVM mount vs a host checkout) without hardcoding either.
func (c *Config) Dir() string { return c.baseDir }

// ImageLoad is the hook that makes freshly built images visible to a cluster
// with a separate image store. Command runs via `sh -c` with $KSYNC_IMAGES set
// to the newline-separated built refs ($KSYNC_IMAGE holds the first, for the
// single-image case) — the same contract as a build command — so ksync needs no
// per-cluster-type knowledge. Loads never overlap (some importers, notably `k3d
// image import`, corrupt under concurrency); instead, images that finish while a
// load runs are coalesced into the next invocation's $KSYNC_IMAGES, so a
// bulk-capable command amortizes its per-invocation cost. A command that cannot
// take many images at once should loop over $KSYNC_IMAGES itself. Examples:
//
//	command: k3d image import --cluster dev $KSYNC_IMAGES
//	command: kind load docker-image --name dev $KSYNC_IMAGES
//	command: docker save $KSYNC_IMAGES | k3s ctr -n k8s.io images import -
//	command: for i in $KSYNC_IMAGES; do docker push "$i"; done
type ImageLoad struct {
	Command string `json:"command"`
}

// BuildGroup batches several build entries into a single bulk command — one
// `docker buildx bake <targets>`, one host compile producing many images — so
// shared work (a common base image, a single compiler pass, one cluster import)
// happens once instead of once per image. A build entry joins a group by
// setting its `group` field to the group's name. Design rationale:
// docs/ADR/20260614-bulk-build-groups.md.
//
// ksync builds apps in parallel, so two apps that share a group would otherwise
// run the group's command at the same time. By default they do not: the command
// is serialized across apps (see Parallel and docs/ADR/20260630-serialize-build-groups.md).
type BuildGroup struct {
	// Name is what a build entry's `group` field references.
	Name string `json:"name"`
	// Command runs via `sh -c` and must leave every requested image tagged
	// <image>:ksync-build in the local docker daemon. It receives $KSYNC_IMAGES:
	// the newline-separated temp refs to produce — only the dirty subset of the
	// group, which may be a single image. This mirrors the single-build
	// `command` contract ($KSYNC_IMAGE), scaled to many images. It runs in the
	// shared context directory of the group's members.
	Command string `json:"command"`
	// Parallel lets this group's command run for several apps at once. The
	// default (false) serializes it — at most one invocation of this group runs
	// at a time across the concurrent per-app builds — because a bulk command
	// need not be concurrency-safe: cargo-zigbuild, for one, lazily creates a
	// shared wrapper cache and two simultaneous cold invocations race to create
	// it, failing one with "File exists (os error 17)" and leaving its image
	// unbuilt. This mirrors the imageLoad Loader, which serializes for the same
	// class of reason. Set Parallel only when the command is safe to run
	// concurrently with itself.
	Parallel bool `json:"parallel,omitempty"`
}

// App is one kustomization directory managed by ksync.
type App struct {
	// Name identifies the app in the CLI and becomes the value of the ksync
	// tracking label, which is why it must be a valid Kubernetes label value.
	// Defaults to the basename of Path.
	Name string `json:"name,omitempty"`
	// Path is the directory containing the kustomization file. Relative paths
	// are resolved against the directory of the config file.
	Path string `json:"path"`
	// Namespace is the default namespace for rendered resources that set
	// none — the equivalent of an ArgoCD Application's destination.namespace.
	// When set, ksync also creates the namespace on sync if it is missing
	// (it never modifies an existing one).
	Namespace string `json:"namespace,omitempty"`
	// Needs lists apps that must be synced before this one.
	Needs []string `json:"needs,omitempty"`
	// Profiles make optional apps selectable without a separate config file.
	Profiles []string `json:"profiles,omitempty"`
	// Build lists images built from local sources for this app. When a
	// build's watched sources change, ksync rebuilds the image and injects
	// the new tag into the rendered manifests before syncing.
	Build []Build `json:"build,omitempty"`
	// Patches are post-render JSON6902 patches applied to this app's rendered
	// objects, before image injection and apply. They set deploy-environment
	// fields the committed kustomization cannot carry — a hostPath that differs
	// between clusters — keeping the kustomization a pure kustomize file. See
	// Patch and ADR 20260623-post-render-patches.
	Patches []Patch `json:"patches,omitempty"`
	// ClientRender renders this app the way ArgoCD does — an in-process `helm
	// template` that keeps the cluster's API capabilities but drops the
	// server-side dry-run ksync uses by default. That dry-run validates every
	// resource against the live cluster, so an app whose chart ships a CRD
	// alongside custom resources of that kind otherwise fails to render with "no
	// matches for kind" until the CRD exists. Disables `helm lookup` for the app.
	// See ADR 20260630-client-render-per-app.
	ClientRender bool `json:"clientRender,omitempty"`
}

// PatchTarget identifies the single rendered object a Patch applies to, by
// literal (non-regex) GVK + name, optionally pinned to a namespace. Kind and
// Name are required; an empty Group, Version, or Namespace matches any. The
// match must be exactly one object (zero or several is an error), so the target
// names one resource unambiguously. Namespace matches the object's rendered
// metadata.namespace — not an app-level default namespace, which is only
// applied later at sync time.
type PatchTarget struct {
	Group     string `json:"group,omitempty"`
	Version   string `json:"version,omitempty"`
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
}

// Patch is one post-render RFC 6902 (JSON patch) operation set applied to the
// object named by Target. Patch is the inline patch — a YAML or JSON list of
// ops. A `value` string may contain ${VAR} references, expanded at sync time
// from the process environment plus the built-in ${KSYNC_WORKDIR} (the config
// file's directory); an undefined variable fails the sync. Expansion touches
// only `value` strings, never `path`/`from`/`op`. This is ksync's own DSL (it
// lives in ksync.yaml, never in a kustomization), so the manifests stay pure
// kustomize while environment-specific fields resolve per run.
type Patch struct {
	Target PatchTarget `json:"target"`
	Patch  string      `json:"patch"`
}

// BuildRef identifies a build entry.
type BuildRef struct {
	App   string
	Index int
	Image string
}

// Build declares one locally built image. Design rationale:
// docs/ADR/20260612-build-integration.md.
type Build struct {
	// Image is the image name exactly as the rendered manifests reference it
	// (no tag or digest) — it selects which image fields the built tag is
	// injected into, with kustomize `images:` matching semantics.
	Image string `json:"image"`
	// Name is the short label for this build in progress output and in the watch
	// confirmation prompt (where it names one selectable image). It defaults to
	// the image's last path segment (ghcr.io/org/api-b → api-b) and must be
	// unique within an app, so two of its builds are never ambiguous in the
	// picker; cross-app duplicates are fine (the prompt qualifies each by app).
	Name string `json:"name,omitempty"`
	// Context is the docker build context directory. Relative paths are
	// resolved against the config file's directory.
	Context string `json:"context"`
	// Dockerfile is resolved against Context (docker-compose convention).
	// Defaults to "Dockerfile" in the context; unused with Command.
	Dockerfile string `json:"dockerfile,omitempty"`
	// Watch narrows which paths (resolved against Context) dirty this build.
	// Default: the whole context, minus .dockerignore exclusions — needed for
	// monorepos where one shared context feeds many images.
	Watch []string `json:"watch,omitempty"`
	// WatchIgnore lists patterns (.dockerignore syntax, relative to Context)
	// excluded from change detection but NOT from the build context. It is for
	// build outputs staged inside the context — a host-compiled binary the
	// Dockerfile COPYs — which docker must still receive yet must not re-trigger
	// the build that wrote them. .dockerignore normally breaks that self-trigger
	// loop, but it cannot here: dockerignoring the path would drop it from the
	// COPY. Watching-only ignores close that gap.
	WatchIgnore []string `json:"watchIgnore,omitempty"`
	// Command replaces `docker build` for flows it cannot express (bake,
	// host-side compilation, …). It runs via `sh -c` in the context directory
	// and must leave the image tagged $KSYNC_IMAGE in the local docker daemon.
	Command string `json:"command,omitempty"`
	// Group, when set, makes this image part of a BuildGroup of that name: its
	// build is delegated to the group's bulk command instead of a per-image
	// docker build or command. A grouped entry sets neither command nor
	// dockerfile (the group builds it); context and watch still scope what
	// dirties it.
	Group string `json:"group,omitempty"`
}

// BuildBatches partitions the given build-entry indices of a into the batches
// the loop builds as a unit: each ungrouped entry is its own batch (one docker
// build / command), and the entries of one group coalesce into a single batch
// (one bulk command). Batch order follows the first appearance of each entry in
// indices, so the build order stays deterministic. indices must be valid
// indices into a.Build.
func (a *App) BuildBatches(indices []int) [][]int {
	var batches [][]int
	groupAt := make(map[string]int) // group name -> its batch index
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

// Load reads, parses, and validates the config file at path, additionally
// checking that every app directory contains a kustomization file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("no config file at %s — create a ksync.yaml here, or pass -f <path>; run 'ksync help config' for the format", path)
		}
		return nil, err
	}
	// Absolute base dir, so every resolved path is absolute no matter how -f
	// was given: subprocesses with their own working directory (docker build)
	// and watcher path matching must not depend on ksync's cwd.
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
			// Grouped and command builds produce the image themselves; only a
			// plain docker build needs a Dockerfile on disk.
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

// multiErr formats several validation failures as a counted, indented list, so a
// config with multiple problems reads as a checklist rather than one run-on
// line. It still unwraps to each underlying error, so errors.Is/As traverse all.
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

// Parse parses and validates a config document. Relative app paths are
// resolved against baseDir (the config file's directory); defaults (app name
// from the path basename) are applied. All validation errors are reported
// together rather than one at a time.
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

	// Build groups must be declared before a build entry can join one. Track
	// each group's shared context (all its members must build from the same
	// directory, where its command runs) and whether any entry referenced it.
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

	// One build definition per image, across all apps: two recipes for the
	// same name would race over which tag the manifests get.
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
			// Default the build name to the image's last path segment and keep it
			// unique within the app, so the watch prompt can label each selectable
			// image unambiguously.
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
			// Watch globs resolve against the now-absolute build context — the
			// same base whether or not the entry belongs to a group.
			for k, w := range b.Watch {
				b.Watch[k] = resolveAgainst(b.Context, w)
			}
			if b.Group != "" {
				// A grouped entry is built by the group's bulk command, not by a
				// per-image docker build or command of its own.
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

// SelectContext resolves which kubectl context a run targets and enforces the
// allowlist. override is the explicit --context flag ("" if unset).
//
// ksync deliberately never consults the kubeconfig's current-context: it is a
// host-global setting every other shell shares, so binding ksync's target to it
// makes a run depend on invisible external state and invites a "just switch it
// for me" implementation that would yank the context out from under those shells.
// The target therefore comes only from config and the explicit override:
//
//   - --context given: it must match an AllowedContexts entry, else refused.
//   - no override, the allowlist names exactly one concrete context: use it.
//   - otherwise (≥2 entries, or a single glob): ambiguous — fail closed.
func (c *Config) SelectContext(override string) (string, error) {
	allowed := strings.Join(c.AllowedContexts, ", ")
	if override != "" {
		for _, pat := range c.AllowedContexts {
			// Patterns are validated at parse time; a malformed one here (a Config
			// built directly, bypassing Parse) just fails to match, never errors the run.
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

// isGlob reports whether s carries a path.Match metacharacter — i.e. it is a
// pattern that may match several context names rather than naming exactly one.
func isGlob(s string) bool {
	return strings.ContainsAny(s, "*?[")
}

// MatchedViaGlob reports whether name is allowed only through a glob pattern (no
// AllowedContexts entry equals it exactly). The command layer warns on this so a
// --context resolved by pattern — the per-worktree microVM case (k3s-*) — names
// the cluster it actually acted on, rather than silently matching.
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

// NeededBuilds uses the full config because an app can need an unselected owner.
// Only direct needs supply images.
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

// Select keeps explicit names independent of profiles so targeted operations can
// act on any app, including a subset of the always-on apps. Profile selection
// requires every dependency in the set, before a command can touch the cluster.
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

// SortByNeeds returns the apps ordered so that every app comes after the
// apps it needs, breaking ties by declaration order (the earliest-declared
// runnable app goes next). The input must already be a validated DAG.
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
			break // rescan from the start so declaration order wins ties
		}
		if !progressed {
			return apps // cycle; unreachable after validation
		}
	}
	return sorted
}

// findCycle returns a cycle in the needs graph rendered as "a -> b -> a", or
// "" if the graph is a DAG. Apps and their needs are visited in declaration
// order so the reported cycle is deterministic.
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
				continue // unknown reference; reported separately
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

// validImageName accepts image references that carry no tag and no digest: a
// colon in the last path segment is a tag separator (earlier colons belong to
// a registry port), and "@" anywhere introduces a digest.
func validImageName(ref string) bool {
	if strings.ContainsAny(ref, "@ \t") {
		return false
	}
	last := ref[strings.LastIndex(ref, "/")+1:]
	return last != "" && !strings.Contains(last, ":")
}

// imageBaseName is the default build name: the image's last path segment without
// any tag (ghcr.io/org/api-b:dev → api-b). It is only called on names that passed
// validImageName (no tag/digest), so the colon strip is just defensive.
func imageBaseName(image string) string {
	if i := strings.LastIndexByte(image, '/'); i >= 0 {
		image = image[i+1:]
	}
	if i := strings.IndexByte(image, ':'); i >= 0 {
		image = image[:i]
	}
	return image
}

// rfc6902Ops is the set of RFC 6902 (JSON patch) operations.
var rfc6902Ops = map[string]bool{"add": true, "remove": true, "replace": true, "move": true, "copy": true, "test": true}

// Validate checks a patch's structure at config-load time: the target names a
// kind and name, and the inline patch parses as a non-empty list of well-formed
// RFC 6902 operations. It deliberately does NOT resolve ${VAR} (needs the
// runtime environment) or match the target (needs the rendered objects); both
// are checked when the app is synced, so an undefined variable or a zero/multi
// match fails only the run that actually renders this app.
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

// DecodePatchOps parses an inline RFC 6902 patch (YAML or JSON) into its op
// list. Each op stays a raw-message map so a present value — including an
// explicit null, which is valid for add/replace/test — is distinguishable from
// a missing one.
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

// requireJSONPointer checks op[field] is a present RFC 6901 JSON pointer — the
// empty string (the whole document) or a string starting with "/".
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
