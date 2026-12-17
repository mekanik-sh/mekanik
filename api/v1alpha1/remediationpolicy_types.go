/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package v1alpha1

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// ActionType is one rung of the remediation ladder.
// +kubebuilder:validation:Enum=KillPods;ResetGPU;Reboot;Replace
type ActionType string

const (
	// ActionKillPods deletes the pods on the node that hold accelerator resources.
	ActionKillPods ActionType = "KillPods"
	// ActionResetGPU asks the node agent to reset the GPUs.
	ActionResetGPU ActionType = "ResetGPU"
	// ActionReboot drains the node and asks the node agent to reboot it.
	ActionReboot ActionType = "Reboot"
	// ActionReplace drains the node and hands it to the replace strategy.
	ActionReplace ActionType = "Replace"
)

// ReplaceStrategy selects how a failed node is taken out of the cluster.
// +kubebuilder:validation:Enum=None;DeleteNode;Karpenter;ClusterAPI
type ReplaceStrategy string

const (
	// ReplaceNone leaves the node drained, cordoned and tainted for manual repair.
	ReplaceNone ReplaceStrategy = "None"
	// ReplaceDeleteNode deletes the Node object.
	ReplaceDeleteNode ReplaceStrategy = "DeleteNode"
	// ReplaceKarpenter deletes the Karpenter NodeClaim backing the node.
	ReplaceKarpenter ReplaceStrategy = "Karpenter"
	// ReplaceClusterAPI deletes the Cluster API Machine backing the node.
	ReplaceClusterAPI ReplaceStrategy = "ClusterAPI"
)

// ConditionRule maps one node condition to how long it is tolerated and what is done about it.
type ConditionRule struct {
	// type is the node condition type, for example GPUXidError. The condition
	// signals a problem when its status is True or Unknown.
	// +kubebuilder:validation:MinLength=1
	Type string `json:"type"`

	// tolerationDuration is how long the condition may stay bad before
	// remediation starts. New pods are kept off the node for that whole time.
	// +kubebuilder:default="5m"
	// +optional
	TolerationDuration *metav1.Duration `json:"tolerationDuration,omitempty"`

	// actions is the ordered ladder tried once the toleration expires. Each
	// action is given actionTimeout to clear the condition before the next runs.
	// +kubebuilder:default={Replace}
	// +kubebuilder:validation:MinItems=1
	// +optional
	Actions []ActionType `json:"actions,omitempty"`

	// flapThreshold makes a condition that keeps turning bad count as a
	// problem even while it reads healthy: once it has turned bad this many
	// times within flapWindow, it is treated as bad since the first of those
	// times, so short episodes no longer reset the toleration. 0 disables it.
	// It needs the Mekanik agent, which records when each condition turned bad.
	// +kubebuilder:validation:Minimum=0
	// +optional
	FlapThreshold int32 `json:"flapThreshold,omitempty"`

	// flapWindow is the period flapThreshold counts over.
	// +kubebuilder:default="1h"
	// +optional
	FlapWindow *metav1.Duration `json:"flapWindow,omitempty"`
}

// DrainSpec controls how pods are moved off a node.
type DrainSpec struct {
	// timeout is how long evictions may be blocked by PodDisruptionBudgets.
	// +kubebuilder:default="2m"
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`

	// overridePDBs deletes the remaining pods directly once timeout has passed.
	// When false the drain waits for evictions for as long as it takes.
	// +kubebuilder:default=true
	// +optional
	OverridePDBs *bool `json:"overridePDBs,omitempty"`
}

// ReplaceSpec controls the Replace action.
type ReplaceSpec struct {
	// strategy selects how the node is removed after it is drained.
	// +kubebuilder:default=None
	// +optional
	Strategy ReplaceStrategy `json:"strategy,omitempty"`
}

// StartupSpec controls validation of new nodes.
type StartupSpec struct {
	// taintKey is the taint new nodes register with. It is removed once the
	// node has passed validation.
	// +kubebuilder:default="mekanik-sh.github.io/unvalidated"
	// +optional
	TaintKey string `json:"taintKey,omitempty"`

	// requiredHealthyCycles is how many consecutive all-healthy check cycles
	// the node agent must report. Set 0 when another tool writes the conditions.
	// +kubebuilder:default=2
	// +kubebuilder:validation:Minimum=0
	// +optional
	RequiredHealthyCycles *int32 `json:"requiredHealthyCycles,omitempty"`
}

// RemediationPolicySpec defines the desired state of RemediationPolicy
type RemediationPolicySpec struct {
	// nodeSelector selects the nodes this policy governs. Empty selects all nodes.
	// +optional
	NodeSelector *metav1.LabelSelector `json:"nodeSelector,omitempty"`

	// conditions lists the node conditions to act on.
	// +kubebuilder:validation:MinItems=1
	// +listType=map
	// +listMapKey=type
	Conditions []ConditionRule `json:"conditions"`

	// maxUnavailable caps how many governed nodes may be under remediation or
	// failed at once, as a count or a percentage (rounded up).
	// +kubebuilder:default=1
	// +optional
	MaxUnavailable *intstr.IntOrString `json:"maxUnavailable,omitempty"`

	// settleDuration is how long every condition must stay healthy before the
	// node is trusted again.
	// +kubebuilder:default="1m"
	// +optional
	SettleDuration *metav1.Duration `json:"settleDuration,omitempty"`

	// actionTimeout is how long one action is given to clear the condition.
	// +kubebuilder:default="10m"
	// +optional
	ActionTimeout *metav1.Duration `json:"actionTimeout,omitempty"`

	// heartbeatTimeout treats a condition whose heartbeat is older than this as
	// a problem, so a dead check cannot hide a bad node. Unset disables it.
	// +optional
	HeartbeatTimeout *metav1.Duration `json:"heartbeatTimeout,omitempty"`

	// missingConditionGrace is how long a node may go without reporting a
	// condition this policy lists before that counts as a problem, so a node
	// whose agent never started is not taken for healthy. It runs from the
	// creation of the node or of the policy, whichever is later. "0s" disables it.
	// +kubebuilder:default="5m"
	// +optional
	MissingConditionGrace *metav1.Duration `json:"missingConditionGrace,omitempty"`

	// quarantineAfterFailures is how many remediations must have ended in
	// Replace because of a device before that device is quarantined, that is,
	// before a node presenting it is refused at startup validation. Every such
	// remediation is recorded on the QuarantinedDevice either way. Use 2 or
	// more when a first failure is often not the card's fault.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +optional
	QuarantineAfterFailures *int32 `json:"quarantineAfterFailures,omitempty"`

	// historyTTL is how long finished NodeRemediations are kept.
	// +kubebuilder:default="24h"
	// +optional
	HistoryTTL *metav1.Duration `json:"historyTTL,omitempty"`

	// drain controls how pods are moved off a node.
	// +optional
	Drain DrainSpec `json:"drain,omitempty"`

	// replace controls the Replace action.
	// +optional
	Replace ReplaceSpec `json:"replace,omitempty"`

	// startup enables validation of new nodes before they take work.
	// +optional
	Startup *StartupSpec `json:"startup,omitempty"`

	// dryRun makes the operator change nothing: no taint is added or removed,
	// no pod is touched and no remediation starts or continues. What it would
	// do is reported in status.dryRunPlan and as events on the nodes.
	// +optional
	DryRun bool `json:"dryRun,omitempty"`
}

// PlannedRemediation is what the operator would do to one node, reported while
// the policy is in dry-run mode.
type PlannedRemediation struct {
	// node is the node concerned.
	Node string `json:"node"`
	// condition is the bad node condition.
	Condition string `json:"condition"`
	// reason is the condition's reason.
	// +optional
	Reason string `json:"reason,omitempty"`
	// since is when the condition turned bad. The node would be tainted from then.
	Since metav1.Time `json:"since"`
	// remediateAfter is when the toleration runs out.
	RemediateAfter metav1.Time `json:"remediateAfter"`
	// due is true once the toleration has run out: remediation would be running now.
	Due bool `json:"due"`
	// blockedByCap is true when the remediation is due but maxUnavailable would hold it back.
	// +optional
	BlockedByCap bool `json:"blockedByCap,omitempty"`
	// actions is the ladder that would be walked, in order.
	Actions []ActionType `json:"actions"`
}

// HeldNode explains why one governed node is not healthy.
type HeldNode struct {
	// node is the node concerned.
	Node string `json:"node"`
	// state is problem, remediating, failed or unvalidated.
	State string `json:"state"`
	// condition is the node condition behind it, when there is one.
	// +optional
	Condition string `json:"condition,omitempty"`
	// reason is that condition's reason.
	// +optional
	Reason string `json:"reason,omitempty"`
	// message is what the check reported.
	// +optional
	Message string `json:"message,omitempty"`
	// since is when the condition turned bad.
	// +optional
	Since *metav1.Time `json:"since,omitempty"`
	// next says what happens next and when.
	// +optional
	Next string `json:"next,omitempty"`
}

// RemediationPolicyStatus defines the observed state of RemediationPolicy.
type RemediationPolicyStatus struct {
	// nodes is the number of nodes the policy governs.
	Nodes int32 `json:"nodes"`
	// healthy is the number of governed nodes with no problem.
	Healthy int32 `json:"healthy"`
	// problem is the number of nodes tainted for a tolerated problem.
	Problem int32 `json:"problem"`
	// remediating is the number of nodes with a running NodeRemediation.
	Remediating int32 `json:"remediating"`
	// failed is the number of nodes isolated after remediation.
	Failed int32 `json:"failed"`
	// unvalidated is the number of nodes still carrying the startup taint.
	Unvalidated int32 `json:"unvalidated"`

	// heldNodes explains each governed node that is not healthy: what is
	// wrong and what happens next (at most 100 entries).
	// +listType=atomic
	// +optional
	HeldNodes []HeldNode `json:"heldNodes,omitempty"`

	// dryRunDue is how many nodes would be under remediation right now. Only set in dry-run mode.
	// +optional
	DryRunDue int32 `json:"dryRunDue,omitempty"`
	// dryRunPlan lists what would be done to each problem node, soonest first
	// (at most 100 entries). Only set in dry-run mode.
	// +listType=atomic
	// +optional
	DryRunPlan []PlannedRemediation `json:"dryRunPlan,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Nodes",type=integer,JSONPath=".status.nodes"
// +kubebuilder:printcolumn:name="Healthy",type=integer,JSONPath=".status.healthy"
// +kubebuilder:printcolumn:name="Problem",type=integer,JSONPath=".status.problem"
// +kubebuilder:printcolumn:name="Remediating",type=integer,JSONPath=".status.remediating"
// +kubebuilder:printcolumn:name="Failed",type=integer,JSONPath=".status.failed"
// +kubebuilder:printcolumn:name="DryRun",type=boolean,JSONPath=".spec.dryRun"
// +kubebuilder:printcolumn:name="WouldRemediate",type=integer,JSONPath=".status.dryRunDue"

// RemediationPolicy is the Schema for the remediationpolicies API
type RemediationPolicy struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of RemediationPolicy
	// +required
	Spec RemediationPolicySpec `json:"spec"`

	// status defines the observed state of RemediationPolicy
	// +optional
	Status RemediationPolicyStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// RemediationPolicyList contains a list of RemediationPolicy
type RemediationPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []RemediationPolicy `json:"items"`
}

func durationOr(d *metav1.Duration, def time.Duration) time.Duration {
	if d == nil {
		return def
	}
	return d.Duration
}

// Toleration returns the rule's toleration duration with the default applied.
func (r *ConditionRule) Toleration() time.Duration {
	return durationOr(r.TolerationDuration, 5*time.Minute)
}

// Ladder returns the rule's actions with the default applied.
// Flapping returns the threshold and window of flap detection; threshold 0 means off.
func (r *ConditionRule) Flapping() (int, time.Duration) {
	window := time.Hour
	if r.FlapWindow != nil && r.FlapWindow.Duration > 0 {
		window = r.FlapWindow.Duration
	}
	return int(r.FlapThreshold), window
}

func (r *ConditionRule) Ladder() []ActionType {
	if len(r.Actions) == 0 {
		return []ActionType{ActionReplace}
	}
	return r.Actions
}

// Settle returns the settle duration with the default applied.
func (s *RemediationPolicySpec) Settle() time.Duration {
	return durationOr(s.SettleDuration, time.Minute)
}

// ActionWait returns the action timeout with the default applied.
func (s *RemediationPolicySpec) ActionWait() time.Duration {
	return durationOr(s.ActionTimeout, 10*time.Minute)
}

// MissingGrace returns the missing-condition grace with the default applied; zero means disabled.
// QuarantineThreshold is how many failures quarantine a device.
func (s *RemediationPolicySpec) QuarantineThreshold() int32 {
	if s.QuarantineAfterFailures != nil && *s.QuarantineAfterFailures > 0 {
		return *s.QuarantineAfterFailures
	}
	return 1
}

func (s *RemediationPolicySpec) MissingGrace() time.Duration {
	return durationOr(s.MissingConditionGrace, 5*time.Minute)
}

// Heartbeat returns the heartbeat timeout; zero means disabled.
func (s *RemediationPolicySpec) Heartbeat() time.Duration {
	return durationOr(s.HeartbeatTimeout, 0)
}

// TTL returns how long finished NodeRemediations are kept.
func (s *RemediationPolicySpec) TTL() time.Duration {
	return durationOr(s.HistoryTTL, 24*time.Hour)
}

// DrainTimeout returns the drain timeout with the default applied.
func (s *RemediationPolicySpec) DrainTimeout() time.Duration {
	return durationOr(s.Drain.Timeout, 2*time.Minute)
}

// OverridePDBs reports whether pods are deleted directly after the drain timeout.
func (s *RemediationPolicySpec) OverridePDBs() bool {
	return s.Drain.OverridePDBs == nil || *s.Drain.OverridePDBs
}

// Strategy returns the replace strategy with the default applied.
func (s *RemediationPolicySpec) Strategy() ReplaceStrategy {
	if s.Replace.Strategy == "" {
		return ReplaceNone
	}
	return s.Replace.Strategy
}

// Rule returns the rule for a condition type, or nil.
func (s *RemediationPolicySpec) Rule(conditionType string) *ConditionRule {
	for i := range s.Conditions {
		if s.Conditions[i].Type == conditionType {
			return &s.Conditions[i]
		}
	}
	return nil
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &RemediationPolicy{}, &RemediationPolicyList{})
		return nil
	})
}
