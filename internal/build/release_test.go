package build_test

import (
	"os"
	"regexp"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestReleaseNoteExclusions(t *testing.T) {
	data, err := os.ReadFile("../../.goreleaser.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Changelog struct{ Filters struct{ Exclude []string } }
	}
	if err := yaml.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	var filters []*regexp.Regexp
	for _, pattern := range config.Changelog.Filters.Exclude {
		filters = append(filters, regexp.MustCompile(pattern))
	}
	for _, kind := range []string{"docs", "test", "chore", "ci"} {
		for _, suffix := range []string{": x", "(scope): x", "!: x", "(scope)!: x"} {
			subject := kind + suffix
			matched := false
			for _, filter := range filters {
				if filter.MatchString(subject) {
					matched = true
					break
				}
			}
			if !matched {
				t.Errorf("release notes must exclude %q regardless of scope or breaking !", subject)
			}
		}
	}
}
