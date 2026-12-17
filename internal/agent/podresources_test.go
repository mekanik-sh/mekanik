package agent

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"google.golang.org/grpc"
	podresourcesv1 "k8s.io/kubelet/pkg/apis/podresources/v1"
)

type fakeKubelet struct {
	podresourcesv1.UnimplementedPodResourcesListerServer
}

func (fakeKubelet) List(context.Context, *podresourcesv1.ListPodResourcesRequest) (*podresourcesv1.ListPodResourcesResponse, error) {
	return &podresourcesv1.ListPodResourcesResponse{PodResources: []*podresourcesv1.PodResources{
		{Namespace: "ml", Name: "train", Containers: []*podresourcesv1.ContainerResources{
			{Name: "main", Devices: []*podresourcesv1.ContainerDevices{
				{ResourceName: "nvidia.com/gpu", DeviceIds: []string{"GPU-a", "GPU-b"}},
			}},
		}},
		{Namespace: "web", Name: "no-devices", Containers: []*podresourcesv1.ContainerResources{{Name: "main"}}},
	}}, nil
}

func TestKubeletPodDevices(t *testing.T) {
	// A short path: unix socket paths are limited to about 100 characters.
	dir, err := os.MkdirTemp("", "mk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "kubelet.sock")
	lis, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	podresourcesv1.RegisterPodResourcesListerServer(srv, fakeKubelet{})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	got, err := KubeletPodDevices(socket)(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []PodDevice{
		{Pod: "ml/train", Resource: "nvidia.com/gpu", ID: "GPU-a"},
		{Pod: "ml/train", Resource: "nvidia.com/gpu", ID: "GPU-b"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("devices = %+v, want %+v", got, want)
	}

	if _, err := KubeletPodDevices(filepath.Join(dir, "missing.sock"))(context.Background()); err == nil {
		t.Error("a missing socket must be an error, so the caller falls back to every pod")
	}
}
