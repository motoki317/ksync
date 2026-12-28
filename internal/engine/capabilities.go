package engine

import (
	"fmt"
	"sort"

	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/discovery"
)

// Charts use both group/version and group/version/Kind to select APIs the target cluster serves.
func DiscoverCapabilities(kubeContext string) (apiVersions []string, kubeVersion string, err error) {
	cfg, err := RESTConfig(kubeContext)
	if err != nil {
		return nil, "", err
	}
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, "", err
	}
	return discoverCapabilities(dc)
}

func discoverCapabilities(dc discovery.DiscoveryInterface) (apiVersions []string, kubeVersion string, err error) {
	_, lists, err := dc.ServerGroupsAndResources()
	// Partial discovery returns usable resources alongside the failed groups.
	if err != nil && !discovery.IsGroupDiscoveryFailedError(err) {
		return nil, "", fmt.Errorf("discovering cluster API versions: %w", err)
	}

	seen := make(map[string]struct{})
	add := func(s string) {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			apiVersions = append(apiVersions, s)
		}
	}
	for _, list := range lists {
		if list == nil || list.GroupVersion == "" {
			continue
		}
		add(list.GroupVersion)
		for _, r := range list.APIResources {
			if r.Kind != "" {
				add(list.GroupVersion + "/" + r.Kind)
			}
		}
	}
	sort.Strings(apiVersions)

	ver, err := dc.ServerVersion()
	if err != nil {
		return nil, "", fmt.Errorf("discovering cluster Kubernetes version: %w", err)
	}
	// Helm 3 treats a vendor suffix after a hyphen as a prerelease. Match Argo CD's repo server.
	normalized, err := version.ParseGeneric(ver.GitVersion)
	if err != nil {
		return nil, "", fmt.Errorf("parsing cluster Kubernetes version: %w", err)
	}
	return apiVersions, normalized.String(), nil
}
