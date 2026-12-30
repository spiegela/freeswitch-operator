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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// KamailioClusterLabel names the KamailioCluster a pod belongs to. It is its own key, so a Kamailio pod is never
// taken for a FreeSWITCH one (ClusterLabel).
const KamailioClusterLabel = "sip.instruments.com/kamailio-cluster"

// KamailioRPCSpec configures the JSON-RPC port the operator drives Kamailio through.
type KamailioRPCSpec struct {
	// port for JSON-RPC over HTTP. It listens on the pod's own address only, and every request needs the
	// token in the <name>-jsonrpc Secret. Keep it closed to the outside all the same.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=5070
	// +optional
	Port int32 `json:"port,omitempty"`
}

// KamailioMetricsSpec configures the port Kamailio serves Prometheus metrics on.
type KamailioMetricsSpec struct {
	// port for GET /metrics, in the Prometheus text format, for a Prometheus server or an OpenTelemetry
	// Collector's prometheus receiver to scrape. It listens on the pod's own address only and needs no token: it
	// serves counters, nothing that changes Kamailio.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=5071
	// +optional
	Port int32 `json:"port,omitempty"`
}

// SIPCaptureSpec sends a copy of every SIP message a pod sends or receives to a HEP collector (Homer, or the
// call tracer in cmd/call-tracer), in HEPv3 over UDP.
type SIPCaptureSpec struct {
	// address of the collector, host:port. The host may be a DNS name (a Service in the cluster, say): Kamailio
	// resolves it as it sends.
	// +kubebuilder:validation:Pattern=`^(\[[0-9A-Fa-f:.]+\]|[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?):[0-9]{1,5}$`
	// +kubebuilder:validation:MaxLength=255
	Address string `json:"address"`

	// captureID tells the collector which component sent a copy. Give each component its own, so a message
	// that both ends of a hop capture can be told apart.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4294967295
	// +kubebuilder:default=1
	// +optional
	CaptureID int64 `json:"captureID,omitempty"`
}

// KamailioDrainSpec configures how a Kamailio pod stops.
type KamailioDrainSpec struct {
	// maxDrainSeconds is how long a stopping pod waits for its open transactions to finish, answering new
	// calls with 503 meanwhile. Kamailio holds transactions, not calls, so this is short.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=40
	// +optional
	MaxDrainSeconds int64 `json:"maxDrainSeconds,omitempty"`
}

// DispatchTarget is one FreeSWITCH fleet Kamailio sends calls to.
type DispatchTarget struct {
	// freeswitchCluster names a FreeswitchCluster in this namespace. It must set spec.dispatcher: its setID and
	// the list it publishes are what Kamailio loads.
	// +kubebuilder:validation:MinLength=1
	FreeswitchCluster string `json:"freeswitchCluster"`
}

// TrustedPeer is a SIP peer (a carrier, a PBX, a test bench) whose addresses may start calls through Kamailio.
type TrustedPeer struct {
	// name of the peer, for people reading the spec and the rendered config.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9._-]*$`
	Name string `json:"name"`

	// addresses the peer's signaling comes from, as CIDRs (IPv4 or IPv6; a single address is a /32 or /128).
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:Format=cidr
	// +listType=set
	Addresses []string `json:"addresses"`
}

// KamailioClusterSpec defines the desired state of KamailioCluster.
// +kubebuilder:validation:XValidation:rule="self.sip.port != self.rpc.port",message="sip.port and rpc.port must differ"
// +kubebuilder:validation:XValidation:rule="self.metrics.port != self.sip.port && self.metrics.port != self.rpc.port",message="metrics.port must differ from sip.port and rpc.port"
type KamailioClusterSpec struct {
	// replicas is the number of Kamailio pods, one per node.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=2
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// image is the Kamailio image (6.0 or later), with kamailio, /bin/sh, wget, nc, pgrep and awk. With tls, its tls
	// module must have verify_server_name, as the one images/kamailio builds does. Pin it by digest.
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`

	// imagePullPolicy for the image.
	// +optional
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`

	// imagePullSecrets for the image.
	// +optional
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`

	// resources for the Kamailio container.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// env adds environment variables to the Kamailio container.
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`

	// nodeSelector picks the nodes that hold the edge's signaling addresses.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// tolerations for those nodes.
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// sip configures the SIP port peers reach Kamailio on.
	// +kubebuilder:default={}
	// +optional
	SIP SIPSpec `json:"sip,omitzero"`

	// rpc configures the operator's JSON-RPC port.
	// +kubebuilder:default={}
	// +optional
	RPC KamailioRPCSpec `json:"rpc,omitzero"`

	// metrics configures the Prometheus metrics port.
	// +kubebuilder:default={}
	// +optional
	Metrics KamailioMetricsSpec `json:"metrics,omitzero"`

	// externalAddress says what each pod advertises in Via and Record-Route. A pod reads it once, when it
	// starts. With source None it is the node's own address.
	// +optional
	ExternalAddress ExternalAddressSpec `json:"externalAddress,omitzero"`

	// drain settings.
	// +optional
	Drain KamailioDrainSpec `json:"drain,omitzero"`

	// failover configures how the operator watches each Kamailio pod's health and what it does about one that has
	// failed. Unset, it is mode Detect with every default.
	// +optional
	Failover *KamailioFailoverSpec `json:"failover,omitempty"`

	// dispatch lists the FreeSWITCH fleets new calls go to, in priority order: a call goes to the first fleet
	// with an active node, and fails over to the next. Changing this list rolls the Kamailio pods; changes in
	// each fleet's membership reach them live.
	// +listType=map
	// +listMapKey=freeswitchCluster
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Dispatch []DispatchTarget `json:"dispatch,omitempty"`

	// trustedPeers is deprecated: write a Peer for each instead. Each entry is a source of its own, as a Peer by its
	// name would be: it renders into the permissions table with its name as the tag (X-Edge-Peer), and sets a
	// Deprecated condition. With entries here or any Peer, those are the only sources Kamailio takes requests from,
	// besides the FreeSWITCH nodes in spec.dispatch: any request from another address (a new call, a keepalive, a
	// request inside a dialog) is dropped unanswered and counted in
	// kamailio_rejected_requests_total{reason="untrusted_source"}. With neither, every source is taken. Changes
	// reach the pods live, with no roll.
	//
	// It guards signaling only. Media goes straight between peers and FreeSWITCH, so a firewall in front of the
	// FreeSWITCH nodes' RTP ports should admit the peers' media addresses, which often differ from these.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	// +optional
	TrustedPeers []TrustedPeer `json:"trustedPeers,omitempty"`

	// capture, when set, sends a HEPv3 copy of every SIP message to a collector, for per-call traces. Copies go
	// over UDP and are never waited on, so a missing collector costs nothing but the copies. Setting or changing
	// it rolls the Kamailio pods.
	// +optional
	Capture *SIPCaptureSpec `json:"capture,omitempty"`

	// tls adds a SIP over TLS listener on the peer side (#53). Kamailio ends TLS: toward FreeSWITCH it stays plain
	// SIP on the private network. Adding it, or changing its port or serverName, rolls the pods once; a new
	// certificate, or a Peer's TLS settings, reach them live (tls.reload). With a cert-manager issuer named in the
	// cluster's annotations (cert-manager.io/issuer or cert-manager.io/cluster-issuer), the operator creates and
	// owns the Certificate that writes the Secret; docs/tls-srtp.md lists the annotations it honours.
	// +optional
	TLS *KamailioTLSSpec `json:"tls,omitempty"`

	// media is the least encryption the edge takes from its Peers.
	// +optional
	Media *KamailioMediaSpec `json:"media,omitempty"`

	// reloadDelaySeconds is how long after a dispatcher list change the operator asks Kamailio to reload it,
	// to give the kubelet time to update the mounted file. It then checks the list was loaded, and reloads
	// again every 10 seconds until it is.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=75
	// +optional
	ReloadDelaySeconds int32 `json:"reloadDelaySeconds,omitempty"`
}

// MinimumEncryption is the least media encryption a KamailioCluster takes from a Peer that doesn't say why it has less.
// +kubebuilder:validation:Enum=None;Required
type MinimumEncryption string

const (
	// MinimumEncryptionNone takes every Peer.
	MinimumEncryptionNone MinimumEncryption = "None"
	// MinimumEncryptionRequired takes Peers with encryption Required, and others only with a plainRTPReason.
	MinimumEncryptionRequired MinimumEncryption = "Required"
)

// KamailioMediaSpec is the edge's media policy.
type KamailioMediaSpec struct {
	// minimumEncryption: with Required, a Peer whose spec.media.encryption isn't Required and that has no
	// plainRTPReason isn't Accepted (EncryptionBelowMinimum): its requests are dropped unanswered, as an unknown
	// source's are, and no call goes to it. Peers it refuses lose service at once when it is set:
	// status.plainMediaPeers shows beforehand which have no reason. spec.trustedPeers entries aren't checked.
	// +kubebuilder:default=None
	// +optional
	MinimumEncryption MinimumEncryption `json:"minimumEncryption,omitempty"`
}

// PlainMediaPeer is a Peer whose calls can carry plain RTP.
type PlainMediaPeer struct {
	// name of the Peer.
	Name string `json:"name"`
	// encryption the Peer has: None or Optional.
	Encryption MediaEncryption `json:"encryption"`
	// reason is its plainRTPReason.
	// +optional
	Reason string `json:"reason,omitempty"`
}

// KamailioTLSSpec is the edge's SIP over TLS listener and its certificate.
type KamailioTLSSpec struct {
	// port Kamailio takes SIP over TLS on, on the peer side only.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +kubebuilder:default=5061
	// +optional
	Port int32 `json:"port,omitempty"`

	// serverName is the name peers are given for the edge: advertised in Record-Route and Via toward them, taken as
	// Kamailio's own, and the name the certificate must hold. It has to resolve to status.signalingAddresses; the
	// operator doesn't manage DNS.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?[.])+[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`
	ServerName string `json:"serverName"`

	// dnsNames are further names the certificate holds, besides serverName (another name peers use). With a
	// cert-manager issuer they are the Certificate's names after serverName.
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern=`^(\*[.])?([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?[.])+[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`
	// +listType=set
	// +optional
	DNSNames []string `json:"dnsNames,omitempty"`

	// certificateSecretRef names the kubernetes.io/tls Secret, in the cluster's namespace, holding the certificate
	// (tls.crt: the leaf, then its intermediates) and its key (tls.key). The operator checks it (the key matches, the
	// leaf names serverName, it is in date, the chain is complete) before copying it to the fleet's own Secret, so a
	// bad one is never served. Unset with a cert-manager issuer: <name>-kamailio-tls. Unset without one: no
	// certificate, and CertificateReady says so.
	// +optional
	CertificateSecretRef *PeerSecretRef `json:"certificateSecretRef,omitempty"`
}

// KamailioTLSStatus is the certificate the edge serves.
type KamailioTLSStatus struct {
	// notAfter is when the served leaf certificate expires.
	// +optional
	NotAfter *metav1.Time `json:"notAfter,omitempty"`
	// dnsNames the served leaf holds.
	// +listType=atomic
	// +optional
	DNSNames []string `json:"dnsNames,omitempty"`
	// chain is the served chain, leaf first, for peers that pin a root or an intermediate.
	// +listType=atomic
	// +optional
	Chain []CertificateInfo `json:"chain,omitempty"`
}

// CertificateInfo describes one certificate of a chain.
type CertificateInfo struct {
	// subject's distinguished name.
	Subject string `json:"subject"`
	// issuer's distinguished name.
	Issuer string `json:"issuer"`
	// notAfter is when it expires.
	NotAfter metav1.Time `json:"notAfter"`
	// sha256 fingerprint of the DER certificate, in hex.
	SHA256 string `json:"sha256"`
}

// KamailioFailoverSpec configures a Kamailio fleet's failover, as FreeswitchCluster's spec.failover does a
// FreeSWITCH fleet's. Three independent signals feed the verdict: the node (its kubelet's lease, and the control
// plane's view of it), the pod's readiness, and the operator's probes of Kamailio's JSON-RPC port (any HTTP answer,
// a 401 included, shows Kamailio alive and reachable; SIP probes would be dropped as untrusted). Only pods that
// have been ready are probed, so a standby waiting for an address isn't Suspect. Failing over a pod fences its node,
// so pools take their addresses off it (a standby takes the address over), and deletes the pod at once.
type KamailioFailoverSpec struct {
	// mode is Detect (report health; fail over only pods a person annotates sip.instruments.com/fail-over) or
	// Automatic (also fail over a pod found Failed, one at a time, and only one that has been ready).
	// +kubebuilder:default=Detect
	// +optional
	Mode FailoverMode `json:"mode,omitempty"`
	// signalsRequired is how many independent signals must fail together before a pod is Failed. With 2, a node
	// whose kubelet is lost but whose Kamailio still answers stays Suspect. The readiness signal doesn't count while
	// the node is lost, so 2 is the most there can be.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=2
	// +kubebuilder:default=2
	// +optional
	SignalsRequired int32 `json:"signalsRequired,omitempty"`
	// failAfterSeconds is how long that many signals must keep failing before the pod is Failed.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=3600
	// +kubebuilder:default=5
	// +optional
	FailAfterSeconds *int32 `json:"failAfterSeconds,omitempty"`
	// notReadySeconds is how long a pod that has been ready must stay unready before readiness counts as a failing
	// signal.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=3600
	// +kubebuilder:default=20
	// +optional
	NotReadySeconds *int32 `json:"notReadySeconds,omitempty"`
	// rpcProbe configures the probes of each pod's JSON-RPC port: HTTP requests, each a new connection, that any
	// answer passes. Its fields and defaults are FreeswitchCluster's sipProbe's.
	// +optional
	RPCProbe SIPProbeSpec `json:"rpcProbe,omitzero"`
}

// KamailioMember is one Kamailio pod, with the operator's verdict on its health.
type KamailioMember struct {
	Member `json:",inline"`
	// health is the operator's verdict on the pod, from its signals.
	// +optional
	Health *MemberHealth `json:"health,omitempty"`
}

// DispatchSet is one fleet in the combined dispatcher list.
type DispatchSet struct {
	// freeswitchCluster the set comes from.
	FreeswitchCluster string `json:"freeswitchCluster"`
	// setID of the set in Kamailio's dispatcher.
	SetID int32 `json:"setID"`
	// destinations is the number of FreeSWITCH nodes in the set.
	Destinations int32 `json:"destinations"`
}

// KamailioTable is one db_text table the operator renders and has Kamailio reload.
type KamailioTable struct {
	// name of the table: dispatcher, permissions, peer, peermatch, cred, dialplan or route, or tls (tls.cfg).
	Name string `json:"name"`
	// hash of the content last written.
	Hash string `json:"hash"`
	// reloadedHash is the hash every ready pod was last confirmed to hold.
	// +optional
	ReloadedHash string `json:"reloadedHash,omitempty"`
}

// FleetMediaAddresses are the addresses one FreeSWITCH fleet sends and receives media from.
type FleetMediaAddresses struct {
	// freeswitchCluster the addresses belong to.
	FreeswitchCluster string `json:"freeswitchCluster"`
	// addresses of the fleet's SIPAddressPool, sorted. Empty when the fleet doesn't draw from a pool: its media then
	// comes from node addresses, which change as nodes do, so there is nothing fixed to allow-list.
	// +optional
	Addresses []string `json:"addresses,omitempty"`
}

// KamailioClusterStatus defines the observed state of KamailioCluster.
type KamailioClusterStatus struct {
	// observedGeneration is the generation the status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// replicas is the number of pods that exist.
	// +optional
	Replicas int32 `json:"replicas,omitempty"`

	// readyReplicas is the number of pods ready to take calls.
	// +optional
	ReadyReplicas int32 `json:"readyReplicas,omitempty"`

	// updatedReplicas is the number of pods on the latest pod template.
	// +optional
	UpdatedReplicas int32 `json:"updatedReplicas,omitempty"`

	// currentRevision is the revision most pods were created from.
	// +optional
	CurrentRevision string `json:"currentRevision,omitempty"`

	// updateRevision is the revision pods are being moved to.
	// +optional
	UpdateRevision string `json:"updateRevision,omitempty"`

	// members, one per pod, in name order.
	// +listType=map
	// +listMapKey=pod
	// +optional
	Members []KamailioMember `json:"members,omitempty"`

	// lastFailover is the fleet's latest failover. Another automatic failover waits until a pod has become ready
	// since it started (a standby that took the address over, or the replacement), so a failover with nowhere to go
	// doesn't fence node after node.
	// +optional
	LastFailover *FailoverRecord `json:"lastFailover,omitempty"`

	// sets in the combined dispatcher list, in priority order.
	// +optional
	Sets []DispatchSet `json:"sets,omitempty"`

	// signalingAddresses are what a peer allow-lists for signaling: every address of the SIPAddressPool in
	// spec.externalAddress, sorted, whichever pod holds one. A failover moves an address, never changes the list.
	// Empty when the fleet doesn't draw from a pool.
	// +listType=set
	// +optional
	SignalingAddresses []string `json:"signalingAddresses,omitempty"`

	// media lists, per fleet in spec.dispatch, what a peer allow-lists for audio: each FreeSWITCH node sends and
	// receives media from its own pool address, not the signaling one.
	// +listType=map
	// +listMapKey=freeswitchCluster
	// +optional
	Media []FleetMediaAddresses `json:"media,omitempty"`

	// plainMediaPeers are the Peers naming this cluster whose calls can carry plain RTP (spec.media.encryption None or
	// Optional), each with its plainRTPReason: the trunks that may carry audio unencrypted.
	// +listType=map
	// +listMapKey=name
	// +optional
	PlainMediaPeers []PlainMediaPeer `json:"plainMediaPeers,omitempty"`

	// tables are the db_text tables the operator renders for Kamailio (the dispatcher list, the permissions address
	// table, the Peers' and routes' tables) and, with tls, tls.cfg, each with the hash last written and the hash every
	// ready pod was last confirmed to hold. Only a table whose two hashes differ is reloaded.
	// +listType=map
	// +listMapKey=name
	// +optional
	Tables []KamailioTable `json:"tables,omitempty"`

	// tablesUpdatedAt is when a table last changed. The operator asks the pods to reload reloadDelaySeconds later.
	// +optional
	TablesUpdatedAt *metav1.Time `json:"tablesUpdatedAt,omitempty"`

	// tls is the certificate the edge serves, with spec.tls.
	// +optional
	TLS *KamailioTLSStatus `json:"tls,omitempty"`

	// conditions: Ready (every member ready and current), Available (at least one member takes calls),
	// Progressing (a rolling update is under way), Degraded (fewer ready members than replicas), SetConflict
	// (a fleet in dispatch is left out: missing, without spec.dispatcher, or sharing another's setID) and
	// MembersHealthy (no pod Suspect or Failed, and no failover waiting for a pod to take over) and Deprecated (the
	// spec uses a field that is going away: spec.trustedPeers, which Peers replace). With spec.tls: CertificateReady
	// (a checked certificate is served), CertificateAnnotations (every cert-manager.io/* annotation is one the
	// operator honours), CertificateConflict (a Certificate the operator doesn't own writes the same Secret) and
	// TLSLegacyCiphers (suites beyond the defaults that Peers asked for).
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=kc
// +kubebuilder:printcolumn:name="Replicas",type=integer,JSONPath=`.spec.replicas`
// +kubebuilder:printcolumn:name="Ready",type=integer,JSONPath=`.status.readyReplicas`
// +kubebuilder:printcolumn:name="Updated",type=integer,JSONPath=`.status.updatedReplicas`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// KamailioCluster is a fleet of Kamailio proxies holding the edge's signaling addresses and spreading calls over
// one or more FreeswitchClusters.
type KamailioCluster struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of KamailioCluster
	// +required
	Spec KamailioClusterSpec `json:"spec"`

	// status defines the observed state of KamailioCluster
	// +optional
	Status KamailioClusterStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// KamailioClusterList contains a list of KamailioCluster
type KamailioClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []KamailioCluster `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &KamailioCluster{}, &KamailioClusterList{})
		return nil
	})
}
