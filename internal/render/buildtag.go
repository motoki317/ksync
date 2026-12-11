package render

import (
	"regexp"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

var devTagPattern = regexp.MustCompile(`^ksync-[0-9a-f]{12}$`)

// CarryForwardBuildTags applies agreed live dev tags via SetImages and returns the matched
// repos in input order. Diff does not build, so it cannot predict tags for unsynced edits.
func (res *Result) CarryForwardBuildTags(live []*unstructured.Unstructured, repos []string) ([]string, error) {
	tags := LiveDevTags(live, repos)
	if len(tags) == 0 {
		return nil, nil
	}
	images := make([]Image, 0, len(tags))
	carried := make([]string, 0, len(tags))
	for _, repo := range repos {
		if tag, ok := tags[repo]; ok {
			images = append(images, Image{Name: repo, NewTag: tag})
			carried = append(carried, repo)
		}
	}
	if err := res.SetImages(images); err != nil {
		return nil, err
	}
	return carried, nil
}

// ReferencedRepos includes CRD image fields so diff only reports builds the app deploys.
func (res *Result) ReferencedRepos() map[string]bool {
	repos := map[string]bool{}
	for _, o := range res.Objects {
		for _, ref := range collectImageRefs(o.Object) {
			repos[imageRepo(ref)] = true
		}
	}
	return repos
}

// LiveDevTags omits missing repos and repos whose live refs disagree or lack a dev tag.
// It checks image strings and OCI volume references even inside custom resources.
func LiveDevTags(objs []*unstructured.Unstructured, repos []string) map[string]string {
	want := make(map[string]bool, len(repos))
	for _, r := range repos {
		want[r] = true
	}
	found := map[string]string{}
	conflict := map[string]bool{}
	for _, o := range objs {
		for _, ref := range collectImageRefs(o.Object) {
			repo, tag := splitImageRef(ref)
			if !want[repo] || conflict[repo] {
				continue
			}
			if !devTagPattern.MatchString(tag) {
				conflict[repo] = true
				continue
			}
			if prev, ok := found[repo]; ok {
				if prev != tag {
					conflict[repo] = true
				}
			} else {
				found[repo] = tag
			}
		}
	}
	out := make(map[string]string, len(found))
	for repo, tag := range found {
		if !conflict[repo] {
			out[repo] = tag
		}
	}
	return out
}

func collectImageRefs(v any) []string {
	var out []string
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case map[string]any:
			for k, val := range t {
				if k == "image" {
					switch iv := val.(type) {
					case string:
						out = append(out, iv)
					case map[string]any:
						if ref, ok := iv["reference"].(string); ok {
							out = append(out, ref)
						}
					}
				}
				walk(val)
			}
		case []any:
			for _, e := range t {
				walk(e)
			}
		}
	}
	walk(v)
	return out
}
