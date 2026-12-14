package controller

import (
	"context"
	"time"

	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/Deepak-du/mekanik/api/v1alpha1"
)

const policyStatusInterval = 30 * time.Second

// RemediationPolicyReconciler keeps each policy's status counts current.
type RemediationPolicyReconciler struct {
	client.Client
	Clock clock.PassiveClock
}

// +kubebuilder:rbac:groups=mekanik.sh,resources=remediationpolicies/status,verbs=get;update;patch

// Reconcile recounts the nodes a policy governs.
func (r *RemediationPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	policy := &v1alpha1.RemediationPolicy{}
	if err := r.Get(ctx, req.NamespacedName, policy); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	counts, err := policyStates(ctx, r.Client, r.Clock.Now())
	if err != nil {
		return ctrl.Result{}, err
	}
	states := counts[policy.Name]
	status := v1alpha1.RemediationPolicyStatus{
		Healthy:     states["healthy"],
		Problem:     states["problem"],
		Remediating: states["remediating"],
		Failed:      states["failed"],
		Unvalidated: states["unvalidated"],
	}
	status.Nodes = status.Healthy + status.Problem + status.Remediating + status.Failed + status.Unvalidated
	if status != policy.Status {
		orig := policy.DeepCopy()
		policy.Status = status
		if err := r.Status().Patch(ctx, policy, client.MergeFrom(orig)); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}
	return ctrl.Result{RequeueAfter: policyStatusInterval}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *RemediationPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.RemediationPolicy{}).
		Named("remediationpolicy").
		Complete(r)
}
