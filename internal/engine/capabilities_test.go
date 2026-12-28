package engine

import (
	"testing"

	"k8s.io/apimachinery/pkg/version"
	"k8s.io/client-go/discovery/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestHelmKubeVersion(t *testing.T) {
	for raw, want := range map[string]string{
		"v1.33.5-eks-123": "1.33.5",
		"v1.35.1+k3s1":    "1.35.1",
	} {
		dc := &fake.FakeDiscovery{Fake: &ktesting.Fake{}, FakedServerVersion: &version.Info{GitVersion: raw}}
		_, got, err := discoverCapabilities(dc)
		if err != nil || got != want {
			t.Errorf("GitVersion %q: got %q, %v; want %q", raw, got, err, want)
		}
	}
}
