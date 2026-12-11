package render

import "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

var podSpecBases = [][]string{
	{"spec"},
	{"spec", "template", "spec"},
	{"spec", "jobTemplate", "spec", "template", "spec"},
}

// Images lists literal container and OCI volume refs in standard pod specs, in traversal
// order with duplicates. Images a controller adds at runtime require a live read.
func (res *Result) Images() []string {
	var out []string
	for _, obj := range res.Objects {
		for _, base := range podSpecBases {
			for _, field := range []string{"containers", "initContainers", "ephemeralContainers"} {
				out = append(out, containerImages(obj, path(base, field))...)
			}
			out = append(out, volumeImages(obj, path(base, "volumes"))...)
		}
	}
	return out
}

func containerImages(obj *unstructured.Unstructured, path []string) []string {
	list, found, err := unstructured.NestedSlice(obj.Object, path...)
	if err != nil || !found {
		return nil
	}
	var out []string
	for _, item := range list {
		c, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if img, ok := c["image"].(string); ok && img != "" {
			out = append(out, img)
		}
	}
	return out
}

// OCI image volumes use image.reference rather than a container’s image field.
func volumeImages(obj *unstructured.Unstructured, path []string) []string {
	list, found, err := unstructured.NestedSlice(obj.Object, path...)
	if err != nil || !found {
		return nil
	}
	var out []string
	for _, item := range list {
		v, ok := item.(map[string]any)
		if !ok {
			continue
		}
		image, ok := v["image"].(map[string]any)
		if !ok {
			continue
		}
		if ref, ok := image["reference"].(string); ok && ref != "" {
			out = append(out, ref)
		}
	}
	return out
}

func path(base []string, field string) []string {
	return append(append([]string{}, base...), field)
}
