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

// QuarantinedDeviceSpec defines the desired state of QuarantinedDevice
type QuarantinedDeviceSpec struct {
	// uuid is the device's immutable hardware identifier, for example an
	// NVIDIA GPU UUID. It stays with the device across reboots and relaunches.
	// +kubebuilder:validation:MinLength=1
	UUID string `json:"uuid"`

	// reason says why the device is quarantined.
	// +optional
	Reason string `json:"reason,omitempty"`
}

// QuarantinedDeviceStatus defines the observed state of QuarantinedDevice.
type QuarantinedDeviceStatus struct {
	// failures counts the remediations that named this device.
	// +optional
	Failures int32 `json:"failures,omitempty"`
	// lastNode is the node the device was last seen failing on.
	// +optional
	LastNode string `json:"lastNode,omitempty"`
	// lastCondition is the condition type of the last failure.
	// +optional
	LastCondition string `json:"lastCondition,omitempty"`
	// lastSeen is when the device last failed.
	// +optional
	LastSeen *metav1.Time `json:"lastSeen,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="UUID",type=string,JSONPath=".spec.uuid"
// +kubebuilder:printcolumn:name="Failures",type=integer,JSONPath=".status.failures"
// +kubebuilder:printcolumn:name="Last node",type=string,JSONPath=".status.lastNode"
// +kubebuilder:printcolumn:name="Last seen",type=date,JSONPath=".status.lastSeen"

// QuarantinedDevice is the Schema for the quarantineddevices API
type QuarantinedDevice struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of QuarantinedDevice
	// +required
	Spec QuarantinedDeviceSpec `json:"spec"`

	// status defines the observed state of QuarantinedDevice
	// +optional
	Status QuarantinedDeviceStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// QuarantinedDeviceList contains a list of QuarantinedDevice
type QuarantinedDeviceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []QuarantinedDevice `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &QuarantinedDevice{}, &QuarantinedDeviceList{})
		return nil
	})
}
