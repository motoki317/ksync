package engine

import (
	"context"
	"errors"
	"testing"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube/kubetest"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
)

type bindingClient struct {
	recordingKubectl
	live    *unstructured.Unstructured
	deleted bool
}

func (k *bindingClient) GetResource(context.Context, *rest.Config, schema.GroupVersionKind, string, string) (*unstructured.Unstructured, error) {
	return k.live, nil
}

func (k *bindingClient) DeleteResource(_ context.Context, _ *rest.Config, gvk schema.GroupVersionKind, name, namespace string, opts metav1.DeleteOptions) error {
	k.deleted = true
	if gvk != k.live.GroupVersionKind() || name != k.live.GetName() || namespace != k.live.GetNamespace() ||
		opts.PropagationPolicy == nil || opts.Preconditions == nil || opts.Preconditions.UID == nil || *opts.Preconditions.UID != k.live.GetUID() {
		return errors.New("delete did not target the live binding by UID")
	}
	k.ops.Commands[name] = kubetest.KubectlOutput{Output: "created"}
	return nil
}

func TestApplyBinding(t *testing.T) {
	const immutable = `is invalid: roleRef: Invalid value: cannot change roleRef`
	for _, tc := range []struct {
		name, kind, message string
		dryRun              cmdutil.DryRunStrategy
		protected, recreate bool
	}{
		{"changed", "RoleBinding", immutable, cmdutil.DryRunNone, false, true},
		{"cluster", "ClusterRoleBinding", immutable, cmdutil.DryRunNone, false, true},
		{"protected", "RoleBinding", immutable, cmdutil.DryRunNone, true, false},
		{"unknown field", "RoleBinding", "strict decoding error: unknown field", cmdutil.DryRunNone, false, false},
		{"multiple errors", "RoleBinding", "is invalid: [roleRef: Invalid value: cannot change roleRef, subjects: Invalid value]", cmdutil.DryRunNone, false, false},
		{"invalid name", "RoleBinding", "is invalid: roleRef.name: Invalid value: bad name", cmdutil.DryRunNone, false, false},
		{"dry run", "RoleBinding", immutable, cmdutil.DryRunServer, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := &unstructured.Unstructured{}
			target.SetGroupVersionKind(rbacv1.SchemeGroupVersion.WithKind(tc.kind))
			target.SetName("shop")
			if tc.kind == "RoleBinding" {
				target.SetNamespace("team-a")
			}
			target.Object["roleRef"] = map[string]any{"apiGroup": rbacv1.GroupName, "kind": "ClusterRole", "name": "writer"}
			live := target.DeepCopy()
			live.SetUID("original")
			live.Object["roleRef"].(map[string]any)["name"] = "reader"
			if tc.protected {
				live.SetAnnotations(map[string]string{rbacv1.AutoUpdateAnnotationKey: "false"})
			}
			failure := errors.New(tc.kind + ` "shop" ` + tc.message)
			client := &bindingClient{live: live}
			client.ops = &kubetest.MockResourceOps{ExecuteForDryRun: true, Commands: map[string]kubetest.KubectlOutput{"shop": {Err: failure}}}
			ops, cleanup, err := (bindingKubectl{client}).ManageResources(nil)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			out, err := ops.ApplyResource(t.Context(), target, tc.dryRun, false, true, true, fieldManager)
			if tc.recreate {
				if err != nil || out != "created" {
					t.Fatalf("want recreated binding, got %q, %v", out, err)
				}
			} else if client.deleted || err != failure {
				t.Fatalf("want original failure without deletion, got deleted=%v, err=%v", client.deleted, err)
			}
		})
	}
}
