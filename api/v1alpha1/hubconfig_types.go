/*
Copyright 2026 Red Hat, Inc..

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
	"k8s.io/apimachinery/pkg/types"
)

type ClusterRegistryMode string

const (
	ClusterRegistryModeSecret ClusterRegistryMode = "secret"
	ClusterRegistryModeMCE    ClusterRegistryMode = "mce"
)

// ClusterRoleName references an existing ClusterRole on a spoke.
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:Pattern=`^[^/%]+$`
// +kubebuilder:validation:XValidation:rule="self != '.' && self != '..'",message="must be a valid ClusterRole name"
type ClusterRoleName string

type FleetAgentRBAC struct {
	// DefaultClusterRoles replaces the built-in reader roles when specified.
	// An explicit empty list disables fleet defaults.
	// +optional
	DefaultClusterRoles *[]ClusterRoleName `json:"defaultClusterRoles,omitempty"`
}

type HubConfigSpec struct {
	// +optional
	AgentRBAC *FleetAgentRBAC `json:"agentRBAC,omitempty"`

	// +kubebuilder:validation:Enum=secret;mce
	ClusterRegistryMode ClusterRegistryMode `json:"clusterRegistryMode"`

	// +optional
	MCE *MCEConfig `json:"mce,omitempty"`
}

type MCEConfig struct {
	// +optional
	Selector *MCESelector `json:"selector,omitempty"`
}

type MCESelector struct {
	// +optional
	MatchLabels map[string]string `json:"matchLabels,omitempty"`
}

const (
	ConditionControllerAvailable     = "ControllerAvailable"
	ConditionDiscoveryReady          = "DiscoveryReady"
	ConditionFleetShutdown           = "FleetShutdown"
	ConditionRemoteCleanupIncomplete = "RemoteCleanupIncomplete"
)

// ShutdownCompletion identifies the fleet shutdown completed by the hub.
// It does not indicate that operator-owned runtime has been removed.
type ShutdownCompletion struct {
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MinLength=1
	UID               types.UID   `json:"uid"`
	DeletionTimestamp metav1.Time `json:"deletionTimestamp"`
}

type HubConfigStatus struct {
	// ControllerAvailable belongs to OLS; discovery and fleet conditions belong to the hub.
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// ShutdownCompletion is written only by the hub after protected shutdown.
	ShutdownCompletion *ShutdownCompletion `json:"shutdownCompletion,omitempty"`
}

// HasCurrentShutdownCompletion rejects evidence from another object or deletion.
func (hc *HubConfig) HasCurrentShutdownCompletion() bool {
	ack := hc.Status.ShutdownCompletion
	return ack != nil && hc.UID != "" && ack.UID == hc.UID && !hc.DeletionTimestamp.IsZero() && hc.DeletionTimestamp.Equal(&ack.DeletionTimestamp)
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:validation:XValidation:rule="self.metadata.name == 'cluster'",message="HubConfig name must be 'cluster'"
type HubConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   HubConfigSpec   `json:"spec,omitempty"`
	Status HubConfigStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type HubConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []HubConfig `json:"items"`
}

func init() {
	SchemeBuilder.Register(&HubConfig{}, &HubConfigList{})
}
