package remediation

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/mekanik-sh/mekanik/api/v1alpha1"
)

// Replacer removes a drained node from the cluster so its provisioner can bring up a new one.
type Replacer interface {
	Replace(ctx context.Context, node *corev1.Node) error
}

// ReplacerFor returns the Replacer for a strategy. ReplaceNone has none: the
// node is left in place for manual repair.
func ReplacerFor(strategy v1alpha1.ReplaceStrategy, c client.Client, reader client.Reader) (Replacer, error) {
	switch strategy {
	case v1alpha1.ReplaceDeleteNode:
		return deleteNode{c}, nil
	case v1alpha1.ReplaceKarpenter:
		return karpenter{c, reader}, nil
	case v1alpha1.ReplaceClusterAPI:
		return clusterAPI{c}, nil
	}
	return nil, fmt.Errorf("replace strategy %q has no replacer", strategy)
}

type deleteNode struct{ c client.Client }

func (d deleteNode) Replace(ctx context.Context, node *corev1.Node) error {
	return client.IgnoreNotFound(d.c.Delete(ctx, node))
}

// karpenter deletes the NodeClaim that backs the node. Karpenter then
// terminates the instance and provisions capacity for whatever is pending.
type karpenter struct {
	c      client.Client
	reader client.Reader
}

func (k karpenter) Replace(ctx context.Context, node *corev1.Node) error {
	gvk, err := resolveKind(k.c, "karpenter.sh", "NodeClaim")
	if err != nil {
		return err
	}
	claims := &unstructured.UnstructuredList{}
	claims.SetGroupVersionKind(gvk.GroupVersion().WithKind("NodeClaimList"))
	if err := k.reader.List(ctx, claims); err != nil {
		return fmt.Errorf("listing NodeClaims: %w", err)
	}
	for i := range claims.Items {
		name, _, _ := unstructured.NestedString(claims.Items[i].Object, "status", "nodeName")
		if name == node.Name {
			return client.IgnoreNotFound(k.c.Delete(ctx, &claims.Items[i]))
		}
	}
	return fmt.Errorf("no Karpenter NodeClaim has status.nodeName %q", node.Name)
}

// clusterAPI deletes the Machine named in the node's Cluster API annotations.
// It only works where the Machine objects live in this cluster (a
// self-managed cluster). With a separate management cluster, use a
// MachineHealthCheck on the node conditions instead.
type clusterAPI struct{ c client.Client }

const (
	capiMachineAnnotation   = "cluster.x-k8s.io/machine"
	capiNamespaceAnnotation = "cluster.x-k8s.io/cluster-namespace"
)

func (m clusterAPI) Replace(ctx context.Context, node *corev1.Node) error {
	name, namespace := node.Annotations[capiMachineAnnotation], node.Annotations[capiNamespaceAnnotation]
	if name == "" || namespace == "" {
		return fmt.Errorf("node %s lacks the %s and %s annotations", node.Name, capiMachineAnnotation, capiNamespaceAnnotation)
	}
	gvk, err := resolveKind(m.c, "cluster.x-k8s.io", "Machine")
	if err != nil {
		return err
	}
	machine := &unstructured.Unstructured{}
	machine.SetGroupVersionKind(gvk)
	machine.SetName(name)
	machine.SetNamespace(namespace)
	return client.IgnoreNotFound(m.c.Delete(ctx, machine))
}

// resolveKind finds the served version of a kind, so no API version is hard-coded.
func resolveKind(c client.Client, group, kind string) (schema.GroupVersionKind, error) {
	mapping, err := c.RESTMapper().RESTMapping(schema.GroupKind{Group: group, Kind: kind})
	if err != nil {
		return schema.GroupVersionKind{}, fmt.Errorf("%s.%s is not served by this cluster: %w", kind, group, err)
	}
	return mapping.GroupVersionKind, nil
}
