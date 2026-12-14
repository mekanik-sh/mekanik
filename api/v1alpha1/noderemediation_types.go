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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// RemediationPhase is the overall state of a NodeRemediation.
type RemediationPhase string

const (
	// PhaseRunning means the action ladder is in progress.
	PhaseRunning RemediationPhase = "Running"
	// PhaseRecovered means an in-place action cleared the condition.
	PhaseRecovered RemediationPhase = "Recovered"
	// PhaseReplaced means the node was handed to the replace strategy, or disappeared.
	PhaseReplaced RemediationPhase = "Replaced"
	// PhaseIsolated means the node was drained and left tainted for manual repair.
	PhaseIsolated RemediationPhase = "Isolated"
	// PhaseFailed means the ladder ran out without clearing the condition.
	PhaseFailed RemediationPhase = "Failed"
)

// Terminal reports whether the phase is final.
func (p RemediationPhase) Terminal() bool {
	return p == PhaseRecovered || p == PhaseReplaced || p == PhaseIsolated || p == PhaseFailed
}

// ActionState is where the current action stands.
type ActionState string

const (
	// ActionPending means the action has not been started.
	ActionPending ActionState = "Pending"
	// ActionDraining means the node is being drained ahead of the action.
	ActionDraining ActionState = "Draining"
	// ActionRequested means the node agent has been asked to run the action.
	ActionRequested ActionState = "Requested"
	// ActionWaiting means the action ran and the condition is being watched.
	ActionWaiting ActionState = "Waiting"
)

// NodeRemediationSpec defines the desired state of NodeRemediation
type NodeRemediationSpec struct {
	// nodeName is the node being remediated.
	// +kubebuilder:validation:MinLength=1
	NodeName string `json:"nodeName"`

	// policyName is the RemediationPolicy that started this remediation.
	// +kubebuilder:validation:MinLength=1
	PolicyName string `json:"policyName"`

	// conditionType is the node condition that triggered it.
	// +kubebuilder:validation:MinLength=1
	ConditionType string `json:"conditionType"`

	// actions is the ladder to walk, copied from the policy when it started.
	// +kubebuilder:validation:MinItems=1
	Actions []ActionType `json:"actions"`
}

// AgentActionResult is written by the node agent after it ran an action.
type AgentActionResult struct {
	// actionIndex is the ladder position the result belongs to.
	ActionIndex int32 `json:"actionIndex"`
	// action is the action that ran.
	Action ActionType `json:"action"`
	// succeeded reports whether the action's command succeeded.
	Succeeded bool `json:"succeeded"`
	// message carries command output or the error.
	// +optional
	Message string `json:"message,omitempty"`
	// completedAt is when the agent finished, or for Reboot when it was triggered.
	CompletedAt metav1.Time `json:"completedAt"`
}

// ActionRecord is one finished rung of the ladder.
type ActionRecord struct {
	// action is the action that ran.
	Action ActionType `json:"action"`
	// startedAt is when it started.
	StartedAt metav1.Time `json:"startedAt"`
	// finishedAt is when it was judged.
	FinishedAt metav1.Time `json:"finishedAt"`
	// result is a short machine-readable outcome.
	Result string `json:"result"`
	// message gives detail.
	// +optional
	Message string `json:"message,omitempty"`
}

// NodeRemediationStatus defines the observed state of NodeRemediation.
type NodeRemediationStatus struct {
	// phase is the overall state.
	// +optional
	Phase RemediationPhase `json:"phase,omitempty"`

	// actionIndex is the position in spec.actions being worked on.
	// +optional
	ActionIndex int32 `json:"actionIndex,omitempty"`

	// actionState is where the current action stands.
	// +optional
	ActionState ActionState `json:"actionState,omitempty"`

	// actionStartedAt is when the current action started.
	// +optional
	ActionStartedAt *metav1.Time `json:"actionStartedAt,omitempty"`

	// drainStartedAt is when the current drain started.
	// +optional
	DrainStartedAt *metav1.Time `json:"drainStartedAt,omitempty"`

	// agentResult is the node agent's report for an agent-run action.
	// +optional
	AgentResult *AgentActionResult `json:"agentResult,omitempty"`

	// history lists finished actions in order.
	// +listType=atomic
	// +optional
	History []ActionRecord `json:"history,omitempty"`

	// quarantinedDevices lists device UUIDs quarantined by this remediation.
	// +listType=atomic
	// +optional
	QuarantinedDevices []string `json:"quarantinedDevices,omitempty"`

	// startTime is when the remediation started.
	// +optional
	StartTime *metav1.Time `json:"startTime,omitempty"`

	// completionTime is when it reached a final phase.
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`

	// message explains the current phase.
	// +optional
	Message string `json:"message,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=".spec.nodeName"
// +kubebuilder:printcolumn:name="Condition",type=string,JSONPath=".spec.conditionType"
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Step",type=integer,JSONPath=".status.actionIndex"
// +kubebuilder:printcolumn:name="State",type=string,JSONPath=".status.actionState"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// NodeRemediation is the Schema for the noderemediations API
type NodeRemediation struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of NodeRemediation
	// +required
	Spec NodeRemediationSpec `json:"spec"`

	// status defines the observed state of NodeRemediation
	// +optional
	Status NodeRemediationStatus `json:"status,omitzero"`
}

// CurrentAction returns the action at status.actionIndex, or "" past the end.
func (n *NodeRemediation) CurrentAction() ActionType {
	if int(n.Status.ActionIndex) >= len(n.Spec.Actions) {
		return ""
	}
	return n.Spec.Actions[n.Status.ActionIndex]
}

// +kubebuilder:object:root=true

// NodeRemediationList contains a list of NodeRemediation
type NodeRemediationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []NodeRemediation `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &NodeRemediation{}, &NodeRemediationList{})
		return nil
	})
}
