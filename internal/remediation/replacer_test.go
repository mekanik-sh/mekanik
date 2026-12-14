package remediation

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1alpha1 "github.com/mekanik-sh/mekanik/api/v1alpha1"
)

var (
	nodeClaimGVK = schema.GroupVersionKind{Group: "karpenter.sh", Version: "v1", Kind: "NodeClaim"}
	machineGVK   = schema.GroupVersionKind{Group: "cluster.x-k8s.io", Version: "v1beta2", Kind: "Machine"}
)

func object(gvk schema.GroupVersionKind, namespace, name string, status map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	u.SetGroupVersionKind(gvk)
	u.SetNamespace(namespace)
	u.SetName(name)
	if status != nil {
		u.Object["status"] = status
	}
	return u
}

// newClient builds a fake client. served controls which third-party kinds the
// cluster's REST mapper knows, as if their CRDs were or were not installed.
func newClient(served []schema.GroupVersionKind, objs ...client.Object) client.Client {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	versions := make([]schema.GroupVersion, 0, 1+len(served))
	versions = append(versions, corev1.SchemeGroupVersion)
	for _, gvk := range served {
		versions = append(versions, gvk.GroupVersion())
	}
	mapper := meta.NewDefaultRESTMapper(versions)
	mapper.Add(corev1.SchemeGroupVersion.WithKind("Node"), meta.RESTScopeRoot)
	for _, gvk := range served {
		scope := meta.RESTScopeRoot
		if gvk.Kind == "Machine" {
			scope = meta.RESTScopeNamespace
		}
		mapper.Add(gvk, scope)
		scheme.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper).WithObjects(objs...).Build()
}

func exists(t *testing.T, c client.Client, obj client.Object) bool {
	t.Helper()
	err := c.Get(context.Background(), client.ObjectKeyFromObject(obj), obj)
	if apierrors.IsNotFound(err) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return true
}

func TestDeleteNodeReplacer(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}}
	c := newClient(nil, node)
	r, err := ReplacerFor(v1alpha1.ReplaceDeleteNode, c, c)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Replace(context.Background(), node); err != nil {
		t.Fatal(err)
	}
	if exists(t, c, node) {
		t.Error("node still exists")
	}
	if err := r.Replace(context.Background(), node); err != nil {
		t.Errorf("replacing an already-deleted node must succeed, got %v", err)
	}
}

func TestKarpenterReplacer(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}}
	mine := object(nodeClaimGVK, "", "gpu-abc", map[string]any{"nodeName": "n1"})
	other := object(nodeClaimGVK, "", "gpu-def", map[string]any{"nodeName": "n2"})
	c := newClient([]schema.GroupVersionKind{nodeClaimGVK}, node, mine, other)
	r, _ := ReplacerFor(v1alpha1.ReplaceKarpenter, c, c)
	if err := r.Replace(context.Background(), node); err != nil {
		t.Fatal(err)
	}
	if exists(t, c, mine) {
		t.Error("the node's NodeClaim was not deleted")
	}
	if !exists(t, c, other) {
		t.Error("another node's NodeClaim was deleted")
	}
	if !exists(t, c, node) {
		t.Error("the Node must be left for Karpenter to remove")
	}
	if err := r.Replace(context.Background(), node); err == nil {
		t.Error("a node with no NodeClaim must be an error, not a silent success")
	}

	bare := newClient(nil, node)
	r, _ = ReplacerFor(v1alpha1.ReplaceKarpenter, bare, bare)
	if err := r.Replace(context.Background(), node); err == nil {
		t.Error("a cluster without Karpenter must be an error")
	}
}

func TestClusterAPIReplacer(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1", Annotations: map[string]string{
		capiMachineAnnotation: "md-0-xyz", capiNamespaceAnnotation: "clusters",
	}}}
	machine := object(machineGVK, "clusters", "md-0-xyz", nil)
	c := newClient([]schema.GroupVersionKind{machineGVK}, node, machine)
	r, _ := ReplacerFor(v1alpha1.ReplaceClusterAPI, c, c)
	if err := r.Replace(context.Background(), node); err != nil {
		t.Fatal(err)
	}
	if exists(t, c, machine) {
		t.Error("the Machine was not deleted")
	}
	plain := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n2"}}
	if err := r.Replace(context.Background(), plain); err == nil {
		t.Error("a node without Cluster API annotations must be an error")
	}
}

func TestReplacerForNone(t *testing.T) {
	if _, err := ReplacerFor(v1alpha1.ReplaceNone, nil, nil); err == nil {
		t.Error("strategy None has no replacer")
	}
}

func TestUsesAccelerator(t *testing.T) {
	pod := func(limits corev1.ResourceList, claims ...corev1.PodResourceClaim) *corev1.Pod {
		return &corev1.Pod{Spec: corev1.PodSpec{
			ResourceClaims: claims,
			Containers:     []corev1.Container{{Resources: corev1.ResourceRequirements{Limits: limits}}},
		}}
	}
	one := resource.MustParse("1")
	cases := map[string]struct {
		pod  *corev1.Pod
		want bool
	}{
		"nvidia gpu":   {pod(corev1.ResourceList{"nvidia.com/gpu": one}), true},
		"amd gpu":      {pod(corev1.ResourceList{"amd.com/gpu": one}), true},
		"efa adapter":  {pod(corev1.ResourceList{"vpc.amazonaws.com/efa": one}), true},
		"dra claim":    {pod(nil, corev1.PodResourceClaim{Name: "gpu"}), true},
		"cpu only":     {pod(corev1.ResourceList{corev1.ResourceCPU: one, corev1.ResourceMemory: one}), false},
		"hugepages":    {pod(corev1.ResourceList{"hugepages-2Mi": one}), false},
		"no resources": {pod(nil), false},
	}
	for name, tc := range cases {
		if got := UsesAccelerator(tc.pod); got != tc.want {
			t.Errorf("%s: UsesAccelerator = %v, want %v", name, got, tc.want)
		}
	}
}
