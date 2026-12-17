package agent

import (
	"context"
	"slices"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	podresourcesv1 "k8s.io/kubelet/pkg/apis/podresources/v1"
)

// DefaultPodResourcesSocket is where the kubelet serves which pod holds which device.
const DefaultPodResourcesSocket = "/var/lib/kubelet/pod-resources/kubelet.sock"

// nvidiaResourcePrefix marks devices that are GPUs or parts of one, whatever their ID looks like.
const nvidiaResourcePrefix = "nvidia.com/"

// PodDevice is one device the kubelet handed to a pod.
type PodDevice struct {
	// Pod is "namespace/name".
	Pod      string
	Resource string
	ID       string
}

// KubeletPodDevices asks the kubelet's pod-resources API which devices each pod holds.
func KubeletPodDevices(socket string) func(ctx context.Context) ([]PodDevice, error) {
	return func(ctx context.Context) ([]PodDevice, error) {
		conn, err := grpc.NewClient("unix://"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			return nil, err
		}
		defer func() { _ = conn.Close() }()
		resp, err := podresourcesv1.NewPodResourcesListerClient(conn).List(ctx, &podresourcesv1.ListPodResourcesRequest{})
		if err != nil {
			return nil, err
		}
		var out []PodDevice
		for _, pod := range resp.GetPodResources() {
			for _, c := range pod.GetContainers() {
				for _, d := range c.GetDevices() {
					for _, id := range d.GetDeviceIds() {
						out = append(out, PodDevice{Pod: pod.GetNamespace() + "/" + pod.GetName(), Resource: d.GetResourceName(), ID: id})
					}
				}
			}
		}
		return out, nil
	}
}

// PodsOnFaultyDevices returns the pods that hold a faulty device, sorted.
// A device ID is a GPU UUID, optionally followed by "::n" when the GPU is
// shared. An NVIDIA device that matches no known GPU, such as a MIG slice,
// cannot be placed, so its pod is listed too: wrongly sparing a pod on the
// faulty GPU is worse than killing one that was not on it.
func PodsOnFaultyDevices(held []PodDevice, known, faulty []string) []string {
	var pods []string
	for _, d := range held {
		gpu, _, _ := strings.Cut(d.ID, "::")
		unplaced := !slices.Contains(known, gpu) && strings.HasPrefix(d.Resource, nvidiaResourcePrefix)
		if (slices.Contains(faulty, gpu) || unplaced) && !slices.Contains(pods, d.Pod) {
			pods = append(pods, d.Pod)
		}
	}
	slices.Sort(pods)
	return pods
}
