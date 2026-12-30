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

// SIPRoute conditions and reasons, in each status.parents entry.
const (
	// SIPRouteAccepted is True while at least one of the route's matches is in the parent's tables.
	SIPRouteAccepted = "Accepted"
	// SIPRouteReasonAccepted: some or all of the route's matches route calls.
	SIPRouteReasonAccepted = "Accepted"
	// SIPRouteReasonNothingRouted: none does; the message says why (conflicts, an invalid rule, refs that don't
	// resolve).
	SIPRouteReasonNothingRouted = "NothingRouted"

	// SIPRouteResolvedRefs is True when every backendRef, fromPeer, fromBackend and authSecretRef resolves.
	SIPRouteResolvedRefs = "ResolvedRefs"
	// SIPRouteReasonResolvedRefs: every ref resolves.
	SIPRouteReasonResolvedRefs = "ResolvedRefs"
	// SIPRouteReasonRefNotResolved: one or more doesn't; the message names each.
	SIPRouteReasonRefNotResolved = "RefNotResolved"

	// SIPRouteConflicted is True when one or more of the route's matches lost to an identical match of an older route,
	// or of an earlier rule of its own.
	SIPRouteConflicted = "Conflicted"
	// SIPRouteReasonConflicted: a match lost; the message names it and the route that holds it.
	SIPRouteReasonConflicted = "Conflicted"
	// SIPRouteReasonNoConflicts: none did.
	SIPRouteReasonNoConflicts = "NoConflicts"
)

// SIPRoute filter types.
const (
	SIPRouteFilterRewriteNumber = "RewriteNumber"
	SIPRouteFilterSetHeader     = "SetHeader"
	SIPRouteFilterReject        = "Reject"
	SIPRouteFilterSetCallerID   = "SetCallerID"
)

// SIPRoute backendRef kinds.
const (
	SIPRouteBackendFleet = "FreeswitchCluster"
	SIPRouteBackendPeer  = "Peer"
)

// SIPRouteSpec defines the desired state of SIPRoute.
type SIPRouteSpec struct {
	// parentRefs are the KamailioClusters whose calls the route picks paths for, in its namespace.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=name
	ParentRefs []PeerParentRef `json:"parentRefs"`

	// rules, each a set of matches and what a matching call gets. Among all the parent's routes, an exact user beats
	// any prefix, then the longer prefix wins, then a match with fromPeer (or fromBackend's fleet) beats one without,
	// then the older route (and, within a route, the earlier rule). Identical matches conflict: the loser is left out
	// and its route says so (Conflicted). A call from a peer that matches no route goes to the parent's
	// spec.dispatch, as before routes existed; a call a backend places that matches no outbound rule is refused (403).
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:XValidation:rule="self.all(r, !has(r.name) || self.exists_one(o, has(o.name) && o.name == r.name))",message="rule names are unique"
	// +listType=atomic
	Rules []SIPRouteRule `json:"rules"`
}

// SIPRouteRule is a set of matches, the filters a matching call goes through and the backends it goes to.
// +kubebuilder:validation:XValidation:rule="(has(self.filters) && self.filters.exists(f, f.type == 'Reject')) != (has(self.backendRefs) && size(self.backendRefs) > 0)",message="a rule has backendRefs or a Reject filter, not both"
// +kubebuilder:validation:XValidation:rule="!has(self.filters) || !self.filters.exists(f, f.type == 'Reject') || size(self.filters) == 1",message="a Reject filter is a rule's only filter"
// +kubebuilder:validation:XValidation:rule="!has(self.filters) || self.filters.filter(f, f.type == 'RewriteNumber').size() <= 1",message="at most one RewriteNumber filter per rule"
// +kubebuilder:validation:XValidation:rule="self.matches.all(m, has(m.fromBackend)) || self.matches.all(m, !has(m.fromBackend))",message="a rule's matches are all outbound (fromBackend) or all inbound"
// +kubebuilder:validation:XValidation:rule="!self.matches.exists(m, has(m.fromBackend)) || (has(self.filters) && self.filters.exists(f, f.type == 'SetCallerID' || f.type == 'Reject'))",message="an outbound rule has a SetCallerID filter (or a Reject)"
// +kubebuilder:validation:XValidation:rule="!has(self.filters) || !self.filters.exists(f, f.type == 'SetCallerID') || self.matches.all(m, has(m.fromBackend))",message="SetCallerID is for outbound rules (fromBackend)"
// +kubebuilder:validation:XValidation:rule="!has(self.filters) || self.filters.filter(f, f.type == 'SetCallerID').size() <= 1",message="at most one SetCallerID filter per rule"
// +kubebuilder:validation:XValidation:rule="!self.matches.exists(m, has(m.fromBackend)) || !has(self.backendRefs) || self.backendRefs.all(b, has(b.kind) && b.kind == 'Peer') || (has(self.filters) && self.filters.exists(f, has(f.setHeader) && f.setHeader.name.lowerAscii() == 'x-edge-app' && f.setHeader.value.matches('^[A-Za-z0-9_-]+$')))",message="an outbound rule's backends are Peers, or FreeswitchClusters with a SetHeader X-Edge-App naming an IVR application"
// +kubebuilder:validation:XValidation:rule="!has(self.backendRefs) || self.backendRefs.all(b, has(b.kind) && b.kind == 'Peer') || self.backendRefs.all(b, !has(b.kind) || b.kind != 'Peer')",message="a rule's backends are all Peers or all FreeswitchClusters"
type SIPRouteRule struct {
	// name of the rule, unique in the route; it defaults to the rule's index. The rule is "<route>/<name>" in the
	// X-Edge-Route header, the logs and status.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`
	// +optional
	Name string `json:"name,omitempty"`

	// matches: a call meeting any one of them takes this rule.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +listType=atomic
	Matches []SIPRouteMatch `json:"matches"`

	// filters, applied in order to a matching call: RewriteNumber, SetHeader, SetCallerID, or Reject (alone).
	// +kubebuilder:validation:MaxItems=8
	// +listType=atomic
	// +optional
	Filters []SIPRouteFilter `json:"filters,omitempty"`

	// backendRefs, in failover order: the call goes to the first with an active node (or destination), and on to the
	// next on a 503 or silence, as spec.dispatch does. A FreeswitchCluster must be in the parent's spec.dispatch. A
	// Peer must be an accepted Peer of the parent: an inbound rule's call to a Peer goes through a spec.dispatch fleet,
	// which bridges it back out to the Peer. An outbound rule's backends are Peers, or, for an IVR application the
	// fleets run, FreeswitchClusters, with a SetHeader filter X-Edge-App naming the application.
	// +kubebuilder:validation:MaxItems=8
	// +listType=map
	// +listMapKey=name
	// +optional
	BackendRefs []SIPRouteBackendRef `json:"backendRefs,omitempty"`

	// suspended is the rule's kill switch: new calls that take the rule are refused (403 Route Suspended) within a
	// second of the change, and calls in progress are left alone.
	// +optional
	Suspended bool `json:"suspended,omitempty"`
}

// SIPRouteMatch picks out calls by the called user (the Request-URI user), and optionally the Peer they came from,
// or, with fromBackend, calls a backend places through a fleet (outbound). Exactly one of number and user is set.
// +kubebuilder:validation:XValidation:rule="has(self.number) != has(self.user)",message="set exactly one of number and user"
// +kubebuilder:validation:XValidation:rule="!(has(self.fromPeer) && has(self.fromBackend))",message="set at most one of fromPeer and fromBackend"
type SIPRouteMatch struct {
	// number matches the called number by prefix.
	// +optional
	Number *SIPRouteNumberMatch `json:"number,omitempty"`

	// user matches the called user exactly: a number, a name a customer trunk dials, or a SIP user name.
	// +optional
	User *SIPRouteUserMatch `json:"user,omitempty"`

	// fromPeer narrows the match to calls from this Peer (or spec.trustedPeers entry), by name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	FromPeer string `json:"fromPeer,omitempty"`

	// fromBackend makes the match outbound: calls a backend places through a fleet's nodes, its transfers included,
	// which Kamailio sends to the rule's Peers, or to an IVR application (X-Edge-App). {} matches any fleet's calls.
	// +optional
	FromBackend *SIPRouteFromBackend `json:"fromBackend,omitempty"`
}

// SIPRouteFromBackend narrows an outbound match to one fleet's calls, and to a dial code.
type SIPRouteFromBackend struct {
	// fleet is a FreeswitchCluster in the parent's spec.dispatch, by name. Unset: any fleet.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	Fleet string `json:"fleet,omitempty"`
	// dialCode is a code the backend dials in front of the number (eONE's tenant code): the longest code the
	// fleet's rules name is taken off the front of the called number before the match, and a call that starts with
	// a code is matched only among that code's rules (403 when none matches). Unset: calls without a known code.
	// Assumed: digits only, with nothing between the code and the number (unconfirmed with eONE, docs/outbound.md).
	// +kubebuilder:validation:Pattern=`^[0-9]{1,8}$`
	// +optional
	DialCode string `json:"dialCode,omitempty"`
}

// SIPRouteNumberMatch is a prefix of the called number.
type SIPRouteNumberMatch struct {
	// prefix: digits, with an optional leading +. A full number is a prefix too.
	// +kubebuilder:validation:Pattern=`^\+?[0-9]{1,15}$`
	Prefix string `json:"prefix"`
}

// SIPRouteUserMatch is a called user, exactly.
type SIPRouteUserMatch struct {
	// exact user part of the Request-URI.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9+._-]{1,32}$`
	Exact string `json:"exact"`
}

// SIPRouteFilter is one step a matching call goes through. The field named by type is set, and only it.
// +kubebuilder:validation:XValidation:rule="(self.type == 'RewriteNumber') == has(self.rewriteNumber) && (self.type == 'SetHeader') == has(self.setHeader) && (self.type == 'Reject') == has(self.reject) && (self.type == 'SetCallerID') == has(self.setCallerID)",message="set the field type names, and only it"
type SIPRouteFilter struct {
	// type of the filter.
	// +kubebuilder:validation:Enum=RewriteNumber;SetHeader;Reject;SetCallerID
	Type string `json:"type"`

	// rewriteNumber rewrites the called number, once the rule is chosen.
	// +optional
	RewriteNumber *SIPRouteRewriteNumber `json:"rewriteNumber,omitempty"`

	// setHeader adds an X-Edge-* header to the call, for FreeSWITCH to act on.
	// +optional
	SetHeader *SIPRouteSetHeader `json:"setHeader,omitempty"`

	// reject answers the call with a final response, and sends it nowhere.
	// +optional
	Reject *SIPRouteReject `json:"reject,omitempty"`

	// setCallerID is an outbound rule's caller ID policy: the numbers a backend may call from.
	// +optional
	SetCallerID *SIPRouteSetCallerID `json:"setCallerID,omitempty"`
}

// SIPRouteSetCallerID is the caller ID an outbound call leaves with: the backend's From number, made E.164, when it
// is in numbers; otherwise default, or a refusal (403 Caller ID Not Allowed) without one. It goes out as the From
// user, with no display name; P-Asserted-Identity, P-Preferred-Identity, Remote-Party-ID, Privacy, Identity and
// Diversion from the backend are removed.
type SIPRouteSetCallerID struct {
	// numbers the backend may choose from, E.164: the deployment's own, which its carriers know as its.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=1000
	// +kubebuilder:validation:items:Pattern=`^\+[1-9][0-9]{1,14}$`
	// +listType=set
	Numbers []string `json:"numbers"`
	// default replaces any other number. Unset: a call from any other number is refused.
	// +kubebuilder:validation:Pattern=`^\+[1-9][0-9]{1,14}$`
	// +optional
	Default string `json:"default,omitempty"`
	// transfers is the caller ID of a transfer leg (a backend's REFER placed at the edge): Caller sends the original
	// caller's number with a Diversion from default (or the first of numbers); Rule checks it as the backend's own
	// call. An anonymous caller gets Rule.
	// +kubebuilder:validation:Enum=Caller;Rule
	// +kubebuilder:default=Caller
	// +optional
	Transfers SIPRouteTransferCallerID `json:"transfers,omitempty"`
}

// SIPRouteTransferCallerID is a transfer leg's caller ID policy.
type SIPRouteTransferCallerID string

const (
	SIPRouteTransferCallerIDCaller SIPRouteTransferCallerID = "Caller"
	SIPRouteTransferCallerIDRule   SIPRouteTransferCallerID = "Rule"
)

// SIPRouteRewriteNumber replaces the called number by a regular expression, as Kamailio's dialplan module does: a
// number the expression matches becomes the replacement; one it doesn't passes unchanged.
type SIPRouteRewriteNumber struct {
	// regex, matched against the whole called user (anchor it with ^ and $). Kamailio runs it as PCRE; the operator
	// checks it compiles as RE2, which accepts a subset of PCRE.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Regex string `json:"regex"`
	// replacement: the new number in place of the whole one, \1 to \9 filled from regex's groups.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Replacement string `json:"replacement"`
}

// SIPRouteSetHeader is a header to add.
type SIPRouteSetHeader struct {
	// name of the header: X-Edge-*, and not one the edge sets itself (X-Edge-Peer, X-Edge-Route).
	// +kubebuilder:validation:MaxLength=39
	// +kubebuilder:validation:Pattern=`^X-Edge-[A-Za-z0-9-]{1,32}$`
	// +kubebuilder:validation:XValidation:rule="!(self.lowerAscii() in ['x-edge-peer', 'x-edge-route'])",message="X-Edge-Peer and X-Edge-Route are the edge's own"
	Name string `json:"name"`
	// value of the header.
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[^\r\n]*$`
	Value string `json:"value"`
}

// SIPRouteReject is the final response a rejected call gets.
type SIPRouteReject struct {
	// code: 400 to 699.
	// +kubebuilder:validation:Minimum=400
	// +kubebuilder:validation:Maximum=699
	Code int32 `json:"code"`
}

// SIPRouteBackendRef is where a matching call goes.
// +kubebuilder:validation:XValidation:rule="!has(self.authSecretRef) || (has(self.kind) && self.kind == 'Peer')",message="authSecretRef is for a Peer"
type SIPRouteBackendRef struct {
	// kind of the backend: a FreeswitchCluster, or a Peer.
	// +kubebuilder:validation:Enum=FreeswitchCluster;Peer
	// +kubebuilder:default=FreeswitchCluster
	// +optional
	Kind string `json:"kind,omitempty"`
	// name of the backend, in the route's namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// authSecretRef names a Secret, in the route's namespace, with the credentials (keys username and password, and
	// optionally realm) this rule's calls answer the Peer's challenges with, in place of the Peer's own.
	// +optional
	AuthSecretRef *PeerSecretRef `json:"authSecretRef,omitempty"`
}

// SIPRouteParentStatus is how one KamailioCluster sees the route.
type SIPRouteParentStatus struct {
	// parentRef is the KamailioCluster.
	ParentRef PeerParentRef `json:"parentRef"`

	// conditions: Accepted, ResolvedRefs, Conflicted.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// SIPRouteStatus defines the observed state of SIPRoute.
type SIPRouteStatus struct {
	// parents, one entry per KamailioCluster in spec.parentRefs that exists, written by that cluster's controller.
	// +listType=atomic
	// +optional
	Parents []SIPRouteParentStatus `json:"parents,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Parents",type=string,JSONPath=`.spec.parentRefs[*].name`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// SIPRoute picks where calls go by the number dialled, and the Peer or fleet they came from: the FreeSWITCH fleets or,
// for a fleet's calls out, the Peers, a rewrite of the number, headers for FreeSWITCH, or a refusal. Shaped like
// Gateway API's HTTPRoute.
type SIPRoute struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of SIPRoute
	// +required
	Spec SIPRouteSpec `json:"spec"`

	// status defines the observed state of SIPRoute
	// +optional
	Status SIPRouteStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// SIPRouteList contains a list of SIPRoute
type SIPRouteList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []SIPRoute `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &SIPRoute{}, &SIPRouteList{})
		return nil
	})
}
