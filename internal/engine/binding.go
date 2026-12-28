package engine

import (
	"context"
	"strings"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
)

// The engine skips kubectl auth reconcile for server-side apply, but roleRef is immutable.
type bindingKubectl struct{ kube.Kubectl }

func (k bindingKubectl) ManageResources(cfg *rest.Config) (kube.ResourceOperations, func(), error) {
	ops, cleanup, err := k.Kubectl.ManageResources(cfg)
	if err != nil {
		return nil, cleanup, err
	}
	return bindingOps{ops, k.Kubectl, cfg}, cleanup, nil
}

type bindingOps struct {
	kube.ResourceOperations
	client kube.Kubectl
	cfg    *rest.Config
}

func (o bindingOps) ApplyResource(ctx context.Context, obj *unstructured.Unstructured, dryRun cmdutil.DryRunStrategy, force, validate, serverSide bool, manager string) (string, error) {
	apply := func() (string, error) {
		return o.ResourceOperations.ApplyResource(ctx, obj, dryRun, force, validate, serverSide, manager)
	}
	out, err := apply()
	if err == nil || dryRun != cmdutil.DryRunNone || !serverSide {
		return out, err
	}
	gvk, name, ns := obj.GroupVersionKind(), obj.GetName(), obj.GetNamespace()
	if gvk.GroupVersion() != rbacv1.SchemeGroupVersion || (gvk.Kind != "RoleBinding" && gvk.Kind != "ClusterRoleBinding") {
		return out, err
	}
	// The engine flattens API errors to text. Multiple validation failures start with "is invalid: [".
	if !strings.Contains(err.Error(), `"`+name+`" is invalid: roleRef: Invalid value:`) {
		return out, err
	}
	live, getErr := o.client.GetResource(ctx, o.cfg, gvk, name, ns)
	if getErr != nil || live.GetUID() == "" || live.GetAnnotations()[rbacv1.AutoUpdateAnnotationKey] == "false" {
		return out, err
	}
	// KubectlCmd replaces the entire options struct if propagation is unset, losing the UID check.
	policy := metav1.DeletePropagationBackground
	opts := metav1.NewPreconditionDeleteOptions(string(live.GetUID()))
	opts.PropagationPolicy = &policy
	if err := o.client.DeleteResource(ctx, o.cfg, gvk, name, ns, *opts); err != nil {
		return "", err
	}
	return apply()
}
