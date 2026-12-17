package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/mekanik-sh/mekanik/api/v1alpha1"
	"github.com/mekanik-sh/mekanik/internal/health"
)

const policyStatusInterval = 30 * time.Second

// RemediationPolicyReconciler keeps each policy's status counts current.
type RemediationPolicyReconciler struct {
	client.Client
	Clock clock.PassiveClock
}

// +kubebuilder:rbac:groups=mekanik-sh.github.io,resources=remediationpolicies/status,verbs=get;update;patch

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
	if status.HeldNodes, err = r.held(ctx, policy); err != nil {
		return ctrl.Result{}, err
	}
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

// held explains each governed node that is not healthy.
func (r *RemediationPolicyReconciler) held(ctx context.Context, policy *v1alpha1.RemediationPolicy) ([]v1alpha1.HeldNode, error) {
	policies := &v1alpha1.RemediationPolicyList{}
	if err := r.List(ctx, policies); err != nil {
		return nil, err
	}
	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes); err != nil {
		return nil, err
	}
	rems := &v1alpha1.NodeRemediationList{}
	if err := r.List(ctx, rems); err != nil {
		return nil, err
	}
	running := map[string]*v1alpha1.NodeRemediation{}
	for i := range rems.Items {
		if rem := &rems.Items[i]; rem.Status.Phase == v1alpha1.PhaseRunning || rem.Status.Phase == "" {
			running[rem.Spec.NodeName] = rem
		}
	}
	now := r.Clock.Now()
	var out []v1alpha1.HeldNode
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if governing := health.PolicyFor(policies.Items, node); governing == nil || governing.Name != policy.Name {
			continue
		}
		rem := running[node.Name]
		state := health.Classify(node, policy, rem != nil, now)
		if state == health.StateHealthy {
			continue
		}
		entry := v1alpha1.HeldNode{Node: node.Name, State: state}
		eval := health.Evaluate(node, policy, now)
		if len(eval.Problems) > 0 {
			worst := eval.Problems[0]
			entry.Condition, entry.Reason = worst.Rule.Type, worst.Reason
			entry.Since = &metav1.Time{Time: worst.Since}
			if cond := health.FindCondition(node, worst.Rule.Type); cond != nil {
				entry.Message = cond.Message
			}
		}
		entry.Next = nextStep(state, policy, rem, eval, now)
		out = append(out, entry)
	}
	slices.SortStableFunc(out, func(a, b v1alpha1.HeldNode) int { return strings.Compare(a.Node, b.Node) })
	if len(out) > maxPlanEntries {
		out = out[:maxPlanEntries]
	}
	return out, nil
}

// nextStep words what will happen to a held node.
func nextStep(state string, policy *v1alpha1.RemediationPolicy, rem *v1alpha1.NodeRemediation,
	eval health.Evaluation, now time.Time) string {
	switch state {
	case health.StateRemediating:
		if rem == nil {
			return "remediation is running"
		}
		return fmt.Sprintf("remediation is running: %s (%s)", rem.CurrentAction(), rem.Status.ActionState)
	case health.StateFailed:
		if len(eval.Problems) == 0 {
			return "isolated; conditions are healthy again, the node is released once they have settled"
		}
		return "isolated after remediation; released when its conditions are healthy again"
	case health.StateUnvalidated:
		return "waiting for startup validation"
	}
	if len(eval.Problems) == 0 {
		return "conditions are healthy again; the taint is removed once they have settled"
	}
	worst := eval.Problems[0]
	what := fmt.Sprintf("remediation (%s)", joinActions(worst.Rule.Ladder()))
	if policy.Spec.DryRun {
		what = "dry run: " + what + " would"
	} else {
		what += " will"
	}
	if now.Before(worst.Deadline) {
		return fmt.Sprintf("held; %s start at %s if it has not cleared", what, worst.Deadline.UTC().Format(time.RFC3339))
	}
	return fmt.Sprintf("held; %s start as soon as the disruption cap allows", what)
}

func joinActions(actions []v1alpha1.ActionType) string {
	parts := make([]string, len(actions))
	for i, a := range actions {
		parts[i] = string(a)
	}
	return strings.Join(parts, ", ")
}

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
	slices.SortStableFunc(entries, func(a, b v1alpha1.PlannedRemediation) int {
		if c := a.RemediateAfter.Compare(b.RemediateAfter.Time); c != 0 {
			return c
		}
		return strings.Compare(a.Node, b.Node)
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
