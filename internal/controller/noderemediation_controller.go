package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/mekanik-sh/mekanik/api/v1alpha1"
	"github.com/mekanik-sh/mekanik/internal/health"
	"github.com/mekanik-sh/mekanik/internal/remediation"
)

const (
	drainPoll = 5 * time.Second
	// drainForceGrace is how long force-deleted pods get to terminate before
	// the node is acted on regardless.
	drainForceGrace = time.Minute
	defaultTTL      = 24 * time.Hour
)

// NodeRemediationReconciler walks a NodeRemediation's action ladder.
type NodeRemediationReconciler struct {
	client.Client
	APIReader client.Reader
	Clock     clock.PassiveClock
	Recorder  events.EventRecorder
}

// +kubebuilder:rbac:groups=mekanik-sh.github.io,resources=noderemediations/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups="",resources=pods/status,verbs=patch
// +kubebuilder:rbac:groups="",resources=pods/eviction,verbs=create
// +kubebuilder:rbac:groups=karpenter.sh,resources=nodeclaims,verbs=get;list;delete
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machines,verbs=get;list;delete

// Reconcile advances one NodeRemediation by at most one step.
func (r *NodeRemediationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	rem := &v1alpha1.NodeRemediation{}
	if err := r.Get(ctx, req.NamespacedName, rem); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	now := r.Clock.Now()

	policy := &v1alpha1.RemediationPolicy{}
	policyErr := r.Get(ctx, types.NamespacedName{Name: rem.Spec.PolicyName}, policy)
	if policyErr != nil && !apierrors.IsNotFound(policyErr) {
		return ctrl.Result{}, policyErr
	}

	if rem.Status.Phase.Terminal() {
		ttl := defaultTTL
		if policyErr == nil {
			ttl = policy.Spec.TTL()
		}
		expires := rem.CreationTimestamp.Add(ttl)
		if rem.Status.CompletionTime != nil {
			expires = rem.Status.CompletionTime.Add(ttl)
		}
		if now.Before(expires) {
			return ctrl.Result{RequeueAfter: expires.Sub(now)}, nil
		}
		return ctrl.Result{}, client.IgnoreNotFound(r.Delete(ctx, rem))
	}

	if policyErr == nil && policy.Spec.DryRun {
		// Switched to dry run mid-remediation: hold where it is.
		return ctrl.Result{RequeueAfter: time.Minute}, nil
	}

	orig := rem.DeepCopy()
	result, err := r.step(ctx, rem, policy, policyErr != nil, now)
	if !equality.Semantic.DeepEqual(orig.Status, rem.Status) {
		if perr := r.Status().Patch(ctx, rem, client.MergeFrom(orig)); perr != nil {
			return ctrl.Result{}, client.IgnoreNotFound(perr)
		}
	}
	return result, err
}

func (r *NodeRemediationReconciler) step(ctx context.Context, rem *v1alpha1.NodeRemediation,
	policy *v1alpha1.RemediationPolicy, policyGone bool, now time.Time) (ctrl.Result, error) {

	node := &corev1.Node{}
	if err := r.Get(ctx, types.NamespacedName{Name: rem.Spec.NodeName}, node); err != nil {
		if apierrors.IsNotFound(err) {
			r.finish(rem, nil, v1alpha1.PhaseReplaced, "NodeGone", "node no longer exists", now)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if policyGone {
		r.finish(rem, node, v1alpha1.PhaseFailed, "PolicyGone", "policy "+rem.Spec.PolicyName+" no longer exists", now)
		return ctrl.Result{}, nil
	}

	st := &rem.Status
	if st.Phase == "" {
		st.Phase = v1alpha1.PhaseRunning
		st.ActionState = v1alpha1.ActionPending
		st.StartTime = &metav1.Time{Time: now}
		return ctrl.Result{}, nil // the status write triggers the next step
	}

	eval := health.Evaluate(node, policy, now)
	action := rem.CurrentAction()
	timeout := policy.Spec.ActionWait()
	settle := policy.Spec.Settle()

	switch st.ActionState {
	case v1alpha1.ActionPending:
		if len(eval.Problems) == 0 {
			// The condition cleared between actions; do not escalate a healthy node.
			if eval.Settled(now, settle) {
				r.finish(rem, node, v1alpha1.PhaseRecovered, "Cleared", "conditions cleared without further action", now)
				return ctrl.Result{}, nil
			}
			return ctrl.Result{RequeueAfter: atLeast(eval.SettleAt(settle).Sub(now))}, nil
		}
		st.ActionStartedAt = &metav1.Time{Time: now}
		switch action {
		case v1alpha1.ActionKillPods:
			if err := r.killPods(ctx, rem, node); err != nil {
				return ctrl.Result{}, err
			}
			st.ActionState = v1alpha1.ActionWaiting
		case v1alpha1.ActionResetGPU:
			r.Recorder.Eventf(node, rem, corev1.EventTypeWarning, "ResetGPU", "ResetGPU",
				"Asked the node agent to reset GPUs to clear %s", rem.Spec.ConditionType)
			st.ActionState = v1alpha1.ActionRequested
		case v1alpha1.ActionReboot, v1alpha1.ActionReplace:
			if err := patchNode(ctx, r.Client, node, remediation.Cordon); err != nil {
				return ctrl.Result{}, err
			}
			r.Recorder.Eventf(node, rem, corev1.EventTypeWarning, "Drain", "Drain",
				"Draining node ahead of %s for %s", action, rem.Spec.ConditionType)
			st.DrainStartedAt = &metav1.Time{Time: now}
			st.ActionState = v1alpha1.ActionDraining
		default:
			return ctrl.Result{}, r.advance(ctx, rem, node, "UnknownAction", "", now)
		}
		return ctrl.Result{}, nil

	case v1alpha1.ActionDraining:
		elapsed := now.Sub(st.DrainStartedAt.Time)
		force := policy.Spec.OverridePDBs() && elapsed >= policy.Spec.DrainTimeout()
		remaining, err := remediation.Drain(ctx, r.Client, r.APIReader, node.Name, force)
		if err != nil {
			return ctrl.Result{}, err
		}
		if remaining > 0 && (!force || elapsed < policy.Spec.DrainTimeout()+drainForceGrace) {
			return ctrl.Result{RequeueAfter: drainPoll}, nil
		}
		if action == v1alpha1.ActionReboot {
			r.Recorder.Eventf(node, rem, corev1.EventTypeWarning, "Reboot", "Reboot",
				"Asked the node agent to reboot the node to clear %s", rem.Spec.ConditionType)
			st.ActionStartedAt = &metav1.Time{Time: now}
			st.ActionState = v1alpha1.ActionRequested
			return ctrl.Result{}, nil
		}
		return r.replace(ctx, rem, node, policy, now)

	case v1alpha1.ActionRequested:
		if res := st.AgentResult; res != nil && res.ActionIndex == st.ActionIndex && res.Action == action {
			if !res.Succeeded {
				return ctrl.Result{}, r.advance(ctx, rem, node, "AgentFailed", res.Message, now)
			}
			st.ActionStartedAt = res.CompletedAt.DeepCopy()
			st.ActionState = v1alpha1.ActionWaiting
			return ctrl.Result{}, nil
		}
		if deadline := st.ActionStartedAt.Add(timeout); now.Before(deadline) {
			return ctrl.Result{RequeueAfter: atLeast(deadline.Sub(now))}, nil
		}
		return ctrl.Result{}, r.advance(ctx, rem, node, "AgentTimeout", "node agent did not report within "+timeout.String(), now)

	case v1alpha1.ActionWaiting:
		if eval.Settled(now, settle) {
			r.finish(rem, node, v1alpha1.PhaseRecovered, "Cleared", string(action)+" cleared the condition", now)
			return ctrl.Result{}, nil
		}
		deadline := st.ActionStartedAt.Add(timeout)
		if len(eval.Problems) == 0 {
			// Healthy but not yet settled: give it the settle window even past the deadline.
			return ctrl.Result{RequeueAfter: atLeast(eval.SettleAt(settle).Sub(now))}, nil
		}
		if now.Before(deadline) {
			return ctrl.Result{RequeueAfter: atLeast(deadline.Sub(now))}, nil
		}
		return ctrl.Result{}, r.advance(ctx, rem, node, "NotCleared", "condition still bad after "+timeout.String(), now)
	}

	st.ActionState = v1alpha1.ActionPending
	return ctrl.Result{}, nil
}

// replace quarantines the blamed devices and hands the drained node to the replace strategy.
func (r *NodeRemediationReconciler) replace(ctx context.Context, rem *v1alpha1.NodeRemediation, node *corev1.Node,
	policy *v1alpha1.RemediationPolicy, now time.Time) (ctrl.Result, error) {
	faulty := health.SplitList(node.Annotations[health.AnnFaultyUUIDs])
	for _, uuid := range faulty {
		if err := r.quarantine(ctx, uuid, rem, now); err != nil {
			return ctrl.Result{}, err
		}
	}
	rem.Status.QuarantinedDevices = faulty

	strategy := policy.Spec.Strategy()
	if strategy == v1alpha1.ReplaceNone {
		if err := patchNode(ctx, r.Client, node, func(n *corev1.Node) {
			health.SetTaint(n, health.TaintFailed, health.TaintValue(rem.Spec.ConditionType), corev1.TaintEffectNoSchedule)
		}); err != nil {
			return ctrl.Result{}, err
		}
		r.finish(rem, node, v1alpha1.PhaseIsolated, "Isolated",
			"node drained and left cordoned for manual repair", now)
		return ctrl.Result{}, nil
	}
	replacer, err := remediation.ReplacerFor(strategy, r.Client, r.APIReader)
	if err == nil {
		err = replacer.Replace(ctx, node)
	}
	if err != nil {
		r.Recorder.Eventf(node, rem, corev1.EventTypeWarning, "ReplaceFailed", "Replace", "%v", err)
		return ctrl.Result{}, err
	}
	r.finish(rem, node, v1alpha1.PhaseReplaced, "Replaced", "node handed to replace strategy "+string(strategy), now)
	return ctrl.Result{}, nil
}

// killPods deletes the pods on the node's faulty devices, or every pod that
// holds a device when the agent could not tell which those are.
func (r *NodeRemediationReconciler) killPods(ctx context.Context, rem *v1alpha1.NodeRemediation, node *corev1.Node) error {
	only, scoped := health.FaultyPods(node)
	killed, err := remediation.KillAcceleratorPods(ctx, r.Client, r.APIReader, node.Name, only)
	if err != nil {
		return err
	}
	which := "holding devices"
	if scoped {
		which = "on the faulty devices"
	}
	logf.FromContext(ctx).Info("Killed accelerator pods", "node", node.Name, "pods", killed, "scoped", scoped)
	r.Recorder.Eventf(node, rem, corev1.EventTypeWarning, "KillPods", "KillPods",
		"Deleted %d pod(s) %s to clear %s", killed, which, rem.Spec.ConditionType)
	return nil
}

func (r *NodeRemediationReconciler) quarantine(ctx context.Context, uuid string, rem *v1alpha1.NodeRemediation, now time.Time) error {
	dev := &v1alpha1.QuarantinedDevice{}
	name := deviceName(uuid)
	err := r.APIReader.Get(ctx, types.NamespacedName{Name: name}, dev)
	if apierrors.IsNotFound(err) {
		dev = &v1alpha1.QuarantinedDevice{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: v1alpha1.QuarantinedDeviceSpec{
				UUID:   uuid,
				Reason: fmt.Sprintf("%s on node %s", rem.Spec.ConditionType, rem.Spec.NodeName),
			},
		}
		err = r.Create(ctx, dev)
	}
	if err != nil {
		return err
	}
	if dev.Status.LastSeen != nil && dev.Status.LastNode == rem.Spec.NodeName &&
		!dev.Status.LastSeen.Time.Before(rem.CreationTimestamp.Time) {
		return nil // already counted for this remediation
	}
	orig := dev.DeepCopy()
	dev.Status.Failures++
	dev.Status.LastNode = rem.Spec.NodeName
	dev.Status.LastCondition = rem.Spec.ConditionType
	dev.Status.LastSeen = &metav1.Time{Time: now}
	return r.Status().Patch(ctx, dev, client.MergeFrom(orig))
}

// advance closes the current action as unsuccessful and moves to the next
// rung. Past the last rung the node gets the failed taint and the remediation fails.
func (r *NodeRemediationReconciler) advance(ctx context.Context, rem *v1alpha1.NodeRemediation, node *corev1.Node,
	result, message string, now time.Time) error {
	if int(rem.Status.ActionIndex)+1 >= len(rem.Spec.Actions) {
		if err := patchNode(ctx, r.Client, node, func(n *corev1.Node) {
			health.SetTaint(n, health.TaintFailed, health.TaintValue(rem.Spec.ConditionType), corev1.TaintEffectNoSchedule)
		}); err != nil {
			return err
		}
		r.record(rem, result, message, now)
		r.finish(rem, node, v1alpha1.PhaseFailed, "", "no action cleared "+rem.Spec.ConditionType, now)
		return nil
	}
	r.record(rem, result, message, now)
	st := &rem.Status
	st.ActionIndex++
	st.ActionState = v1alpha1.ActionPending
	st.ActionStartedAt = nil
	st.DrainStartedAt = nil
	return nil
}

func (r *NodeRemediationReconciler) record(rem *v1alpha1.NodeRemediation, result, message string, now time.Time) {
	if result == "" {
		return
	}
	started := metav1.Time{Time: now}
	if rem.Status.ActionStartedAt != nil {
		started = *rem.Status.ActionStartedAt
	}
	action := rem.CurrentAction()
	rem.Status.History = append(rem.Status.History, v1alpha1.ActionRecord{
		Action: action, StartedAt: started, FinishedAt: metav1.Time{Time: now}, Result: result, Message: message,
	})
	actionsTotal.WithLabelValues(string(action), result).Inc()
}

// finish moves the remediation to a final phase. Lifting taints from a
// recovered node is the node reconciler's job.
func (r *NodeRemediationReconciler) finish(rem *v1alpha1.NodeRemediation, node *corev1.Node,
	phase v1alpha1.RemediationPhase, result, message string, now time.Time) {
	r.record(rem, result, message, now)
	st := &rem.Status
	st.Phase = phase
	st.ActionState = ""
	st.Message = message
	st.CompletionTime = &metav1.Time{Time: now}
	remediationsTotal.WithLabelValues(rem.Spec.PolicyName, string(phase)).Inc()
	if st.StartTime != nil {
		remediationSeconds.WithLabelValues(string(phase)).Observe(now.Sub(st.StartTime.Time).Seconds())
	}
	if node == nil {
		return
	}
	eventType := corev1.EventTypeNormal
	if phase == v1alpha1.PhaseFailed || phase == v1alpha1.PhaseIsolated {
		eventType = corev1.EventTypeWarning
	}
	r.Recorder.Eventf(node, rem, eventType, "Remediation"+string(phase), "Remediate", "%s", message)
}

var invalidNameChars = regexp.MustCompile(`[^a-z0-9.-]+`)

// deviceName turns a device UUID into a valid object name.
func deviceName(uuid string) string {
	name := strings.Trim(invalidNameChars.ReplaceAllString(strings.ToLower(uuid), "-"), "-.")
	if name == "" || len(name) > 200 {
		sum := sha256.Sum256([]byte(uuid))
		return "device-" + hex.EncodeToString(sum[:8])
	}
	return name
}

func atLeast(d time.Duration) time.Duration {
	if d < time.Second {
		return time.Second
	}
	return d
}

// SetupWithManager sets up the controller with the Manager.
func (r *NodeRemediationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.NodeRemediation{}).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(
			func(ctx context.Context, obj client.Object) []reconcile.Request {
				rem, err := activeRemediation(ctx, r.Client, obj.GetName())
				if err != nil || rem == nil {
					return nil
				}
				return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: rem.Name}}}
			})).
		Named("noderemediation").
		Complete(r)
}
