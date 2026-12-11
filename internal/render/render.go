// Package render matches kustomize build --enable-helm --load-restrictor LoadRestrictionsNone.
package render

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/kustomize/api/filters/imagetag"
	"sigs.k8s.io/kustomize/api/konfig"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/api/resmap"
	"sigs.k8s.io/kustomize/api/types"
	"sigs.k8s.io/kustomize/kyaml/filesys"
	"sigs.k8s.io/yaml"
)

// Image is one image override, with kustomize `images:` field semantics.
type Image = types.Image

// Kustomize keeps its built-in image field specs in an internal package. Mirror them here
// so SetImages can apply the same rules along with the app’s configurations.
var imageFieldSpecs = types.FsSlice{
	{Path: "spec/containers[]/image", CreateIfNotPresent: true},
	{Path: "spec/initContainers[]/image", CreateIfNotPresent: true},
	{Path: "spec/volumes[]/image/reference", CreateIfNotPresent: true},
	{Path: "spec/template/spec/containers[]/image", CreateIfNotPresent: true},
	{Path: "spec/template/spec/initContainers[]/image", CreateIfNotPresent: true},
	{Path: "spec/template/spec/volumes[]/image/reference", CreateIfNotPresent: true},
}

type Options struct {
	// HelmCommand defaults to helm on PATH.
	HelmCommand string
	// ClientRenderCommand templates charts with cluster capabilities but without lookup
	// or server-side dry-run. If empty, client renders use HelmCommand.
	ClientRenderCommand string
}

func (o Options) helmCommand(clientRender bool) string {
	if clientRender && o.ClientRenderCommand != "" {
		return o.ClientRenderCommand
	}
	return o.HelmCommand
}

type Result struct {
	// Objects holds the decoded resources in build order.
	Objects              []*unstructured.Unstructured
	resMap               resmap.ResMap
	extraImageFieldSpecs types.FsSlice
}

// YAML matches the kustomize binary byte for byte. Serialize on demand because the sync
// loop only needs Objects.
func (res *Result) YAML() ([]byte, error) {
	return res.resMap.AsYaml()
}

// SetImages applies kustomize image overrides in memory without changing the working tree.
func (res *Result) SetImages(images []Image) error {
	fieldSpecs := imageFieldSpecs
	if len(res.extraImageFieldSpecs) > 0 {
		fieldSpecs = append(append(types.FsSlice{}, imageFieldSpecs...), res.extraImageFieldSpecs...)
	}
	for _, img := range images {
		// Kustomize applies both filters: the recursive container walk and the image field specs.
		if err := res.resMap.ApplyFilter(imagetag.LegacyFilter{ImageTag: img}); err != nil {
			return fmt.Errorf("setting image %s: %w", img.Name, err)
		}
		if err := res.resMap.ApplyFilter(imagetag.Filter{ImageTag: img, FsSlice: fieldSpecs}); err != nil {
			return fmt.Errorf("setting image %s: %w", img.Name, err)
		}
	}
	objs, err := objectsFromResMap(res.resMap)
	if err != nil {
		return err
	}
	forceLocalImagePullPolicy(objs, images)
	res.Objects = objs
	return nil
}

// Dev tags exist locally, not in a registry, so an explicit Always makes the pull fail.
// An omitted policy already defaults to IfNotPresent for these tags.
func forceLocalImagePullPolicy(objs []*unstructured.Unstructured, images []Image) {
	built := make(map[string]bool, len(images))
	for _, img := range images {
		name := img.Name
		if img.NewName != "" {
			name = img.NewName
		}
		built[name] = true
	}
	for _, obj := range objs {
		for _, base := range podSpecBases {
			for _, field := range []string{"containers", "initContainers"} {
				pinContainers(obj, path(base, field), built)
			}
		}
	}
}

func pinContainers(obj *unstructured.Unstructured, path []string, built map[string]bool) {
	list, found, err := unstructured.NestedSlice(obj.Object, path...)
	if err != nil || !found {
		return
	}
	changed := false
	for _, item := range list {
		c, ok := item.(map[string]any)
		if !ok {
			continue
		}
		image, _ := c["image"].(string)
		if !built[imageRepo(image)] {
			continue
		}
		if c["imagePullPolicy"] == "Always" {
			c["imagePullPolicy"] = "IfNotPresent"
			changed = true
		}
	}
	if changed {
		_ = unstructured.SetNestedSlice(obj.Object, list, path...)
	}
}

// Match kustomize’s literal repository name: canonicalization can change the match.
// A colon before the last slash denotes a registry port, not a tag.
func splitImageRef(ref string) (repo, tag string) {
	if at := strings.IndexByte(ref, '@'); at >= 0 {
		ref = ref[:at]
	}
	if c := strings.LastIndexByte(ref, ':'); c >= 0 && !strings.ContainsRune(ref[c:], '/') {
		return ref[:c], ref[c+1:]
	}
	return ref, ""
}

func imageRepo(ref string) string {
	repo, _ := splitImageRef(ref)
	return repo
}

// A Renderer is safe to share: each Render call owns its kustomizer.
type Renderer struct {
	opts Options
}

func New(opts Options) *Renderer {
	if opts.HelmCommand == "" {
		opts.HelmCommand = "helm"
	}
	return &Renderer{opts: opts}
}

// Render uses the client-render Helm command only for apps that request it.
func (r *Renderer) Render(dir string, clientRender bool) (*Result, error) {
	kOpts := krusty.MakeDefaultOptions()
	// Match the CLI’s default ordering unless the kustomization sets sortOptions.
	kOpts.Reorder = krusty.ReorderOptionUnspecified
	// Shared Helm charts can live outside the kustomization root.
	kOpts.LoadRestrictions = types.LoadRestrictionsNone
	kOpts.PluginConfig.HelmConfig.Enabled = true
	kOpts.PluginConfig.HelmConfig.Command = r.opts.helmCommand(clientRender)

	// Krusty does not guarantee that callers can share a kustomizer across goroutines.
	resMap, err := krusty.MakeKustomizer(kOpts).Run(filesys.MakeFsOnDisk(), dir)
	if err != nil {
		return nil, fmt.Errorf("rendering %s: %w", dir, cleanRenderError(err))
	}

	objs, err := objectsFromResMap(resMap)
	if err != nil {
		return nil, fmt.Errorf("rendering %s: %w", dir, err)
	}
	extra, err := configImageFieldSpecs(dir)
	if err != nil {
		return nil, fmt.Errorf("rendering %s: %w", dir, err)
	}
	return &Result{Objects: objs, resMap: resMap, extraImageFieldSpecs: extra}, nil
}

// Read extra image paths only from the top-level configurations, not bases or components.
func configImageFieldSpecs(dir string) (types.FsSlice, error) {
	kfile, err := findKustomization(dir)
	if err != nil {
		return nil, err
	}
	if kfile == "" {
		return nil, nil
	}
	data, err := os.ReadFile(kfile)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", kfile, err)
	}
	var kust struct {
		Configurations []string `json:"configurations"`
	}
	if err := yaml.Unmarshal(data, &kust); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", kfile, err)
	}
	var specs types.FsSlice
	for _, rel := range kust.Configurations {
		p := filepath.Join(dir, rel)
		cfg, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("reading transformer config %s: %w", p, err)
		}
		var tc struct {
			Images types.FsSlice `json:"images"`
		}
		if err := yaml.Unmarshal(cfg, &tc); err != nil {
			return nil, fmt.Errorf("parsing transformer config %s: %w", p, err)
		}
		specs = append(specs, tc.Images...)
	}
	return specs, nil
}

func findKustomization(dir string) (string, error) {
	for _, name := range konfig.RecognizedKustomizationFileNames() {
		p := filepath.Join(dir, name)
		switch _, err := os.Stat(p); {
		case err == nil:
			return p, nil
		case os.IsNotExist(err):
			continue
		default:
			return "", fmt.Errorf("locating kustomization in %s: %w", dir, err)
		}
	}
	return "", nil
}

func objectsFromResMap(resMap resmap.ResMap) ([]*unstructured.Unstructured, error) {
	objs := make([]*unstructured.Unstructured, 0, resMap.Size())
	for _, res := range resMap.Resources() {
		// Decode JSON rather than res.Map(): kyaml can return Go ints that make
		// Unstructured.DeepCopy panic during sync.
		data, err := res.MarshalJSON()
		if err != nil {
			return nil, fmt.Errorf("encoding %s: %w", res.CurId(), err)
		}
		obj := &unstructured.Unstructured{}
		if err := obj.UnmarshalJSON(data); err != nil {
			return nil, fmt.Errorf("decoding %s: %w", res.CurId(), err)
		}
		objs = append(objs, obj)
	}
	return objs, nil
}
