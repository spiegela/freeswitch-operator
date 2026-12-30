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
	// PeerReasonConflicted: another Peer, or a spec.trustedPeers entry, claimed an overlapping source first, and
	// spec.match doesn't tell the two apart.
	PeerReasonConflicted = "Conflicted"
	// PeerReasonEncryptionBelowMinimum: the parent's spec.media.minimumEncryption is Required, and the Peer can send
	// plain RTP without saying why (spec.media.plainRTPReason).
	PeerReasonEncryptionBelowMinimum = "EncryptionBelowMinimum"

	// PeerResolved, in status.conditions, is True when every DNS name in spec.sources resolved at its last look.
	// Only a Peer with a name in its sources has it.
	PeerResolved = "Resolved"
	// PeerReasonResolved: every name resolved.
	PeerReasonResolved = "Resolved"
	// PeerReasonResolveFailed: a name didn't resolve. Its last addresses (in status.resolved) stay in use.
	PeerReasonResolveFailed = "ResolveFailed"

	// PeerAvailable, in a status.parents entry, is True while at least one of spec.destinations is up on every
	// active Kamailio of the parent, as its dispatcher's probes see it ("2/2 destinations up"). Only a Peer with
	// destinations, once the parent has read them, has it.
	PeerAvailable = "Available"
	// PeerReasonDestinationsUp: at least one destination is up.
	PeerReasonDestinationsUp = "DestinationsUp"
	// PeerReasonDestinationsDown: no destination is up.
	PeerReasonDestinationsDown = "DestinationsDown"

	// PeerResolvedRefs, in a status.parents entry, is False when spec.authSecretRef names a Secret that doesn't
	// exist or lacks username or password (the peer's challenges are then passed back to the caller), or when
	// spec.tls.caSecretRef names one that doesn't exist or has no certificates in ca.crt (TLS connections to the peer
	// then fail). Only a Peer with either has it.
	PeerResolvedRefs = "ResolvedRefs"
	// PeerReasonResolvedRefs: each Secret holds what it is named for (credentials, a CA).
	PeerReasonResolvedRefs = "ResolvedRefs"
	// PeerReasonRefNotResolved: a Secret is missing, or lacks a key.
	PeerReasonRefNotResolved = "RefNotResolved"

	// PeerTLSVerification is False while spec.tls.verify is None: the certificate the peer presents isn't checked.
	// Only such a Peer has it.
	PeerTLSVerification = "TLSVerification"
	// PeerReasonVerificationOff: spec.tls.verify is None.
	PeerReasonVerificationOff = "VerificationOff"

	// PeerMediaEncrypted is True when every call with the Peer has SRTP (spec.media.encryption Required).
	PeerMediaEncrypted = "MediaEncrypted"
	// PeerReasonSRTPRequired: a call without SRTP is refused.
	PeerReasonSRTPRequired = "SRTPRequired"
	// PeerReasonPlainRTP: spec.media.encryption is None.
	PeerReasonPlainRTP = "PlainRTP"
	// PeerReasonPlainRTPPossible: spec.media.encryption is Optional, so the peer may take a call without SRTP.
	PeerReasonPlainRTPPossible = "PlainRTPPossible"

	// PeerTLSForwardSecrecy is False while a Peer with SRTP may use a TLS suite without forward secrecy: whoever
	// records its signaling and later gets the edge's key can read the SRTP keys in it. Only such a Peer has it.
	PeerTLSForwardSecrecy = "TLSForwardSecrecy"
	// PeerReasonNoForwardSecrecy: spec.tls.ciphers lists a suite with RSA key exchange.
	PeerReasonNoForwardSecrecy = "NoForwardSecrecy"

	// PeerTLSConnectionShared, in a status.parents entry, is True when another TLS Peer of the parent has a
	// destination at the same address and port. Kamailio keeps one connection per address, opened with the profile
	// (CA, verify, ciphers) of whichever Peer connected first, so the other Peer's settings may not apply. Only such
	// a Peer has it.
	PeerTLSConnectionShared = "TLSConnectionShared"
	// PeerReasonSharedDestination: a destination's address and port are another TLS Peer's too.
	PeerReasonSharedDestination = "SharedDestination"

	// PeerSetIDMin is the first dispatcher set ID a Peer's destinations take; fleets keep 1-99.
	PeerSetIDMin = 100
)

// PeerParentRef names a KamailioCluster in the Peer's namespace.
type PeerParentRef struct {
	// name of the KamailioCluster.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// PeerSpec defines the desired state of Peer.
// +kubebuilder:validation:XValidation:rule="!has(self.transport) || !has(self.destinations) || self.destinations.all(d, !d.uri.contains(';transport=') || d.uri.endsWith(';transport=' + self.transport.lowerAscii()))",message="a destination's transport must be spec.transport"
// +kubebuilder:validation:XValidation:rule="!has(self.tls) || (has(self.transport) && self.transport == 'TLS')",message="tls needs transport TLS"
// +kubebuilder:validation:XValidation:rule="!has(self.media) || !has(self.media.encryption) || self.media.encryption == 'None' || (has(self.transport) && self.transport == 'TLS')",message="media.encryption needs transport TLS: the SRTP keys travel in the SDP"
type PeerSpec struct {
	// parentRefs are the KamailioClusters that take calls from this peer, in its namespace.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=name
	ParentRefs []PeerParentRef `json:"parentRefs"`

	// sources the peer's signaling comes from: CIDRs (IPv4 or IPv6; a single address is a /32 or /128) or DNS names.
	// A name is resolved (A and AAAA) by the operator, again at its records' TTL (5 s to 5 min), and its addresses
	// are shown in status.resolved. A request from a source is the peer's: Kamailio takes it, removes any X-Edge-*
	// header it carries, and adds X-Edge-Peer with the Peer's name. Sources no Peer (or spec.trustedPeers entry)
	// claims are dropped unanswered, once a parent has any.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self.all(s, isCIDR(s) || s.matches('^([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?[.])+[a-z]([-a-z0-9]{0,61}[a-z0-9])?[.]?$'))",message="each source is a CIDR or a DNS name"
	// +listType=set
	Sources []string `json:"sources"`

	// match tells this peer apart from other Peers whose sources it shares (a platform such as Twilio or Zoom
	// signals for all its tenants from the same addresses). Peers that share sources must each have one, and name
	// the same CIDRs. A request from a shared source that matches no Peer's rule is refused (403); header rules are
	// checked before called-number rules.
	// +optional
	Match *PeerMatch `json:"match,omitempty"`

	// destinations are where calls to the peer go, in failover order: the first that is up takes each call, and a
	// call it answers with 503, or doesn't answer, goes on to the next. Each is the peer's dispatcher set in its
	// parents' Kamailio, from set 100 up (status.parents[].setID), reloaded live. Calls reach the Peer through a
	// SIPRoute rule that names it in backendRefs. An OPTIONS from one of the parents' FreeSWITCH nodes whose
	// Request-URI host is the Peer's name goes there too.
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:XValidation:rule="self.all(d, self.exists_one(e, e.uri == d.uri))",message="each destination is listed once"
	// +listType=atomic
	// +optional
	Destinations []PeerDestination `json:"destinations,omitempty"`

	// numbers is how the peer writes numbers, each way. Numbers from the peer are made E.164 (the Request-URI, From
	// and To users of a new call, and Refer-To and Referred-By in a REFER), so routes match them in one form, and
	// numbers to it are written in its format. A user that isn't a number in the format (a name, a SIP user name, a
	// short code of 3 digits or fewer) passes as it is. Unset: E.164 both ways.
	// +optional
	Numbers *PeerNumbers `json:"numbers,omitempty"`

	// hosts the edge writes in requests to the peer, in place of its own addresses and the peer's name.
	// +optional
	Hosts *PeerHosts `json:"hosts,omitempty"`

	// authSecretRef names a Secret, in the Peer's namespace, with the credentials (keys username and password, and
	// realm if the peer's challenges must match one) Kamailio answers the peer's 401 and 407 challenges with, so the
	// caller never sees them. Without it, a challenge is passed back to the caller.
	// +optional
	AuthSecretRef *PeerSecretRef `json:"authSecretRef,omitempty"`

	// refer is who carries out a transfer (a REFER) in the peer's calls: Edge, FreeSWITCH places the new call itself;
	// Pass, FreeSWITCH passes the REFER on to the peer. Kamailio tells FreeSWITCH in X-Edge-Refer (edge or pass), on
	// each new call from the peer and on the answers to each call to it.
	// +kubebuilder:default=Edge
	// +optional
	Refer PeerRefer `json:"refer,omitempty"`

	// referAtEdge takes some transfers back from a Pass Peer: those to the numbers it lists are placed by the edge,
	// as with refer Edge, for a peer that carries out a transfer to its own extensions but not to the PSTN.
	// +optional
	ReferAtEdge *PeerReferAtEdge `json:"referAtEdge,omitempty"`

	// callerName is what becomes of the caller's display name in every call to the peer: Remove, the peer gets the
	// number alone (carriers use CNAM whatever is sent); Pass, the name goes too, for a PBX that shows it to the
	// person answering.
	// +kubebuilder:default=Remove
	// +optional
	CallerName PeerCallerName `json:"callerName,omitempty"`

	// maxCalls caps the calls the edge has up with the peer at once, both outbound calls and inbound calls routed to
	// it: over it, the peer is skipped in a rule's failover order, and the call gets 503 Peer Limit when no other is
	// left. For a customer PBX, so a fault on our side can't spend its trunk. Unset: no cap. The count is the
	// active Kamailio's, and starts from zero when a standby takes over.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxCalls *int32 `json:"maxCalls,omitempty"`

	// allowedDestinations limits the numbers the edge calls at the peer (a customer PBX: nothing international or
	// premium rate): an E.164 number must start with one of prefixes and none of except, the longer prefix
	// deciding. A refused number skips the peer; with no other left, the call gets 403 Destination Not Allowed.
	// Unset: any number its routes send. docs/outbound.md has a recommended list for NANP.
	// +optional
	AllowedDestinations *PeerAllowedDestinations `json:"allowedDestinations,omitempty"`

	// transport the edge uses toward the peer, and requires from it. Its destinations without a transport parameter
	// get it, and one that names another is refused. With TLS, requests from the peer's sources that don't arrive
	// over TLS get 403 TLS Required, so the peer can't be downgraded to plain SIP. Unset: each destination's URI
	// says (UDP without one), and the peer may send over any transport, as before.
	// +optional
	Transport *PeerTransport `json:"transport,omitempty"`

	// tls is how the edge checks the peer when it connects to it over TLS. Needs transport TLS. Unset: the chain and
	// the destination's host are checked against the image's public roots, with the default suites.
	// +optional
	TLS *PeerTLS `json:"tls,omitempty"`

	// media is whether calls with the peer carry SRTP. Unset: plain RTP.
	// +optional
	Media *PeerMedia `json:"media,omitempty"`
}

// MediaEncryption is whether a peer's calls carry SRTP (SDES, RFC 4568: the keys are in the SDP).
// +kubebuilder:validation:Enum=None;Optional;Required
type MediaEncryption string

const (
	// MediaEncryptionNone: the edge offers the peer plain RTP. A call the peer offers with keys still gets SRTP.
	MediaEncryptionNone MediaEncryption = "None"
	// MediaEncryptionOptional: the edge offers keys with plain RTP's profile, and takes an answer with or without.
	MediaEncryptionOptional MediaEncryption = "Optional"
	// MediaEncryptionRequired: a call without SRTP is refused, each way.
	MediaEncryptionRequired MediaEncryption = "Required"
)

// PeerMedia is a peer's media policy.
// +kubebuilder:validation:XValidation:rule="!has(self.plainRTPReason) || !has(self.encryption) || self.encryption != 'Required'",message="plainRTPReason is for a peer that can send plain RTP: encryption Required can't"
type PeerMedia struct {
	// encryption: None, plain RTP toward the peer; Optional, SRTP when the peer takes the keys the edge offers, or
	// offers its own, and plain RTP otherwise; Required, SRTP or no call: an offer from the peer without RTP/SAVP and
	// AES_CM_128_HMAC_SHA1_80 or _32 keys gets 488 SRTP Required, and a plain answer from it ends the call. Optional
	// and Required need transport TLS.
	// +kubebuilder:default=None
	// +optional
	Encryption MediaEncryption `json:"encryption,omitempty"`

	// plainRTPReason is why this peer may send audio unencrypted, or what accepts that risk. A KamailioCluster whose
	// spec.media.minimumEncryption is Required takes a peer without encryption Required only if it has one.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	PlainRTPReason string `json:"plainRTPReason,omitempty"`
}

// PeerTransport is the transport the edge uses with a peer.
// +kubebuilder:validation:Enum=UDP;TCP;TLS
type PeerTransport string

const (
	PeerTransportUDP PeerTransport = "UDP"
	PeerTransportTCP PeerTransport = "TCP"
	PeerTransportTLS PeerTransport = "TLS"
)

// PeerTLSVerify is how much of a peer's certificate the edge checks.
// +kubebuilder:validation:Enum=Full;ChainOnly;None
type PeerTLSVerify string

const (
	// PeerTLSVerifyFull checks the chain and the name (serverName, or the destination's host).
	PeerTLSVerifyFull PeerTLSVerify = "Full"
	// PeerTLSVerifyChainOnly checks the chain alone, for a destination given by address whose certificate names
	// something else.
	PeerTLSVerifyChainOnly PeerTLSVerify = "ChainOnly"
	// PeerTLSVerifyNone checks nothing. The Peer's status says so in a TLSVerification condition.
	PeerTLSVerifyNone PeerTLSVerify = "None"
)

// PeerTLS is how the edge checks a peer's certificate, and the suites it may use with it.
type PeerTLS struct {
	// serverName the edge sends (SNI) and checks the certificate for. Unset: each destination's host.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^([A-Za-z0-9]([-A-Za-z0-9]{0,61}[A-Za-z0-9])?[.])*[A-Za-z0-9]([-A-Za-z0-9]{0,61}[A-Za-z0-9])?$`
	// +optional
	ServerName string `json:"serverName,omitempty"`

	// caSecretRef names a Secret or kubernetes.io/tls Secret, in the Peer's namespace, whose ca.crt holds the roots
	// to trust for this peer, in place of the image's public roots: a peer on a private CA is pinned to it.
	// +optional
	CASecretRef *PeerSecretRef `json:"caSecretRef,omitempty"`

	// verify is how much of the certificate is checked. A destination whose certificate fails can't be connected
	// to: its probes fail and it leaves rotation, as a dead one does.
	// +kubebuilder:default=Full
	// +optional
	Verify PeerTLSVerify `json:"verify,omitempty"`

	// ciphers are TLS 1.2 suites, by their OpenSSL names, this peer may use besides the edge's defaults (ECDHE with
	// AES-GCM or ChaCha20-Poly1305): for a peer that can only do an older suite, such as AES256-SHA. Offered only to
	// this peer when the edge connects; accepted from any client while a Peer lists it (the KamailioCluster's
	// TLSLegacyCiphers condition names each). An RSA key exchange suite needs an RSA certificate.
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:Pattern=`^[A-Z0-9][A-Z0-9-]{2,63}$`
	// +listType=set
	// +optional
	Ciphers []string `json:"ciphers,omitempty"`
}

// PeerAllowedDestinations are E.164 prefixes a peer may be called at.
type PeerAllowedDestinations struct {
	// prefixes the number must start with.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:Pattern=`^\+[0-9]{1,15}$`
	// +listType=set
	Prefixes []string `json:"prefixes"`
	// except: prefixes within those it must not start with.
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:Pattern=`^\+[0-9]{1,15}$`
	// +listType=set
	// +optional
	Except []string `json:"except,omitempty"`
}

// NumberFormat is how a peer or a fleet writes a telephone number.
//   - E164: +, the country code and the national number (+15555550100).
//   - E164NoPlus: the same digits without the + (15555550100).
//   - National: the national number alone (5555550100), in the country of countryCode.
//
// +kubebuilder:validation:Enum=E164;E164NoPlus;National
type NumberFormat string

const (
	NumberFormatE164       NumberFormat = "E164"
	NumberFormatE164NoPlus NumberFormat = "E164NoPlus"
	NumberFormatNational   NumberFormat = "National"
)

// PeerNumbers is a peer's number format, each way.
// +kubebuilder:validation:XValidation:rule="(self.inbound != 'National' && self.outbound != 'National') || has(self.countryCode)",message="National needs countryCode"
type PeerNumbers struct {
	// inbound is how the peer writes numbers in what it sends the edge.
	// +kubebuilder:default=E164
	// +optional
	Inbound NumberFormat `json:"inbound,omitempty"`
	// outbound is how the peer takes numbers in what the edge sends it.
	// +kubebuilder:default=E164
	// +optional
	Outbound NumberFormat `json:"outbound,omitempty"`
	// countryCode for National: a national number is in this country.
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]{0,2}$`
	// +optional
	CountryCode string `json:"countryCode,omitempty"`
	// extensionDigits: a user of only digits, this many or fewer, is an extension, not a number: no format rule
	// touches it, so a PBX's 7555 stays 7555 in a call's Request-URI and To and in a REFER's Refer-To and
	// Referred-By. The fleet's format is applied too, so set its own extensionDigits with this one. 0 (the default): only 3 digits or fewer pass as they are.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=9
	// +optional
	ExtensionDigits int32 `json:"extensionDigits,omitempty"`
}

// FleetNumbers is a FreeSWITCH fleet's number format.
// +kubebuilder:validation:XValidation:rule="self.format != 'National' || has(self.countryCode)",message="National needs countryCode"
type FleetNumbers struct {
	// format the fleet writes and takes numbers in.
	Format NumberFormat `json:"format"`
	// countryCode for National: a national number is in this country.
	// +kubebuilder:validation:Pattern=`^[1-9][0-9]{0,2}$`
	// +optional
	CountryCode string `json:"countryCode,omitempty"`
	// extensionDigits: a user of only digits, this many or fewer, is an extension, not a number: no format rule
	// touches it, so a PBX's 7555 stays 7555 in a call's Request-URI and To and in a REFER's Refer-To and
	// Referred-By. Set it on the fleets that call or transfer to a PBX's extensions, and on that Peer. 0 (the default): only 3 digits or fewer pass as they are.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=9
	// +optional
	ExtensionDigits int32 `json:"extensionDigits,omitempty"`
}

// PeerHosts are the hosts the edge writes in requests to a peer.
type PeerHosts struct {
	// from is the From host (TeamUp's sbc.instruments.com): a domain the peer knows the edge by, in place of its
	// address. Unset: as FreeSWITCH wrote it.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9]([-A-Za-z0-9.]*[A-Za-z0-9])?$`
	// +optional
	From string `json:"from,omitempty"`
	// requestURI is the Request-URI and To host (Zoom's own name), while the request still goes to the destination
	// the dispatcher picked. Unset: the destination's host in the Request-URI, and To as FreeSWITCH wrote it.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9]([-A-Za-z0-9.]*[A-Za-z0-9])?$`
	// +optional
	RequestURI string `json:"requestURI,omitempty"`
}

// PeerSecretRef names a Secret in the namespace of the object that has the reference.
type PeerSecretRef struct {
	// name of the Secret.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// PeerRefer is who carries out a transfer in a peer's calls.
// +kubebuilder:validation:Enum=Edge;Pass
type PeerRefer string

const (
	// PeerReferEdge: FreeSWITCH places the transfer's new call itself (X-Edge-Refer: edge).
	PeerReferEdge PeerRefer = "Edge"
	// PeerReferPass: FreeSWITCH passes the REFER on to the peer (X-Edge-Refer: pass).
	PeerReferPass PeerRefer = "Pass"
)

// PeerReferAtEdge are the transfers the edge places itself in a Pass Peer's calls.
type PeerReferAtEdge struct {
	// prefixes of the Refer-To numbers (E.164) the edge transfers itself. An extension, or any user that isn't an
	// E.164 number, matches none and is passed.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:Pattern=`^\+[0-9]{1,15}$`
	// +listType=set
	Prefixes []string `json:"prefixes"`
}

// PeerCallerName is what becomes of the caller's display name toward a peer.
// +kubebuilder:validation:Enum=Remove;Pass
type PeerCallerName string

const (
	// PeerCallerNameRemove: the peer gets the caller's number alone.
	PeerCallerNameRemove PeerCallerName = "Remove"
	// PeerCallerNamePass: the caller's display name goes to the peer too.
	PeerCallerNamePass PeerCallerName = "Pass"
)

// PeerDestination is one signaling address of a peer.
type PeerDestination struct {
	// uri of the destination: sip:<host>[:<port>][;transport=udp|tcp|tls]. A host name is resolved by Kamailio when it
	// loads the set.
	// +kubebuilder:validation:MinLength=5
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^sip:(\[[0-9A-Fa-f:.]+\]|[A-Za-z0-9]([-A-Za-z0-9.]*[A-Za-z0-9])?)(:[0-9]{1,5})?(;transport=(udp|tcp|tls))?$`
	URI string `json:"uri"`

	// healthCheck: Kamailio probes the destination with OPTIONS (every 10 s; two misses take it out of rotation,
	// and two answers bring it back, or one over TLS). False: never probed, and always taken as up. Default true.
	// +optional
	HealthCheck *bool `json:"healthCheck,omitempty"`
}

// PeerMatch is one rule that picks out a peer's requests among those from sources other Peers share. Exactly one
// field is set.
// +kubebuilder:validation:XValidation:rule="has(self.header) != has(self.calledNumbers)",message="set exactly one of header and calledNumbers"
type PeerMatch struct {
	// header: requests carrying this header with exactly this value are the peer's (Twilio's X-Twilio-AccountSid).
	// +optional
	Header *PeerHeaderMatch `json:"header,omitempty"`

	// calledNumbers are prefixes of the called number (the Request-URI user): a request whose number starts with
	// one is the peer's (Zoom, ElevenLabs). The longest prefix among the Peers sharing a source wins. A full number
	// is a prefix too.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=32
	// +kubebuilder:validation:items:Pattern=`^[-+0-9A-Za-z_.*#]+$`
	// +listType=set
	// +optional
	CalledNumbers []string `json:"calledNumbers,omitempty"`
}

// PeerHeaderMatch is a header and the value that marks a peer's requests.
type PeerHeaderMatch struct {
	// name of the header, matched in any case. Not an X-Edge-* header: Kamailio removes those from every peer.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9!%'*+.^_|~-]+$`
	// +kubebuilder:validation:XValidation:rule="!self.lowerAscii().startsWith('x-edge-')",message="X-Edge-* headers are the edge's own"
	Name string `json:"name"`
	// value the header has, exactly.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Value string `json:"value"`
}

// PeerResolvedName is a DNS name in spec.sources and the addresses it resolved to.
type PeerResolvedName struct {
	// name as spec.sources gives it.
	Name string `json:"name"`
	// addresses it resolved to at the last look that answered, in use as the peer's sources.
	// +listType=atomic
	// +optional
	Addresses []string `json:"addresses,omitempty"`
}

// PeerParentStatus is how one KamailioCluster sees the Peer.
type PeerParentStatus struct {
	// parentRef is the KamailioCluster.
	ParentRef PeerParentRef `json:"parentRef"`

	// setID is the dispatcher set holding spec.destinations in this parent's Kamailio, from 100 up, kept for as long
	// as the Peer has destinations and is Accepted there.
	// +optional
	SetID *int32 `json:"setID,omitempty"`

	// conditions: Accepted (False with reason Conflicted when an older Peer, or a spec.trustedPeers entry, claims an
	// overlapping source and spec.match doesn't tell them apart: this one is left out and the older keeps working; or
	// EncryptionBelowMinimum when the parent requires SRTP and the Peer has neither it nor a plainRTPReason),
	// Available, for a Peer with destinations ("1/2 destinations up"), ResolvedRefs, for a Peer with an authSecretRef
	// or a tls.caSecretRef, and TLSConnectionShared, while another Peer has the same TLS destination.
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

	// resolved, one entry per DNS name in spec.sources.
	// +listType=atomic
	// +optional
	Resolved []PeerResolvedName `json:"resolved,omitempty"`

	// conditions: MediaEncrypted (every call has SRTP); Resolved, for a Peer with DNS names in spec.sources;
	// TLSVerification, while spec.tls.verify is None; and TLSForwardSecrecy, while a Peer with SRTP may use a suite
	// without it.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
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
