// Package health holds the names and the pure evaluation logic shared by the
// controllers and the node agent.
package health

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	v1alpha1 "github.com/mekanik-sh/mekanik/api/v1alpha1"
)

const (
	// TaintProblem keeps new pods off a node with a bad condition. Its value is the condition type.
	TaintProblem = "mekanik-sh.github.io/problem"
	// TaintFailed marks a node that remediation could not fix in place.
	TaintFailed = "mekanik-sh.github.io/failed"
	// DefaultStartupTaint is the taint new nodes register with.
	DefaultStartupTaint = "mekanik-sh.github.io/unvalidated"

	// AnnHealthyCycles is the agent's count of consecutive all-healthy check cycles (capped).
	AnnHealthyCycles = "mekanik-sh.github.io/healthy-cycles"
	// AnnDeviceUUIDs is the comma-separated list of device UUIDs present on the node.
	AnnDeviceUUIDs = "mekanik-sh.github.io/device-uuids"
	// AnnFaultyUUIDs is the comma-separated list of device UUIDs the checks blame.
	AnnFaultyUUIDs = "mekanik-sh.github.io/faulty-device-uuids"
	// AnnFaultyPods is a JSON list of the pods ("namespace/name") that hold a
	// faulty device. The agent writes it only while a device is blamed and the
	// kubelet could say who holds what; absent means the pods are not known.
	AnnFaultyPods = "mekanik-sh.github.io/faulty-device-pods"
	// AnnTurnedBad is a JSON object the agent keeps: condition type to the
	// recent times (RFC 3339) that condition turned bad. It lets the controller
	// see a condition that keeps flapping.
	AnnTurnedBad = "mekanik-sh.github.io/turned-bad"
	// AnnCordonedBy marks a node this operator cordoned, so it only uncordons its own.
	AnnCordonedBy = "mekanik-sh.github.io/cordoned-by"
	// CordonedByValue is the value written to AnnCordonedBy.
	CordonedByValue = "mekanik"

	// TurnedBadKept and TurnedBadFor bound what AnnTurnedBad remembers per condition.
	TurnedBadKept = 20
	TurnedBadFor  = 24 * time.Hour

	// MaxHealthyCycles caps AnnHealthyCycles so a healthy node stops being rewritten.
	MaxHealthyCycles = 10
)

// Node states reported in policy status and metrics.
const (
	StateHealthy     = "healthy"
	StateProblem     = "problem"
	StateRemediating = "remediating"
	StateFailed      = "failed"
	StateUnvalidated = "unvalidated"
)

// Problem is one policy rule whose condition is currently bad on a node.
type Problem struct {
	Rule     *v1alpha1.ConditionRule
	Reason   string
	Since    time.Time
	Deadline time.Time
}

// Evaluation is the result of checking a node against a policy.
type Evaluation struct {
	// Problems is sorted by deadline, earliest first.
	Problems []Problem
	// AllPresent is true when every rule's condition exists on the node.
	AllPresent bool
	// HealthySince is the latest time any rule's condition turned healthy.
	HealthySince time.Time
}

// Settled reports whether the node has no problem and has been healthy for the settle duration.
func (e Evaluation) Settled(now time.Time, settle time.Duration) bool {
	return len(e.Problems) == 0 && !now.Before(e.HealthySince.Add(settle))
}

// SettleAt is when a problem-free node will count as settled.
func (e Evaluation) SettleAt(settle time.Duration) time.Time {
	return e.HealthySince.Add(settle)
}

// Evaluate checks the node's conditions against the policy's rules. A
// condition is a problem when its status is anything but False, or when its
// heartbeat is older than the policy's heartbeat timeout. A condition that is
// absent makes AllPresent false, and becomes a problem itself once the
// policy's missing-condition grace has passed: nothing is checking the node.
func Evaluate(node *corev1.Node, policy *v1alpha1.RemediationPolicy, now time.Time) Evaluation {
	eval := Evaluation{AllPresent: true}
	hb := policy.Spec.Heartbeat()
	for i := range policy.Spec.Conditions {
		rule := &policy.Spec.Conditions[i]
		cond := FindCondition(node, rule.Type)
		if cond == nil {
			eval.AllPresent = false
			if grace := policy.Spec.MissingGrace(); grace > 0 {
				from := node.CreationTimestamp.Time
				if policy.CreationTimestamp.After(from) {
					from = policy.CreationTimestamp.Time
				}
				if missing := from.Add(grace); !now.Before(missing) {
					eval.Problems = append(eval.Problems, Problem{
						Rule: rule, Reason: "ConditionMissing", Since: missing, Deadline: missing.Add(rule.Toleration()),
					})
				}
			}
			continue
		}
		since := cond.LastTransitionTime.Time
		if since.IsZero() {
			since = node.CreationTimestamp.Time
		}
		// A condition that keeps turning bad is bad since the first time in
		// the window, whatever it reads right now: otherwise each short
		// episode restarts the toleration and the node is never dealt with.
		flappingSince, flapping := flappingSince(node, rule, now)
		switch {
		case cond.Status != corev1.ConditionFalse:
			reason := cond.Reason
			if reason == "" {
				reason = "Condition" + string(cond.Status)
			}
			if flapping && flappingSince.Before(since) {
				since = flappingSince
			}
			eval.Problems = append(eval.Problems, Problem{
				Rule: rule, Reason: reason, Since: since, Deadline: since.Add(rule.Toleration()),
			})
		case hb > 0 && !cond.LastHeartbeatTime.IsZero() && now.Sub(cond.LastHeartbeatTime.Time) > hb:
			stale := cond.LastHeartbeatTime.Add(hb)
			eval.Problems = append(eval.Problems, Problem{
				Rule: rule, Reason: "HeartbeatStale", Since: stale, Deadline: stale.Add(rule.Toleration()),
			})
		case flapping:
			eval.Problems = append(eval.Problems, Problem{
				Rule: rule, Reason: "Flapping", Since: flappingSince, Deadline: flappingSince.Add(rule.Toleration()),
			})
		default:
			if since.After(eval.HealthySince) {
				eval.HealthySince = since
			}
		}
	}
	slices.SortStableFunc(eval.Problems, func(a, b Problem) int { return a.Deadline.Compare(b.Deadline) })
	return eval
}

// FindCondition returns the node condition of the given type, or nil.
func FindCondition(node *corev1.Node, conditionType string) *corev1.NodeCondition {
	for i := range node.Status.Conditions {
		if string(node.Status.Conditions[i].Type) == conditionType {
			return &node.Status.Conditions[i]
		}
	}
	return nil
}

// PolicyFor returns the policy governing the node: the first by name whose
// selector matches. A nil or empty selector matches every node.
func PolicyFor(policies []v1alpha1.RemediationPolicy, node *corev1.Node) *v1alpha1.RemediationPolicy {
	sorted := make([]*v1alpha1.RemediationPolicy, 0, len(policies))
	for i := range policies {
		sorted = append(sorted, &policies[i])
	}
	slices.SortFunc(sorted, func(a, b *v1alpha1.RemediationPolicy) int { return strings.Compare(a.Name, b.Name) })
	for _, p := range sorted {
		if Matches(p, node) {
			return p
		}
	}
	return nil
}

// Matches reports whether the policy's selector selects the node.
func Matches(policy *v1alpha1.RemediationPolicy, node *corev1.Node) bool {
	sel, err := metav1.LabelSelectorAsSelector(policy.Spec.NodeSelector)
	if err != nil {
		return false
	}
	if policy.Spec.NodeSelector == nil {
		sel = labels.Everything()
	}
	return sel.Matches(labels.Set(node.Labels))
}

// StartupTaintKey returns the policy's startup taint key, or "" when startup validation is off.
func StartupTaintKey(policy *v1alpha1.RemediationPolicy) string {
	if policy.Spec.Startup == nil {
		return ""
	}
	if policy.Spec.Startup.TaintKey == "" {
		return DefaultStartupTaint
	}
	return policy.Spec.Startup.TaintKey
}

// Classify puts a governed node into one of the reported states.
func Classify(node *corev1.Node, policy *v1alpha1.RemediationPolicy, remediating bool, now time.Time) string {
	switch {
	case remediating:
		return StateRemediating
	case HasTaint(node, TaintFailed):
		return StateFailed
	case StartupTaintKey(policy) != "" && HasTaint(node, StartupTaintKey(policy)):
		return StateUnvalidated
	case HasTaint(node, TaintProblem) || len(Evaluate(node, policy, now).Problems) > 0:
		return StateProblem
	}
	return StateHealthy
}

// HasTaint reports whether the node carries a taint with the key.
func HasTaint(node *corev1.Node, key string) bool {
	for _, t := range node.Spec.Taints {
		if t.Key == key {
			return true
		}
	}
	return false
}

// SetTaint adds or updates a taint and reports whether the node changed.
func SetTaint(node *corev1.Node, key, value string, effect corev1.TaintEffect) bool {
	for i, t := range node.Spec.Taints {
		if t.Key == key {
			if t.Value == value && t.Effect == effect {
				return false
			}
			node.Spec.Taints[i].Value = value
			node.Spec.Taints[i].Effect = effect
			return true
		}
	}
	node.Spec.Taints = append(node.Spec.Taints, corev1.Taint{Key: key, Value: value, Effect: effect})
	return true
}

// RemoveTaint drops every taint with the key and reports whether the node changed.
func RemoveTaint(node *corev1.Node, key string) bool {
	kept := node.Spec.Taints[:0:0]
	for _, t := range node.Spec.Taints {
		if t.Key != key {
			kept = append(kept, t)
		}
	}
	changed := len(kept) != len(node.Spec.Taints)
	node.Spec.Taints = kept
	return changed
}

// TaintValue turns a condition type into a valid taint value.
func TaintValue(conditionType string) string {
	if len(conditionType) > 63 {
		return conditionType[:63]
	}
	return conditionType
}

// HealthyCycles reads the agent's healthy-cycle count from the node.
func HealthyCycles(node *corev1.Node) int {
	n, err := strconv.Atoi(node.Annotations[AnnHealthyCycles])
	if err != nil {
		return 0
	}
	return n
}

// SplitList parses a comma-separated annotation value.
func SplitList(s string) []string {
	var out []string
	for part := range strings.SplitSeq(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// JoinList renders a sorted, de-duplicated comma-separated annotation value.
func JoinList(items []string) string {
	seen := map[string]bool{}
	var out []string
	for _, it := range items {
		if it != "" && !seen[it] {
			seen[it] = true
			out = append(out, it)
		}
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}

// FaultyPods returns the pods the agent found on the node's faulty devices.
// known is false when the agent could not tell, and every pod that holds a
// device must then be assumed to be on one.
func FaultyPods(node *corev1.Node) (pods map[string]bool, known bool) {
	raw, ok := node.Annotations[AnnFaultyPods]
	if !ok {
		return nil, false
	}
	var names []string
	if err := json.Unmarshal([]byte(raw), &names); err != nil {
		return nil, false
	}
	pods = map[string]bool{}
	for _, name := range names {
		pods[name] = true
	}
	return pods, true
}

// TurnedBad reads AnnTurnedBad: when each condition recently turned bad.
func TurnedBad(node *corev1.Node) map[string][]time.Time {
	out := map[string][]time.Time{}
	raw := node.Annotations[AnnTurnedBad]
	if raw == "" {
		return out
	}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

// flappingSince reports whether the rule's condition turned bad at least
// flapThreshold times within flapWindow, and when the first of those was.
func flappingSince(node *corev1.Node, rule *v1alpha1.ConditionRule, now time.Time) (time.Time, bool) {
	threshold, window := rule.Flapping()
	if threshold <= 0 {
		return time.Time{}, false
	}
	var first time.Time
	count := 0
	for _, at := range TurnedBad(node)[rule.Type] {
		if at.After(now) || now.Sub(at) > window {
			continue
		}
		count++
		if first.IsZero() || at.Before(first) {
			first = at
		}
	}
	return first, count >= threshold
}
