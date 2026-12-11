package main

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/go-logr/logr"

	"github.com/motoki317/ksync/internal/config"
	"github.com/motoki317/ksync/internal/render"
)

const overrideEnv = "KSYNC_IMAGE_OVERRIDES"

type stringSlice []string

func (s *stringSlice) String() string { return strings.Join(*s, ",") }
func (s *stringSlice) Set(v string) error {
	*s = append(*s, v)
	return nil
}

// pflag displays Type as the help placeholder.
func (s *stringSlice) Type() string { return "IMAGE=REF" }

// Ignore unmatched images so wrappers can supply their full set.
func imageOverrides(cfg *config.Config, flagVals []string, log logr.Logger) (map[string]render.Image, error) {
	built := make(map[string]bool)
	for _, a := range cfg.Apps {
		for _, b := range a.Build {
			built[b.Image] = true
		}
	}

	raw := make(map[string]string)
	if err := collectOverrides(raw, strings.Fields(os.Getenv(overrideEnv)), overrideEnv); err != nil {
		return nil, err
	}
	if err := collectOverrides(raw, flagVals, "--image"); err != nil {
		return nil, err
	}

	out := make(map[string]render.Image, len(raw))
	var unknown []string
	for image, ref := range raw {
		if !built[image] {
			unknown = append(unknown, image)
			continue
		}
		img, err := parseOverrideRef(image, ref)
		if err != nil {
			return nil, err
		}
		out[image] = img
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		log.Info("Ignoring image overrides with no matching build entry", "images", strings.Join(unknown, ", "))
	}
	return out, nil
}

func collectOverrides(dst map[string]string, tokens []string, source string) error {
	for _, tok := range tokens {
		image, ref, ok := strings.Cut(tok, "=")
		if !ok || image == "" || ref == "" {
			return fmt.Errorf("%s: invalid override %q (want IMAGE=REF)", source, tok)
		}
		dst[image] = ref
	}
	return nil
}

func parseOverrideRef(image, ref string) (render.Image, error) {
	img := render.Image{Name: image}
	var name string
	if at := strings.IndexByte(ref, '@'); at >= 0 {
		img.Digest = ref[at+1:]
		name = ref[:at]
		if img.Digest == "" {
			return render.Image{}, fmt.Errorf("override %q for image %s: empty digest after @", ref, image)
		}
	} else if tag, rest, ok := splitTag(ref); ok {
		img.NewTag = tag
		name = rest
	} else if !strings.ContainsRune(ref, '/') {
		img.NewTag = ref
		name = ""
	} else {
		return render.Image{}, fmt.Errorf("override %q for image %s: specify a tag (:tag) or digest (@sha256:…)", ref, image)
	}
	if name != "" && name != image {
		img.NewName = name
	}
	if img.NewTag == "" && img.Digest == "" {
		return render.Image{}, fmt.Errorf("override %q for image %s is empty", ref, image)
	}
	return img, nil
}

// A colon before the last slash can be a registry port, not a tag.
func splitTag(ref string) (tag, name string, ok bool) {
	slash := strings.LastIndexByte(ref, '/')
	colon := strings.LastIndexByte(ref, ':')
	if colon <= slash {
		return "", "", false
	}
	return ref[colon+1:], ref[:colon], true
}
