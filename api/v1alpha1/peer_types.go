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

// Peer conditions and reasons, in each status.parents entry.
const (
	// PeerAccepted is True when the parent renders the Peer's sources into its permissions table.
	PeerAccepted = "Accepted"
	// PeerReasonAccepted: the Peer's sources are the parent's.
	PeerReasonAccepted = "Accepted"
	// PeerReasonConflicted: another Peer, or a spec.trustedPeers entry, claimed an overlapping source first.
	PeerReasonConflicted = "Conflicted"
)

// PeerParentRef names a KamailioCluster in the Peer's namespace.
type PeerParentRef struct {
	// name of the KamailioCluster.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// PeerSpec defines the desired state of Peer.
type PeerSpec struct {
	// parentRefs are the KamailioClusters that take calls from this peer, in its namespace.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=name
	ParentRefs []PeerParentRef `json:"parentRefs"`

	// sources the peer's signaling comes from, as CIDRs (IPv4 or IPv6; a single address is a /32 or /128). A request
	// from one of them is the peer's: Kamailio takes it, removes any X-Edge-* header it carries, and adds
	// X-Edge-Peer with the Peer's name. Sources no Peer (or spec.trustedPeers entry) claims are dropped unanswered,
	// once a parent has any.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:Format=cidr
	// +listType=set
	Sources []string `json:"sources"`
}

// PeerParentStatus is how one KamailioCluster sees the Peer.
type PeerParentStatus struct {
	// parentRef is the KamailioCluster.
	ParentRef PeerParentRef `json:"parentRef"`

	// conditions: Accepted (False with reason Conflicted when an older Peer, or a spec.trustedPeers entry, claims an
	// overlapping source: this one is left out and the older keeps working).
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// PeerStatus defines the observed state of Peer.
type PeerStatus struct {
	// parents, one entry per KamailioCluster in spec.parentRefs that exists, written by that cluster's controller.
	// +listType=atomic
	// +optional
	Parents []PeerParentStatus `json:"parents,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Sources",type=string,JSONPath=`.spec.sources`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// Peer is who the edge talks to: a carrier, a voice AI provider, a customer PBX. Its name is its tag: the X-Edge-Peer
// header FreeSWITCH sees on its calls, and the permissions table's tag.
type Peer struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of Peer
	// +required
	Spec PeerSpec `json:"spec"`

	// status defines the observed state of Peer
	// +optional
	Status PeerStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// PeerList contains a list of Peer
type PeerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []Peer `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &Peer{}, &PeerList{})
		return nil
	})
}
