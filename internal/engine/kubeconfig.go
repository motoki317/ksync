package engine

import (
	"errors"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// RESTConfig requires a context the caller validated against allowedContexts.
// An empty name must never select current-context.
func RESTConfig(kubeContext string) (*rest.Config, error) {
	if kubeContext == "" {
		return nil, errors.New("kube context must be explicitly named (ksync never uses the current-context)")
	}
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(),
		&clientcmd.ConfigOverrides{CurrentContext: kubeContext},
	).ClientConfig()
	if err != nil {
		return nil, err
	}
	// Match ArgoCD's client limits to avoid throttling discovery and concurrent applies.
	cfg.QPS = 50
	cfg.Burst = 100
	return cfg, nil
}
