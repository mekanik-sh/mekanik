package controller

import (
	"context"
	"fmt"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/Deepak-du/mekanik/api/v1alpha1"
	"github.com/Deepak-du/mekanik/internal/health"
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
	if policy.Spec.DryRun {
		if status.DryRunPlan, status.DryRunDue, err = r.plan(ctx, policy); err != nil {
			return ctrl.Result{}, err
		}
	}
	if !equality.Semantic.DeepEqual(status, policy.Status) {
		orig := policy.DeepCopy()
		policy.Status = status
		if err := r.Status().Patch(ctx, policy, client.MergeFrom(orig)); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}
	return ctrl.Result{RequeueAfter: policyStatusInterval}, nil
}

const maxPlanEntries = 100

// plan works out what the policy would do to each of its problem nodes if it
// were not in dry-run mode, including which due remediations the disruption
// cap would hold back.
func (r *RemediationPolicyReconciler) plan(ctx context.Context, policy *v1alpha1.RemediationPolicy) ([]v1alpha1.PlannedRemediation, int32, error) {
	policies := &v1alpha1.RemediationPolicyList{}
	if err := r.List(ctx, policies); err != nil {
		return nil, 0, err
	}
	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes); err != nil {
		return nil, 0, err
	}
	now := r.Clock.Now()
	governed := 0
	var entries []v1alpha1.PlannedRemediation
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if governing := health.PolicyFor(policies.Items, node); governing == nil || governing.Name != policy.Name {
			continue
		}
		governed++
		eval := health.Evaluate(node, policy, now)
		if len(eval.Problems) == 0 {
			continue
		}
		worst := eval.Problems[0]
		entries = append(entries, v1alpha1.PlannedRemediation{
			Node: node.Name, Condition: worst.Rule.Type, Reason: worst.Reason,
			Since: metav1.NewTime(worst.Since), RemediateAfter: metav1.NewTime(worst.Deadline),
			Due: !now.Before(worst.Deadline), Actions: worst.Rule.Ladder(),
		})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if !entries[i].RemediateAfter.Equal(&entries[j].RemediateAfter) {
			return entries[i].RemediateAfter.Before(&entries[j].RemediateAfter)
		}
		return entries[i].Node < entries[j].Node
	})
	maxUnavailable := intstr.FromInt32(1)
	if policy.Spec.MaxUnavailable != nil {
		maxUnavailable = *policy.Spec.MaxUnavailable
	}
	limit, err := intstr.GetScaledValueFromIntOrPercent(&maxUnavailable, governed, true)
	if err != nil {
		return nil, 0, fmt.Errorf("policy %s maxUnavailable: %w", policy.Name, err)
	}
	var due int32
	for i := range entries {
		if entries[i].Due {
			due++
			entries[i].BlockedByCap = int(due) > limit
		}
	}
	if len(entries) > maxPlanEntries {
		entries = entries[:maxPlanEntries]
	}
	return entries, due, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *RemediationPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.RemediationPolicy{}).
		Named("remediationpolicy").
		Complete(r)
}
