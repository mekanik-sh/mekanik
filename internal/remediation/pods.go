// Package remediation holds the node-level actions the remediation reconciler runs.
package remediation

import (
	"context"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/mekanik-sh/mekanik/internal/health"
)

// DisruptionReason is the reason set on the DisruptionTarget condition of pods
// this operator kills. A Job podFailurePolicy can match it to retry the pod
// without counting the failure against the application.
const DisruptionReason = "MekanikRemediation"

const (
	mirrorPodAnnotation = "kubernetes.io/config.mirror"
	evictionAttempt     = 3 * time.Second
)

func podsOnNode(ctx context.Context, reader client.Reader, nodeName string) ([]corev1.Pod, error) {
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.MatchingFields{"spec.nodeName": nodeName}); err != nil {
		return nil, err
	}
	return pods.Items, nil
}

// movable reports whether a pod is one a drain should move: not a mirror pod,
// not owned by a DaemonSet, and not already finished.
func movable(pod *corev1.Pod) bool {
	if _, mirror := pod.Annotations[mirrorPodAnnotation]; mirror {
		return false
	}
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return false
	}
	for _, ref := range pod.OwnerReferences {
		if ref.Kind == "DaemonSet" && ref.Controller != nil && *ref.Controller {
			return false
		}
	}
	return true
}

// UsesAccelerator reports whether a pod holds a device: it requests an
// extended resource such as nvidia.com/gpu, or it has a DRA resource claim.
func UsesAccelerator(pod *corev1.Pod) bool {
	if len(pod.Spec.ResourceClaims) > 0 {
		return true
	}
	containers := append(append([]corev1.Container{}, pod.Spec.InitContainers...), pod.Spec.Containers...)
	for _, c := range containers {
		for name := range c.Resources.Limits {
			if isExtended(name) {
				return true
			}
		}
		for name := range c.Resources.Requests {
			if isExtended(name) {
				return true
			}
		}
	}
	return false
}

func isExtended(name corev1.ResourceName) bool {
	s := string(name)
	return strings.Contains(s, "/") && !strings.HasPrefix(s, "kubernetes.io/") &&
		!strings.HasPrefix(s, corev1.ResourceHugePagesPrefix) &&
		!strings.HasPrefix(s, corev1.ResourceAttachableVolumesPrefix)
}

// KillAcceleratorPods deletes the movable pods on the node that hold a device,
// marking each as disrupted by the platform first. With only set it spares
// the pods that are not in it ("namespace/name"), except those with a DRA
// claim, whose device is not known. It returns how many it deleted.
func KillAcceleratorPods(ctx context.Context, c client.Client, reader client.Reader, nodeName string,
	only map[string]bool) (int, error) {
	pods, err := podsOnNode(ctx, reader, nodeName)
	if err != nil {
		return 0, err
	}
	killed := 0
	for i := range pods {
		pod := &pods[i]
		if !movable(pod) || !UsesAccelerator(pod) || pod.DeletionTimestamp != nil {
			continue
		}
		if only != nil && !only[pod.Namespace+"/"+pod.Name] && len(pod.Spec.ResourceClaims) == 0 {
			continue
		}
		if err := markDisrupted(ctx, c, pod, "Deleted to clear a device fault on node "+nodeName); err != nil {
			return killed, err
		}
		if err := c.Delete(ctx, pod); err != nil && !apierrors.IsNotFound(err) {
			return killed, err
		}
		killed++
	}
	return killed, nil
}

func markDisrupted(ctx context.Context, c client.Client, pod *corev1.Pod, message string) error {
	orig := pod.DeepCopy()
	cond := corev1.PodCondition{
		Type:               corev1.DisruptionTarget,
		Status:             corev1.ConditionTrue,
		Reason:             DisruptionReason,
		Message:            message,
		LastTransitionTime: metav1.Now(),
	}
	replaced := false
	for i := range pod.Status.Conditions {
		if pod.Status.Conditions[i].Type == corev1.DisruptionTarget {
			pod.Status.Conditions[i] = cond
			replaced = true
		}
	}
	if !replaced {
		pod.Status.Conditions = append(pod.Status.Conditions, cond)
	}
	err := c.Status().Patch(ctx, pod, client.StrategicMergeFrom(orig))
	return client.IgnoreNotFound(err)
}

// Cordon marks the node unschedulable. It records that this operator did so
// only when the node was schedulable before, so someone else's cordon is never undone.
func Cordon(node *corev1.Node) {
	if node.Spec.Unschedulable {
		return
	}
	node.Spec.Unschedulable = true
	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}
	node.Annotations[health.AnnCordonedBy] = health.CordonedByValue
}

// Drain moves the movable pods off the node and returns how many are still
// there. Pods are evicted, which respects PodDisruptionBudgets; with force
// they are deleted directly instead.
func Drain(ctx context.Context, c client.Client, reader client.Reader, nodeName string, force bool) (int, error) {
	pods, err := podsOnNode(ctx, reader, nodeName)
	if err != nil {
		return 0, err
	}
	remaining := 0
	for i := range pods {
		pod := &pods[i]
		if !movable(pod) {
			continue
		}
		remaining++
		if pod.DeletionTimestamp != nil {
			continue
		}
		if force {
			if err := markDisrupted(ctx, c, pod, "Deleted to drain unhealthy node "+nodeName); err != nil {
				return remaining, err
			}
			err = c.Delete(ctx, pod)
		} else {
			// The client retries a budget-blocked eviction by itself for a
			// long time. Bound each attempt; the next pass tries again.
			ectx, cancel := context.WithTimeout(ctx, evictionAttempt)
			err = c.SubResource("eviction").Create(ectx, pod, &policyv1.Eviction{})
			blocked := ectx.Err() != nil && ctx.Err() == nil
			cancel()
			if blocked {
				continue
			}
		}
		switch {
		case err == nil, apierrors.IsNotFound(err):
		case apierrors.IsTooManyRequests(err):
			// Blocked by a PodDisruptionBudget; try again on the next pass.
		default:
			return remaining, err
		}
	}
	return remaining, nil
}
