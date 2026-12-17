package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/mekanik-sh/mekanik/api/v1alpha1"
	"github.com/mekanik-sh/mekanik/internal/health"
)

const (
	budgetRetry  = 30 * time.Second
	startupRetry = 15 * time.Second
	dryRunRetry  = 10 * time.Minute
)

// NodeReconciler turns node conditions into taints and NodeRemediations, and
// releases new nodes once they pass startup validation.
type NodeReconciler struct {
	client.Client
	// APIReader reads straight from the API server. The disruption cap is
	// counted with it so a lagging cache cannot let extra remediations through.
	APIReader client.Reader
	Clock     clock.PassiveClock
	Recorder  events.EventRecorder
}

// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=mekanik-sh.github.io,resources=remediationpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=mekanik-sh.github.io,resources=noderemediations,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=mekanik-sh.github.io,resources=quarantineddevices,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=mekanik-sh.github.io,resources=quarantineddevices/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile handles one node.
func (r *NodeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	node := &corev1.Node{}
	if err := r.Get(ctx, req.NamespacedName, node); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if node.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}

	policies := &v1alpha1.RemediationPolicyList{}
	if err := r.List(ctx, policies); err != nil {
		return ctrl.Result{}, err
	}
	policy := health.PolicyFor(policies.Items, node)
	if policy == nil {
		// No longer governed: stop holding new pods off it. A failed taint is
		// left for a person to clear.
		return ctrl.Result{}, r.patchNode(ctx, node, func(n *corev1.Node) {
			health.RemoveTaint(n, health.TaintProblem)
		})
	}

	now := r.Clock.Now()
	eval := health.Evaluate(node, policy, now)
	if policy.Spec.DryRun {
		return r.reconcileDryRun(node, policy, eval, now), nil
	}
	var result ctrl.Result

	if key := health.StartupTaintKey(policy); key != "" && health.HasTaint(node, key) {
		blocked, err := r.startupBlocker(ctx, node, policy, eval, now)
		if err != nil {
			return ctrl.Result{}, err
		}
		if blocked == "" {
			if err := r.patchNode(ctx, node, func(n *corev1.Node) { health.RemoveTaint(n, key) }); err != nil {
				return ctrl.Result{}, err
			}
			r.Recorder.Eventf(node, nil, corev1.EventTypeNormal, "StartupValidated", "RemoveStartupTaint",
				"Health checks passed; node released for scheduling")
		} else {
			log.V(1).Info("Startup validation pending", "reason", blocked)
			result = sooner(result, startupRetry)
		}
	}

	active, err := activeRemediation(ctx, r.Client, node.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	if active != nil {
		// The remediation reconciler owns the node until it finishes.
		value := health.TaintValue(active.Spec.ConditionType)
		return result, r.patchNode(ctx, node, func(n *corev1.Node) {
			health.SetTaint(n, health.TaintProblem, value, corev1.TaintEffectNoSchedule)
		})
	}

	if len(eval.Problems) == 0 {
		return r.reconcileHealthy(ctx, node, policy, eval, now, result)
	}

	worst := eval.Problems[0]
	if err := r.patchNode(ctx, node, func(n *corev1.Node) {
		if !health.HasTaint(n, health.TaintProblem) {
			r.Recorder.Eventf(node, nil, corev1.EventTypeWarning, "ProblemDetected", "Taint",
				"Condition %s is bad (%s); holding new pods off the node", worst.Rule.Type, worst.Reason)
		}
		health.SetTaint(n, health.TaintProblem, health.TaintValue(worst.Rule.Type), corev1.TaintEffectNoSchedule)
	}); err != nil {
		return ctrl.Result{}, err
	}

	if health.HasTaint(node, health.TaintFailed) {
		// Already given up on; wait for the conditions to heal or a person to act.
		return result, nil
	}
	if now.Before(worst.Deadline) {
		return sooner(result, worst.Deadline.Sub(now)), nil
	}
	allowed, err := r.budgetAllows(ctx, policy)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !allowed {
		r.Recorder.Eventf(node, nil, corev1.EventTypeWarning, "DisruptionCapReached", "Remediate",
			"Remediation for %s is waiting: policy %s maxUnavailable reached", worst.Rule.Type, policy.Name)
		return sooner(result, budgetRetry), nil
	}

	rem := &v1alpha1.NodeRemediation{
		ObjectMeta: metav1.ObjectMeta{Name: remediationName(node.Name, worst.Rule.Type, worst.Since)},
		Spec: v1alpha1.NodeRemediationSpec{
			NodeName:      node.Name,
			PolicyName:    policy.Name,
			ConditionType: worst.Rule.Type,
			Actions:       worst.Rule.Ladder(),
		},
	}
	if err := r.Create(ctx, rem); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return ctrl.Result{}, err
		}
		// Either the cache has not caught up with our own create, or a
		// finished remediation for the same incident is still on record.
		existing := &v1alpha1.NodeRemediation{}
		if err := r.APIReader.Get(ctx, types.NamespacedName{Name: rem.Name}, existing); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		if existing.Status.Phase.Terminal() {
			if err := r.Delete(ctx, existing); err != nil {
				return ctrl.Result{}, client.IgnoreNotFound(err)
			}
		}
		return sooner(result, time.Second), nil
	}
	log.Info("Started remediation", "remediation", rem.Name, "condition", worst.Rule.Type)
	r.Recorder.Eventf(node, rem, corev1.EventTypeWarning, "RemediationStarted", "Remediate",
		"Condition %s outlasted its %s toleration; starting actions %v",
		worst.Rule.Type, worst.Rule.Toleration(), worst.Rule.Ladder())
	return result, nil
}

// reconcileDryRun changes nothing. It reports, as events on the node, what
// would be done; the policy's status carries the same plan in one place.
func (r *NodeReconciler) reconcileDryRun(node *corev1.Node, policy *v1alpha1.RemediationPolicy,
	eval health.Evaluation, now time.Time) ctrl.Result {
	if key := health.StartupTaintKey(policy); key != "" && health.HasTaint(node, key) && eval.AllPresent && len(eval.Problems) == 0 {
		r.Recorder.Eventf(node, nil, corev1.EventTypeNormal, "DryRun", "RemoveStartupTaint",
			"Dry run: would release the node once it has passed startup validation")
	}
	if len(eval.Problems) == 0 {
		if health.HasTaint(node, health.TaintProblem) || health.HasTaint(node, health.TaintFailed) {
			r.Recorder.Eventf(node, nil, corev1.EventTypeNormal, "DryRun", "Untaint",
				"Dry run: would release the node once its conditions have settled")
		}
		return ctrl.Result{}
	}
	worst := eval.Problems[0]
	if now.Before(worst.Deadline) {
		r.Recorder.Eventf(node, nil, corev1.EventTypeNormal, "DryRun", "Taint",
			"Dry run: would hold new pods off the node for %s (%s) and start remediation at %s",
			worst.Rule.Type, worst.Reason, worst.Deadline.UTC().Format(time.RFC3339))
		return ctrl.Result{RequeueAfter: atLeast(worst.Deadline.Sub(now))}
	}
	r.Recorder.Eventf(node, nil, corev1.EventTypeWarning, "DryRun", "Remediate",
		"Dry run: would be remediating %s with actions %v", worst.Rule.Type, worst.Rule.Ladder())
	return ctrl.Result{RequeueAfter: dryRunRetry}
}

// reconcileHealthy lifts the operator's holds from a node with no problem once it has settled.
func (r *NodeReconciler) reconcileHealthy(ctx context.Context, node *corev1.Node, policy *v1alpha1.RemediationPolicy,
	eval health.Evaluation, now time.Time, result ctrl.Result) (ctrl.Result, error) {
	ours := node.Annotations[health.AnnCordonedBy] == health.CordonedByValue
	held := health.HasTaint(node, health.TaintProblem) || health.HasTaint(node, health.TaintFailed) || ours
	if !held {
		return result, nil
	}
	if !eval.Settled(now, policy.Spec.Settle()) {
		return sooner(result, eval.SettleAt(policy.Spec.Settle()).Sub(now)), nil
	}
	if err := r.patchNode(ctx, node, func(n *corev1.Node) {
		health.RemoveTaint(n, health.TaintProblem)
		health.RemoveTaint(n, health.TaintFailed)
		if ours {
			n.Spec.Unschedulable = false
			delete(n.Annotations, health.AnnCordonedBy)
		}
	}); err != nil {
		return ctrl.Result{}, err
	}
	r.Recorder.Eventf(node, nil, corev1.EventTypeNormal, "Recovered", "Untaint",
		"All conditions healthy for %s; node released for scheduling", policy.Spec.Settle())
	return result, nil
}

// startupBlocker returns why a new node cannot be released yet, or "" when it can.
func (r *NodeReconciler) startupBlocker(ctx context.Context, node *corev1.Node, policy *v1alpha1.RemediationPolicy,
	eval health.Evaluation, now time.Time) (string, error) {
	if !eval.AllPresent {
		return "not every condition has been reported yet", nil
	}
	if len(eval.Problems) > 0 {
		return fmt.Sprintf("condition %s is bad", eval.Problems[0].Rule.Type), nil
	}
	required := int32(2)
	if policy.Spec.Startup.RequiredHealthyCycles != nil {
		required = *policy.Spec.Startup.RequiredHealthyCycles
	}
	if cycles := health.HealthyCycles(node); int32(cycles) < required {
		return fmt.Sprintf("%d of %d healthy check cycles", cycles, required), nil
	}
	if required == 0 && !eval.Settled(now, policy.Spec.Settle()) {
		return "conditions have not settled", nil
	}
	uuids := health.SplitList(node.Annotations[health.AnnDeviceUUIDs])
	if len(uuids) == 0 {
		return "", nil
	}
	quarantined := &v1alpha1.QuarantinedDeviceList{}
	if err := r.List(ctx, quarantined); err != nil {
		return "", err
	}
	present := map[string]bool{}
	for _, u := range uuids {
		present[u] = true
	}
	for _, q := range quarantined.Items {
		// A record made by hand has no failures and always holds the node. One
		// the operator made holds it once the device has failed often enough.
		counted := q.Status.Failures == 0 || q.Status.Failures >= policy.Spec.QuarantineThreshold()
		if present[q.Spec.UUID] && counted {
			r.Recorder.Eventf(node, &q, corev1.EventTypeWarning, "QuarantinedDevice", "HoldStartupTaint",
				"Device %s is quarantined (%s); node is not released", q.Spec.UUID, q.Spec.Reason)
			return "device " + q.Spec.UUID + " is quarantined", nil
		}
	}
	return "", nil
}

// budgetAllows reports whether the policy's disruption cap leaves room for one more remediation.
func (r *NodeReconciler) budgetAllows(ctx context.Context, policy *v1alpha1.RemediationPolicy) (bool, error) {
	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes); err != nil {
		return false, err
	}
	governed := 0
	disrupted := map[string]bool{}
	for i := range nodes.Items {
		n := &nodes.Items[i]
		if !health.Matches(policy, n) {
			continue
		}
		governed++
		if health.HasTaint(n, health.TaintFailed) {
			disrupted[n.Name] = true
		}
	}
	rems := &v1alpha1.NodeRemediationList{}
	if err := r.APIReader.List(ctx, rems); err != nil {
		return false, err
	}
	for i := range rems.Items {
		rem := &rems.Items[i]
		if rem.Spec.PolicyName == policy.Name && !rem.Status.Phase.Terminal() {
			disrupted[rem.Spec.NodeName] = true
		}
	}
	maxUnavailable := intstr.FromInt32(1)
	if policy.Spec.MaxUnavailable != nil {
		maxUnavailable = *policy.Spec.MaxUnavailable
	}
	limit, err := intstr.GetScaledValueFromIntOrPercent(&maxUnavailable, governed, true)
	if err != nil {
		return false, fmt.Errorf("policy %s maxUnavailable: %w", policy.Name, err)
	}
	return len(disrupted) < limit, nil
}

// patchNode applies mutate and sends the change with an optimistic lock, so a
// concurrent taint change by someone else is retried rather than overwritten.
func (r *NodeReconciler) patchNode(ctx context.Context, node *corev1.Node, mutate func(*corev1.Node)) error {
	return patchNode(ctx, r.Client, node, mutate)
}

func patchNode(ctx context.Context, c client.Client, node *corev1.Node, mutate func(*corev1.Node)) error {
	orig := node.DeepCopy()
	mutate(node)
	if nodeHoldsEqual(orig, node) {
		return nil
	}
	return c.Patch(ctx, node, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{}))
}

func nodeHoldsEqual(a, b *corev1.Node) bool {
	if a.Spec.Unschedulable != b.Spec.Unschedulable || len(a.Spec.Taints) != len(b.Spec.Taints) ||
		a.Annotations[health.AnnCordonedBy] != b.Annotations[health.AnnCordonedBy] {
		return false
	}
	for i := range a.Spec.Taints {
		if a.Spec.Taints[i].Key != b.Spec.Taints[i].Key || a.Spec.Taints[i].Value != b.Spec.Taints[i].Value ||
			a.Spec.Taints[i].Effect != b.Spec.Taints[i].Effect {
			return false
		}
	}
	return true
}

// activeRemediation returns the node's unfinished NodeRemediation, or nil.
func activeRemediation(ctx context.Context, c client.Reader, nodeName string) (*v1alpha1.NodeRemediation, error) {
	rems := &v1alpha1.NodeRemediationList{}
	if err := c.List(ctx, rems); err != nil {
		return nil, err
	}
	for i := range rems.Items {
		if rems.Items[i].Spec.NodeName == nodeName && !rems.Items[i].Status.Phase.Terminal() {
			return &rems.Items[i], nil
		}
	}
	return nil, nil
}

// remediationName is deterministic per incident, so a repeated create for the
// same node, condition and onset collides instead of duplicating.
func remediationName(nodeName, conditionType string, since time.Time) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%d", nodeName, conditionType, since.Unix())))
	prefix := nodeName
	if len(prefix) > 200 {
		prefix = strings.TrimRight(prefix[:200], "-.")
	}
	return prefix + "-" + hex.EncodeToString(sum[:5])
}

func sooner(res ctrl.Result, d time.Duration) ctrl.Result {
	if d < time.Second {
		d = time.Second
	}
	if res.RequeueAfter == 0 || d < res.RequeueAfter {
		res.RequeueAfter = d
	}
	return res
}

// SetupWithManager sets up the controller with the Manager.
func (r *NodeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	allNodes := func(ctx context.Context, _ client.Object) []reconcile.Request {
		nodes := &corev1.NodeList{}
		if err := r.List(ctx, nodes); err != nil {
			return nil
		}
		reqs := make([]reconcile.Request, 0, len(nodes.Items))
		for _, n := range nodes.Items {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{Name: n.Name}})
		}
		return reqs
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&corev1.Node{}).
		Watches(&v1alpha1.NodeRemediation{}, handler.EnqueueRequestsFromMapFunc(
			func(_ context.Context, obj client.Object) []reconcile.Request {
				rem, ok := obj.(*v1alpha1.NodeRemediation)
				if !ok {
					return nil
				}
				return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: rem.Spec.NodeName}}}
			})).
		Watches(&v1alpha1.RemediationPolicy{}, handler.EnqueueRequestsFromMapFunc(allNodes)).
		Watches(&v1alpha1.QuarantinedDevice{}, handler.EnqueueRequestsFromMapFunc(allNodes)).
		// One at a time, so the disruption cap is checked and consumed serially.
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		Named("node").
		Complete(r)
}
