// Package scenario defines bench scenarios: the calls the runner places into the edge, what the backend and any
// transfer target should do, and what each end must have seen afterwards.
package scenario

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/spiegela/freeswitch-operator/sipbench/internal/mock"
	"github.com/spiegela/freeswitch-operator/sipbench/internal/netem"
	"github.com/spiegela/freeswitch-operator/sipbench/internal/script"
)

// Scenario is one YAML file under scenarios/.
type Scenario struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description,omitempty"`
	// Area groups scenarios in reports, e.g. "basic", "failures", "transfers".
	Area string `yaml:"area,omitempty"`
	// Requires lists capabilities the run must provide, or the scenario is skipped: what sits behind the edge ("mock",
	// "livekit", "ivr"), "esl" (the runner can reach FreeSWITCH's event socket), or an edge feature
	// such as "codec:g722", "fleet" (the runner can act on the FreeSWITCH fleet and read it; see Actions and
	// Expect.MediaAddress), or "proxy" (the edge address is Kamailio, not a FreeSWITCH node).
	Requires []string `yaml:"requires,omitempty"`
	// Setup and Teardown are FreeSWITCH API commands run over the event socket around the scenario.
	Setup    []string `yaml:"setup,omitempty"`
	Teardown []string `yaml:"teardown,omitempty"`
	// Peers are created before the scenario's first message, each naming every KamailioCluster that dispatches to
	// the fleet, and deleted when it ends (or by a removePeers action). Each change waits until every Kamailio has
	// loaded it, and fails if a Kamailio pod restarted or the fleet rolled meanwhile: peers are data. Needs the fleet.
	Peers []Peer `yaml:"peers,omitempty"`
	// Routes are SIPRoutes created after the Peers, in order (a second apart, so each is older than the next), each
	// naming every KamailioCluster that dispatches to the fleet, and deleted when the scenario ends. Each waits
	// until every Kamailio has loaded the route tables, with no restart or roll. Needs the fleet.
	Routes []SIPRoute `yaml:"routes,omitempty"`
	// Backend routes are added to the mock backend for this scenario (merged over its defaults).
	Backend *Backend `yaml:"backend,omitempty"`
	// Target is how the runner's transfer target answers. Defaults to answering and playing 1800 Hz.
	Target *Target `yaml:"target,omitempty"`
	// Options sends an OPTIONS request to the edge and checks the response code.
	Options *Options `yaml:"options,omitempty"`
	Calls   []Call   `yaml:"calls,omitempty"`
	// Raw messages are sent to the edge byte for byte, one exchange after another, before the calls start.
	Raw []Raw `yaml:"raw,omitempty"`
	// Actions run one after another while the calls are up: the scenario's timeline.
	Actions []Action `yaml:"actions,omitempty"`
	// Impairments are network conditions the scenario runs under, in the conformance record's impairment
	// vocabulary (see package netem). Each is in place from before the first message until the scenario ends,
	// or, with at and for, from that long after the first call is answered.
	Impairments []netem.Spec `yaml:"impairments,omitempty"`
	// Impaired is Impairments parsed (by Validate).
	Impaired []*netem.Impairment `yaml:"-"`
	// Metrics are counters the edge should have moved by the end of the scenario, read from the metrics backend
	// the runner queries (-prometheus). Without one they aren't checked, and the result says so.
	Metrics []MetricCheck `yaml:"metrics,omitempty"`
	// TimeoutMs bounds the whole scenario. Default 60000.
	TimeoutMs int `yaml:"timeoutMs,omitempty"`
	// Long marks a scenario that takes long enough (waiting out a media timeout, a blackout, a full roll) to leave
	// out of quick runs: sipbench -short skips it. CI's pull requests run -short; main and release tags run it all.
	Long bool `yaml:"long,omitempty"`

	// Names are DNS names the runner serves for the scenario's Peers, before it creates them.
	Names []Name `yaml:"names,omitempty"`

	// File is where the scenario was loaded from.
	File string `yaml:"-"`
}

// Peer is a Peer resource the scenario creates.
type Peer struct {
	// Name is the Peer's, and so its tag: the X-Edge-Peer value FreeSWITCH sees on its calls.
	Name string `yaml:"name"`
	// Sources are CIDRs, PeerSourceRunner for the runner's own address as the edge sees it, PeerEndpointMock for the
	// mock backend's (a peer the mock plays that sends requests too), PeerEndpointTarget for the transfer target's (its
	// requests in a call it answered), or a name from the scenario's names (the Peer gets its DNS name).
	Sources []string `yaml:"sources"`
	// Match is the Peer's spec.match, which tells it apart from Peers sharing its sources.
	Match *PeerMatch `yaml:"match,omitempty"`
	// Destinations are the Peer's spec.destinations, in failover order: endpoints the runner serves. A call to
	// "peer+<name>+<user>" goes there, through FreeSWITCH (the bench's dialplan) and back out through Kamailio.
	Destinations []PeerDestination `yaml:"destinations,omitempty"`
	// Numbers, Hosts and Refer are the Peer's spec.numbers, spec.hosts and spec.refer, as the API takes them.
	Numbers map[string]any `yaml:"numbers,omitempty"`
	Hosts   map[string]any `yaml:"hosts,omitempty"`
	Refer   string         `yaml:"refer,omitempty"`
	// ReferAtEdge and CallerName are the Peer's spec.referAtEdge and spec.callerName.
	ReferAtEdge map[string]any `yaml:"referAtEdge,omitempty"`
	CallerName  string         `yaml:"callerName,omitempty"`
	// Auth is what the edge answers the Peer's digest challenges with: the runner keeps it in a Secret,
	// "<name>-auth", the Peer's spec.authSecretRef.
	Auth *PeerAuth `yaml:"auth,omitempty"`
	// MaxCalls and AllowedDestinations are the Peer's spec.maxCalls and spec.allowedDestinations (calls out).
	MaxCalls            *int           `yaml:"maxCalls,omitempty"`
	AllowedDestinations map[string]any `yaml:"allowedDestinations,omitempty"`
	// Transport, TLS and Media are the Peer's spec.transport, spec.tls and spec.media, as the API takes them.
	Transport string         `yaml:"transport,omitempty"`
	TLS       map[string]any `yaml:"tls,omitempty"`
	Media     map[string]any `yaml:"media,omitempty"`
}

// PeerAuth is a Peer's digest credentials. Realm, when set, is the only realm they answer.
type PeerAuth struct {
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	Realm    string `yaml:"realm,omitempty"`
}

// PeerDestination is one of a Peer's destinations: a SIP endpoint the runner serves for the scenario, which answers
// OPTIONS with 200, and an INVITE with 200 and an SDP offer of silence, and records the calls that reach it.
type PeerDestination struct {
	// Endpoint names it: a lower-case letter, a to z, on port PeerEndpointPort plus its place in the alphabet;
	// PeerEndpointMock, the mock backend, which then plays the peer (its routes' require and challenge);
	// PeerEndpointTarget, the runner's transfer target; or one of TLSEndpoints, that target over TLS.
	Endpoint string `yaml:"endpoint"`
	// HealthCheck is the destination's healthCheck: false, and Kamailio must never probe it.
	HealthCheck *bool `yaml:"healthCheck,omitempty"`
}

// PeerEndpointPort is where the runner serves peer endpoint a; b is on the next port, and so on.
const PeerEndpointPort = 5091

// PeerEndpointMock as a destination's endpoint is the mock backend's SIP address: the scenario must require mock.
const PeerEndpointMock = "mock"

// PeerEndpointTarget as a destination's endpoint is the runner's transfer target (its expect.target), for a
// transfer placed through Kamailio.
const PeerEndpointTarget = "target"

// The endpoints that are the runner's transfer target (its expect.target) as a TLS peer. PeerEndpointSRTP answers with
// SRTP, when it is offered keys; the rest have plain RTP alone. PeerEndpointTLSLegacy negotiates only AES256-SHA. The
// last four have certificates from the runner's own CA (RunnerCASecret): a good one, an expired one, one for another
// name, and a good one again, for a Peer that trusts a different CA. The scenario must require TLSCapability.
const (
	PeerEndpointSRTP         = "srtp"
	PeerEndpointTLS          = "tls"
	PeerEndpointTLSLegacy    = "tls-legacy"
	PeerEndpointTLSRunnerCA  = "tls-runner-ca"
	PeerEndpointTLSExpired   = "tls-expired"
	PeerEndpointTLSWrongName = "tls-wrong-name"
	PeerEndpointTLSUnknownCA = "tls-unknown-ca"
)

// TLSEndpoints are those endpoints' ports. Each has its own: Kamailio keeps one connection per address and port.
var TLSEndpoints = map[string]int{
	PeerEndpointSRTP: 5061, PeerEndpointTLS: 5062, PeerEndpointTLSLegacy: 5063, PeerEndpointTLSRunnerCA: 5064,
	PeerEndpointTLSExpired: 5065, PeerEndpointTLSWrongName: 5066, PeerEndpointTLSUnknownCA: 5067,
}

// RunnerCASecret as a Peer's tls.caSecretRef is a Secret the runner keeps its own CA in while the Peer exists.
const RunnerCASecret = "sipbench-runner-ca"

// TransportTLS is a call's transport to the edge's SIP over TLS.
const TransportTLS = "tls"

// TLSCapability is a runner with the edge's SIP over TLS to call, and a certificate of its own.
const TLSCapability = "tls"

// PeerAvailable is a Peer's Available condition message to wait for.
type PeerAvailable struct {
	Peer    string `yaml:"peer"`
	Message string `yaml:"message"`
	// TimeoutMs bounds the wait; 90 s by default (two missed probes, 10 s apart, then the operator's next look).
	TimeoutMs int `yaml:"timeoutMs,omitempty"`
}

// SIPRoute is a SIPRoute resource the scenario creates.
type SIPRoute struct {
	// Name is the route's; a rule is "<name>/<rule name or index>" in X-Edge-Route.
	Name string `yaml:"name"`
	// Rules are the route's spec.rules, as the API takes them. A backendRef named RouteBackendFleet is the run's
	// FreeswitchCluster.
	Rules []map[string]any `yaml:"rules"`
	// Expect are conditions the route must have, by type ("True" or "False"), on every KamailioCluster once loaded:
	// Accepted, ResolvedRefs, Conflicted.
	Expect map[string]string `yaml:"expect,omitempty"`
	// Secrets are credentials the runner keeps in Secrets of these names while the route exists, for its
	// backendRefs' authSecretRef.
	Secrets map[string]PeerAuth `yaml:"secrets,omitempty"`
}

// RouteBackendFleet as a SIPRoute backendRef's name is the run's FreeswitchCluster.
const RouteBackendFleet = "fleet"

// PeerMatch is a Peer's spec.match: exactly one of a header and called number prefixes.
type PeerMatch struct {
	Header        *PeerHeader `yaml:"header,omitempty" json:"header,omitempty"`
	CalledNumbers []string    `yaml:"calledNumbers,omitempty" json:"calledNumbers,omitempty"`
}

// PeerHeader is a header and its value.
type PeerHeader struct {
	Name  string `yaml:"name" json:"name"`
	Value string `yaml:"value" json:"value"`
}

// Name is a DNS name the runner serves for the scenario, from a Service in its namespace with no selector and
// endpoints the runner writes: the name's addresses are whatever the scenario says, and moveName changes them.
type Name struct {
	// Name is the Service's; the DNS name is <name>.<namespace>.svc.cluster.local.
	Name string `yaml:"name"`
	// Addresses are IPv4 addresses, or PeerSourceRunner for the runner's own.
	Addresses []string `yaml:"addresses"`
}

// requestToTag finds a To header with a tag in a raw message.
var requestToTag = regexp.MustCompile(`(?im)^(to|t)[ \t]*:.*;[ \t]*tag=`)

// PeerSourceRunner in a Peer's sources is the runner's own address, as the edge sees it (the received parameter
// Kamailio puts on the Via of its answer to an OPTIONS).
const PeerSourceRunner = "runner"

// MetricCheck is one counter checked through the metrics backend: its value must rise by at least Increase from
// before the scenario to after it.
type MetricCheck struct {
	// Query is PromQL giving one number, such as sum(kamailio_rejected_requests_total{reason="uri_scheme"}). No
	// result counts as 0, so a series that first appears during the scenario counts from zero.
	Query string `yaml:"query"`
	// Increase is the least the value must rise by. The runner waits for the baseline to settle before the
	// scenario and for the rise after it, so a scenario run just before can't count toward it.
	Increase float64 `yaml:"increase"`
}

// Backend configures the mock backend for a scenario.
type Backend struct {
	Routes map[string]Route `yaml:"routes"`
}

// Route is a mock backend route: a script, and optionally how the route behaves as a peer.
type Route = mock.Route

// At values: where a call or raw message is sent.
const (
	AtEdge = "edge"
	// AtMock sends it straight to the mock backend, with no edge between: the scenario checks the mock itself,
	// such as a peer mock's behaviour. The scenario must require mock.
	AtMock = "mock"
	// AtNode sends a raw message straight to an Active FreeSWITCH member's own address (port 5060 unless the raw
	// message sets one), past Kamailio, as anything else in the cluster could: what the node takes from a source
	// that isn't Kamailio. Raw messages only; the scenario must require fleet.
	AtNode = "node"
	// AtBackend places a call into an Active FreeSWITCH member's backend profile (BackendPort), as one of the fleet's
	// backends does: a call out through the edge (docs/outbound.md). Calls only; the scenario must require fleet,
	// and the runner must be one of the fleet's spec.backends.
	AtBackend = "backend"
)

// BackendPort is the FreeSWITCH backend profile's SIP port, where backends place their calls out.
const BackendPort = 5080

// Target configures the runner's transfer target.
type Target struct {
	Steps    []script.Step `yaml:"steps"`
	DetectHz []float64     `yaml:"detectHz,omitempty"`
	// Routes are scripts for some called users, instead of Steps.
	Routes map[string][]script.Step `yaml:"routes,omitempty"`
}

// Options is an OPTIONS check.
type Options struct {
	ExpectStatus int `yaml:"expectStatus"`
}

// Call is one call the runner places, as a far end would.
type Call struct {
	ID string `yaml:"id"`
	// To is the user dialled at the edge.
	To string `yaml:"to"`
	// At is where the call is placed: edge (default), mock (AtMock) or backend (AtBackend).
	At string `yaml:"at,omitempty"`
	// Transport is how the call reaches the edge: tls, or UDP when unset. For tls the scenario must require TLSCapability.
	Transport string `yaml:"transport,omitempty"`
	// SRTP has the caller offer RTP/SAVP with keys, and nothing else. Only with transport: tls.
	SRTP bool `yaml:"srtp,omitempty"`
	// LegacyCipher has the caller offer TLS 1.2 with AES256-SHA, and nothing else. Only with transport: tls.
	LegacyCipher bool `yaml:"legacyCipher,omitempty"`
	// KeepaliveMs sends the edge an OPTIONS this often on the call's connection, as peers do. One with no answer
	// within 5 s closes the connection, and the next opens another. Only with transport: tls.
	KeepaliveMs int `yaml:"keepaliveMs,omitempty"`
	// Auth answers a 401 or 407 with digest credentials.
	Auth *Auth `yaml:"auth,omitempty"`
	// From is the calling user, or user@host to name the From host too (default: the host called). Default
	// "sipbench".
	From string `yaml:"from,omitempty"`
	// FromName is the From's display name.
	FromName string `yaml:"fromName,omitempty"`
	// Member is which of the fleet's Active members a call at: backend goes to: 1 (the default) or the next.
	Member int `yaml:"member,omitempty"`
	// Replaces puts a Replaces header on the INVITE, naming the dialog of another of the scenario's calls once that
	// is answered, so this one takes its place.
	Replaces string `yaml:"replaces,omitempty"`
	// Domain is the host the Request-URI and To name, as a peer's termination hostname; the call is still sent to
	// At's address. Default: that address.
	Domain string `yaml:"domain,omitempty"`
	// StartMs delays this call from the start of the scenario, so calls can overlap; with StartAfter, from the
	// end of that action.
	StartMs int `yaml:"startMs,omitempty"`
	// StartAfter holds the call until the named action has finished.
	StartAfter string `yaml:"startAfter,omitempty"`
	// Codecs offered, in order: pcmu, pcma, g722 (g722 needs runner support; scenarios using it should
	// require codec:g722). Default pcmu then pcma. telephone-event is always offered.
	Codecs  []string          `yaml:"codecs,omitempty"`
	Headers map[string]string `yaml:"headers,omitempty"`
	// CancelAfterMs sends CANCEL if the call isn't answered within this time.
	CancelAfterMs int `yaml:"cancelAfterMs,omitempty"`
	// Steps run after the call is answered: tone, speech, digits, wait, echo, refer, hangup.
	Steps []script.Step `yaml:"steps,omitempty"`
	// DetectHz are the frequencies the caller listens for. Default: every frequency named in expectations,
	// plus the bench's standard tones.
	DetectHz []float64 `yaml:"detectHz,omitempty"`
	// MaxDurationMs hangs the call up if it is still up this long after answer. Default 30000.
	MaxDurationMs int `yaml:"maxDurationMs,omitempty"`
	// Repeat places the call several times, as calls <id>-1 ... <id>-<count>, each checked against Expect.
	Repeat *Repeat `yaml:"repeat,omitempty"`
	Expect Expect  `yaml:"expect"`

	// Group is the id of the call this one repeats (Repeat), or "".
	Group string `yaml:"-"`
}

// Auth is the credentials a call answers a digest challenge with.
type Auth struct {
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

// Repeat is how often a call is placed.
type Repeat struct {
	Count int `yaml:"count"`
	// EveryMs starts each copy this long after the one before (they may overlap). Default 0: all at once.
	EveryMs int `yaml:"everyMs,omitempty"`
	// SetupP95Ms bounds the 95th percentile of the copies' setup times (INVITE sent to final response).
	SetupP95Ms int `yaml:"setupP95Ms,omitempty"`
}

// Bounds is a range a measurement must fall in; either end may be left open.
type Bounds struct {
	Min *float64 `yaml:"min,omitempty"`
	Max *float64 `yaml:"max,omitempty"`
}

// Holds reports whether v is within the bounds.
func (b *Bounds) Holds(v float64) bool {
	return (b.Min == nil || v >= *b.Min) && (b.Max == nil || v <= *b.Max)
}

func (b *Bounds) String() string {
	lo, hi := "", ""
	if b.Min != nil {
		lo = fmt.Sprint(*b.Min)
	}
	if b.Max != nil {
		hi = fmt.Sprint(*b.Max)
	}
	return "[" + lo + ", " + hi + "]"
}

func (b *Bounds) validate(name string) error {
	if b == nil {
		return nil
	}
	if b.Min == nil && b.Max == nil {
		return fmt.Errorf("%s needs min or max", name)
	}
	if b.Min != nil && b.Max != nil && *b.Min > *b.Max {
		return fmt.Errorf("%s: min is above max", name)
	}
	return nil
}

// SIPExpect is a check on the SIP messages that crossed the runner's socket for a call, as its trace recorded
// them: what was on the wire, including copies the scenario's impairments then dropped.
type SIPExpect struct {
	// In names a message the edge sent, Out one the runner sent: a method ("BYE") or a response code with the
	// method it answers ("200 INVITE").
	In  string `yaml:"in,omitempty"`
	Out string `yaml:"out,omitempty"`
	// Min and Max bound how many copies crossed.
	Min *int `yaml:"min,omitempty"`
	Max *int `yaml:"max,omitempty"`
	// FirstMs bounds when the first copy crossed, in ms after the call's first INVITE was sent.
	FirstMs *Bounds `yaml:"firstMs,omitempty"`
	// DeliveredWithinMs: the first copy that got through (wasn't dropped) crossed no later than this after the
	// first copy.
	DeliveredWithinMs int `yaml:"deliveredWithinMs,omitempty"`
	// OneToTag: every copy carries the same To tag.
	OneToTag bool `yaml:"oneToTag,omitempty"`
}

// Message returns the direction (netem.DirIn or DirOut) and the message named.
func (e SIPExpect) Message() (string, string) {
	if e.In != "" {
		return netem.DirIn, e.In
	}
	return netem.DirOut, e.Out
}

// Expect is what must be true of a call afterwards.
type Expect struct {
	// Status is the final response code to the INVITE: 200, 486, 487 (cancelled), 503...
	Status int `yaml:"status"`
	// TLSRefused is instead of a status: the edge refuses the TLS handshake, so there is no INVITE.
	TLSRefused bool `yaml:"tlsRefused,omitempty"`
	// ReferStatus is the response to the REFER the caller sent (a refer step): 202, or the far end's refusal.
	ReferStatus int `yaml:"referStatus,omitempty"`
	// ReferNotify and ReferNotifyMs check the final NOTIFY that REFER got: its status, and how long after the REFER.
	ReferNotify   int     `yaml:"referNotify,omitempty"`
	ReferNotifyMs *Bounds `yaml:"referNotifyMs,omitempty"`
	// Destination is the peer endpoint the call reached (Peer destinations), and no other.
	Destination string `yaml:"destination,omitempty"`
	// ResponseHeaders must be on the final response: X- headers, and Reason. An empty value means present with any
	// value.
	ResponseHeaders map[string]string `yaml:"responseHeaders,omitempty"`
	TonesHeard      []float64         `yaml:"tonesHeard,omitempty"`
	TonesNotHeard   []float64         `yaml:"tonesNotHeard,omitempty"`
	// MaxAudioGapMs bounds how long any tone in tonesHeard may go missing once it has started, up to the call's
	// end (a tone that stops arriving for good is missing from then on): with a far end playing it throughout,
	// "two-way audio throughout" rather than "some audio at some point".
	MaxAudioGapMs int `yaml:"maxAudioGapMs,omitempty"`
	// Digits received from the far side, in order.
	Digits *string `yaml:"digits,omitempty"`
	// EndedBy is "remote" (the edge hung up) or "local" (the runner did).
	EndedBy string `yaml:"endedBy,omitempty"`
	// Codec negotiated with the edge: PCMU or PCMA.
	Codec string `yaml:"codec,omitempty"`
	// Answer is the audio sections of the edge's answer: each one's RTP profile, with "+keys" when it has SRTP keys
	// ("RTP/SAVP+keys", "RTP/AVP").
	Answer string `yaml:"answer,omitempty"`
	// MediaAddress is the address the edge's answer (the 200's SDP) must give for media: c= in the audio section,
	// else the session's. An IP address, or MediaAddressFleet.
	MediaAddress string `yaml:"mediaAddress,omitempty"`
	// Published checks the edge against the addresses its KamailioCluster publishes for peers to allow-list: the
	// answer came from one of status.signalingAddresses, and its media address and the RTP the caller received are
	// among the fleet's status.media addresses. The scenario must require fleet and proxy.
	Published bool `yaml:"published,omitempty"`
	// Backend checks what the mock backend recorded for this call.
	Backend *EndExpect `yaml:"backend,omitempty"`
	// Target checks what the transfer target recorded for this call.
	Target *EndExpect `yaml:"target,omitempty"`
	// LiveKit checks what the stand-in LiveKit agent saw of this call in its room; the scenario must require
	// LiveKitCapability.
	LiveKit *LiveKitExpect `yaml:"livekit,omitempty"`

	// MinToneCoverage: each tone in tonesHeard was detected in at least this share (0-1) of the 20 ms frames
	// between its first and last detection.
	MinToneCoverage float64 `yaml:"minToneCoverage,omitempty"`
	// RTPLossPct bounds the share of RTP packets lost on the way to the caller, by sequence number.
	RTPLossPct *Bounds `yaml:"rtpLossPct,omitempty"`
	// MaxSetupMs bounds the time from sending the INVITE to the final response.
	MaxSetupMs int `yaml:"maxSetupMs,omitempty"`
	// EchoMs bounds, for each tone the caller both played and heard (the far side echoing it), the time from
	// starting to play it to first hearing it.
	EchoMs *Bounds `yaml:"echoMs,omitempty"`
	// DurationMs bounds how long the call was up, from answer to its end.
	DurationMs *Bounds `yaml:"durationMs,omitempty"`
	// SIP checks the messages that crossed the runner's socket for this call.
	SIP []SIPExpect `yaml:"sip,omitempty"`
	// CallTrace checks the trace the call tracer made of this call from HEP copies of those messages; the scenario
	// must require CallTraceCapability and sip-trace.
	CallTrace *CallTraceExpect `yaml:"callTrace,omitempty"`
	// CDR checks the call detail record the call tracer wrote for this call, from HEP copies of those messages;
	// the scenario must require CDRCapability and sip-trace.
	CDR *CDRExpect `yaml:"cdr,omitempty"`
	// AudioBack bounds when the call's audio came back, both ways, after the outage a failover recovered it from:
	// when each tone in tonesHeard, at the caller and at the backend, came back after its longest gap. The scenario
	// must wait for a failover (waitFailover), and for afterDarkMs take a node dark (blackoutNodeOf); the last of each
	// counts.
	AudioBack *AudioBack `yaml:"audioBack,omitempty"`
}

// AudioBack is Expect.AudioBack's bounds, each in milliseconds; zero means unchecked.
type AudioBack struct {
	// AfterFailoverMs bounds the time from the operator starting the failover (its record's startedAt) to the audio
	// being back.
	AfterFailoverMs int `yaml:"afterFailoverMs,omitempty"`
	// AfterDarkMs bounds the time from the node going dark to the audio being back.
	AfterDarkMs int `yaml:"afterDarkMs,omitempty"`
}

// MediaAddressFleet as an expected media address means the external address of one of the fleet's pods, as the
// operator recorded it when the check runs: the scenario must require fleet.
const MediaAddressFleet = "fleet"

// EndExpect is what the backend or a transfer target must have seen of a call.
type EndExpect struct {
	// Calls is how many legs reached this end for the call. Default 1; 0 means none must have.
	Calls *int `yaml:"calls,omitempty"`
	// Headers that must have arrived. An empty value means present with any value.
	Headers map[string]string `yaml:"headers,omitempty"`
	// NoHeaders must not have arrived: an X-Edge-* header a peer forged, which the edge removes.
	NoHeaders []string `yaml:"noHeaders,omitempty"`
	// From is the calling user this end must have seen in the From (a peer's number format).
	From string `yaml:"from,omitempty"`
	// FromName is the display name in that From; "" that it had none.
	FromName      *string   `yaml:"fromName,omitempty"`
	TonesHeard    []float64 `yaml:"tonesHeard,omitempty"`
	TonesNotHeard []float64 `yaml:"tonesNotHeard,omitempty"`
	// MaxAudioGapMs bounds how long any tone in tonesHeard may go missing at this end (see Expect).
	MaxAudioGapMs int     `yaml:"maxAudioGapMs,omitempty"`
	Digits        *string `yaml:"digits,omitempty"`
	Codec         string  `yaml:"codec,omitempty"`
	// Offer is the audio sections this end must have been offered, as Expect.Answer.
	Offer    string `yaml:"offer,omitempty"`
	Answered *bool  `yaml:"answered,omitempty"`
	// Challenged is how many digest challenges this end sent the call before it got through (a peer mock's).
	Challenged *int   `yaml:"challenged,omitempty"`
	EndedBy    string `yaml:"endedBy,omitempty"`
	// ReferAccepted checks the REFER this end sent was accepted (202).
	ReferAccepted *bool `yaml:"referAccepted,omitempty"`
	// ReferNotify and ReferNotifyMs check the final NOTIFY that REFER got (see Expect).
	ReferNotify   int     `yaml:"referNotify,omitempty"`
	ReferNotifyMs *Bounds `yaml:"referNotifyMs,omitempty"`
	// ReferReceived checks the REFER this end received, as a peer it was passed to.
	ReferReceived *ReferExpect `yaml:"referReceived,omitempty"`
	// OtherNodeThan names another call: this end must have received this call from a different edge node (INVITE
	// source address) than that one. Backend only.
	OtherNodeThan string `yaml:"otherNodeThan,omitempty"`
	// Infos checks the INFO requests this end received mid-call, keypad tones aside: each entry counts those it
	// matches.
	Infos []InfoExpect `yaml:"infos,omitempty"`
}

// ReferExpect is what the one REFER an end received must say, or with None that it received none.
type ReferExpect struct {
	None bool `yaml:"none,omitempty"`
	// To and By are what the Refer-To and Referred-By must contain.
	To string `yaml:"to,omitempty"`
	By string `yaml:"by,omitempty"`
	// Headers that must have arrived on it.
	Headers map[string]string `yaml:"headers,omitempty"`
}

// InfoExpect matches INFO requests an end received, by content type and JSON body fields, and bounds how many
// match.
type InfoExpect struct {
	// ContentType must equal the INFO's, ignoring case. Empty matches any.
	ContentType string `yaml:"contentType,omitempty"`
	// Fields must each be in the INFO's body, a JSON object, with this value (compared as text: "0.5", "true").
	Fields map[string]string `yaml:"fields,omitempty"`
	// Min is the fewest that must match: default 1, or 0 when max is set.
	Min *int `yaml:"min,omitempty"`
	// Max is the most that may match. 0 means none may.
	Max *int `yaml:"max,omitempty"`
}

// Bounds returns the fewest and most INFOs that may match (most -1: no limit).
func (x InfoExpect) Bounds() (lo, hi int) {
	lo, hi = 1, -1
	if x.Max != nil {
		lo, hi = 0, *x.Max
	}
	if x.Min != nil {
		lo = *x.Min
	}
	return lo, hi
}

// String describes what x matches, for messages.
func (x InfoExpect) String() string {
	ct := x.ContentType
	if ct == "" {
		ct = "any type"
	}
	keys := slices.Sorted(maps.Keys(x.Fields))
	fields := make([]string, 0, len(keys))
	for _, k := range keys {
		fields = append(fields, k+"="+x.Fields[k])
	}
	if len(fields) == 0 {
		return "INFO (" + ct + ")"
	}
	return "INFO (" + ct + ") with " + strings.Join(fields, " ")
}

// Raw is one hand-written message sent to the edge, and what must come back.
type Raw struct {
	ID string `yaml:"id"`
	// Transport is udp (default) or tcp.
	Transport string `yaml:"transport,omitempty"`
	// At is where the message is sent: edge (default), mock (AtMock) or node (AtNode); {{edge}} is then that
	// address.
	At string `yaml:"at,omitempty"`
	// Port sends the message to this port on At's host instead of its own: another profile of a FreeSWITCH node,
	// say. {{edge}} names the same address.
	Port int `yaml:"port,omitempty"`
	// From is where the message comes from: the runner (default), or RawFromNodePod, a pod the runner starts on the
	// node of the Active member it sends to (at: node), on the pod network: a pod that isn't a backend, on a node
	// with none. Over UDP, with expect.status only; it needs the runner's image (its blackout image).
	From string `yaml:"from,omitempty"`
	// Message is the message as sent, after placeholders are filled in: {{edge}} (the edge's host:port as the
	// runner reaches it), {{local}} / {{localHost}} / {{localPort}} (the runner's end of the connection),
	// {{transport}} (UDP or TCP, for Via), {{branch}} (a fresh z9hG4bK branch), {{callId}}, {{tag}}, {{bench}}
	// (an X-Sipbench-Call value, so the mock files the call under this exchange), {{target}} (the runner's transfer
	// target, at {{localHost}}) and {{len}} (the body's length).
	// Line ends become CRLF unless keepLineEnds is set.
	Message      string `yaml:"message"`
	KeepLineEnds bool   `yaml:"keepLineEnds,omitempty"`
	// WaitMs is how long to wait for a final response, or for nothing to come (default 3000). Over UDP the
	// message is resent after 500 ms, 1 s and 2 s while nothing has come back.
	WaitMs int `yaml:"waitMs,omitempty"`
	// HangupAfterMs: an INVITE answered 2xx is acknowledged, then hung up with BYE this much later (default 500).
	HangupAfterMs int       `yaml:"hangupAfterMs,omitempty"`
	Expect        RawExpect `yaml:"expect"`
}

// RawFromNodePod as a raw message's from sends it from a pod on the node it goes to.
const RawFromNodePod = "node-pod"

// RawExpect is what must come back for a raw message. Give status, noResponse, or closed.
type RawExpect struct {
	// Status is the final response's code.
	Status int `yaml:"status,omitempty"`
	// NoResponse: nothing at all may come back within waitMs.
	NoResponse bool `yaml:"noResponse,omitempty"`
	// Closed: the edge closes the TCP connection within waitMs (after any response).
	Closed bool `yaml:"closed,omitempty"`
	// Provisional codes that must all arrive before the final response.
	Provisional []int `yaml:"provisional,omitempty"`
	// WithinMs bounds when the first response may arrive, from sending.
	WithinMs int `yaml:"withinMs,omitempty"`
	// Headers must be on the final response; an empty value means present with any value, otherwise the value
	// must contain it (case-insensitively).
	Headers map[string]string `yaml:"headers,omitempty"`
	// Copied names headers the first response must carry exactly as the request did (Via, From, To...).
	Copied []string `yaml:"copied,omitempty"`
	// KamailioReply: the final response is one Kamailio made itself, not one it relayed. Its To-tag has the form
	// Kamailio's sl and tm modules give their own replies (32 hex digits, "." or "-", hex), where a node's is
	// random. (Server can't tell: the edge sets Server: edge on every reply.) Not for a request that already has a
	// To-tag, which the reply keeps.
	KamailioReply bool `yaml:"kamailioReply,omitempty"`
	// Backend checks what the mock recorded under {{bench}}: calls: 0 for a message that must go no further.
	Backend *EndExpect `yaml:"backend,omitempty"`
}

// Action is one step of a scenario's timeline. It waits for its triggers, in the order listed (afterAnswered,
// afterEnded, afterMs), then does exactly one thing. Actions on the fleet need the "fleet" capability; the fleet is
// the FreeswitchCluster the runner was pointed at.
type Action struct {
	// Name lets calls start after this action (Call.StartAfter).
	Name string `yaml:"name,omitempty"`
	// AfterAnswered waits until the named call is answered.
	AfterAnswered string `yaml:"afterAnswered,omitempty"`
	// AfterEnded waits until the named call has ended.
	AfterEnded string `yaml:"afterEnded,omitempty"`
	// AfterMs waits this long (after the other triggers, or after the previous action).
	AfterMs int `yaml:"afterMs,omitempty"`

	// DrainNodeOf drains the edge node that carries the named call, as kubectl drain would: it cordons the node
	// and evicts the call's FreeSWITCH pod. The node is uncordoned when the scenario ends, if Uncordon hasn't.
	DrainNodeOf string `yaml:"drainNodeOf,omitempty"`
	// Uncordon uncordons every node this scenario cordoned.
	Uncordon *Empty `yaml:"uncordon,omitempty"`
	// RollFleet changes the fleet's pod template (an environment variable), so the operator rolls every pod.
	RollFleet *Empty `yaml:"rollFleet,omitempty"`
	// BreakConfig edits a ConfigMap the fleet reads. It is put back when the scenario ends, if RestoreConfig
	// hasn't.
	BreakConfig *BreakConfig `yaml:"breakConfig,omitempty"`
	// RestoreConfig puts back every ConfigMap BreakConfig edited.
	RestoreConfig *Empty `yaml:"restoreConfig,omitempty"`
	// WaitMember waits until the pod that carries a call is in a given state.
	WaitMember *WaitMember `yaml:"waitMember,omitempty"`
	// WaitFleetCurrent waits until every pod runs the latest template and takes calls, and every KamailioCluster
	// dispatching to the fleet holds a list of all of them.
	WaitFleetCurrent *Wait `yaml:"waitFleetCurrent,omitempty"`
	// ExpectRollStuck waits for a roll to replace its first pod, then checks it goes no further: no second pod
	// is replaced and the rest of the fleet keeps taking calls.
	ExpectRollStuck *RollStuck `yaml:"expectRollStuck,omitempty"`
	// BlackoutNodeOf takes the edge node that carries a call off the network, as if it had lost power: nothing
	// in or out, ARP included, while its processes keep running. It needs the "node-blackout" capability. The
	// action ends once the node is dark; the node comes back on its own after ForMs, and the scenario doesn't end
	// before it has.
	BlackoutNodeOf *Blackout `yaml:"blackoutNodeOf,omitempty"`
	// BlackoutProxy takes dark, as BlackoutNodeOf does an edge node, the node of the Kamailio that holds the edge's
	// address: the active, with a standby waiting to take the address over. It needs the "node-blackout" and
	// "proxy-standby" capabilities.
	BlackoutProxy *ProxyBlackout `yaml:"blackoutProxy,omitempty"`
	// WaitProxyTakeover waits until a Kamailio pod other than the one blackoutProxy took dark holds the edge's
	// address and is ready: the standby took over. Its timeout bounds the takeover, counted from the action's start.
	WaitProxyTakeover *Wait `yaml:"waitProxyTakeover,omitempty"`
	// WaitNode waits until the node that carries a call is Ready or NotReady, as Kubernetes reports it.
	WaitNode *WaitNode `yaml:"waitNode,omitempty"`
	// WaitFailover waits until the operator has failed over the pod that carried a call: a pod of the same name
	// takes calls again on another node. A scenario that took a node dark unfences it (removes the operator's
	// sip.instruments.com/fenced taint and label) when it ends, so the next scenario finds the spare.
	WaitFailover *WaitFailoverOf `yaml:"waitFailover,omitempty"`
	// Hangup ends the named call from the runner's side.
	Hangup string `yaml:"hangup,omitempty"`
	// RemovePeers deletes the scenario's Peers and waits until every Kamailio has loaded the change, with no restart
	// and no roll.
	RemovePeers *Empty `yaml:"removePeers,omitempty"`
	// MoveName gives one of the scenario's names new addresses, then waits until every Kamailio has loaded a
	// permissions table that follows it (each Peer naming it, with the new addresses and none of the old), with no
	// restart and no roll.
	MoveName *Name `yaml:"moveName,omitempty"`
	// DownDestination makes a peer endpoint stop answering anything, as a peer address that has gone dark.
	DownDestination string `yaml:"downDestination,omitempty"`
	// WaitPeerAvailable waits until a Peer's Available condition has the message on every KamailioCluster.
	WaitPeerAvailable *PeerAvailable `yaml:"waitPeerAvailable,omitempty"`
	// CrashFreeswitchOf crashes FreeSWITCH in the pod that carries the named call (fsctl crash), as a fault would:
	// no drain, and its calls left in the shared recovery table. The action ends once the kubelet has restarted
	// the container and it is ready again, on the same node with the same address.
	CrashFreeswitchOf string `yaml:"crashFreeswitchOf,omitempty"`
	// ExpectRecovered checks the recovery on start (the FreeswitchCluster's spec.recovery) in the pod that carries
	// the named call, once it has run: it must have taken over exactly that pod's calls (two legs each) among the
	// scenario's calls that are up, none of another node's.
	ExpectRecovered string `yaml:"expectRecovered,omitempty"`
	// MoveFreeswitchOf moves the pod that carries the named call to a spare edge node, as a lost node's would be:
	// it cordons the call's node, deletes the pod (its drain holds FreeSWITCH, and the kubelet restarts nothing in a
	// pod shutting down, so nothing recovers the calls in place), crashes FreeSWITCH under the drain (the calls left
	// in the recovery table) and deletes the pod at once. The action ends once the replacement is up on another node, and fails unless it
	// holds the same external address. It needs the "spare-node" and "call-recovery" capabilities.
	MoveFreeswitchOf string `yaml:"moveFreeswitchOf,omitempty"`
	// FailOverOf asks the operator to fail over the member that carries the named call, as a person would: it
	// annotates the pod sip.instruments.com/fail-over=true, and ends there (waitFailover waits for the replacement).
	// The operator fences the node; the runner unfences it when the scenario ends. It needs the "spare-node"
	// capability.
	FailOverOf string `yaml:"failOverOf,omitempty"`
	// SuspendRule sets the kill switch (spec.rules[].suspended) of a rule of one of the scenario's routes, as a
	// person would: the route is updated, and the action ends there.
	SuspendRule *SuspendRule `yaml:"suspendRule,omitempty"`
	// KillAppOf kills, with no grace, the replica of the bench's IVR application (mockivr) that answered the named
	// call's first request. It fails unless another replica is ready to answer the rest. It needs the "ivr" capability.
	KillAppOf string `yaml:"killAppOf,omitempty"`
	// RenewCertificate has cert-manager renew the edge's certificate now, as cmctl renew does, and waits until a new
	// connection to the edge gets the new one, with no Kamailio restart or roll. It needs TLSCapability, and an edge
	// whose certificate the operator gets from cert-manager.
	RenewCertificate *Wait `yaml:"renewCertificate,omitempty"`
	// ExpectAppElsewhere checks that another replica than the one killAppOf killed answered a later request of the
	// named call, one that moved it on (not the last, sent when the call has ended).
	ExpectAppElsewhere string `yaml:"expectAppElsewhere,omitempty"`
}

// SuspendRule names a rule, by its name, and whether it is to be suspended.
type SuspendRule struct {
	Route     string `yaml:"route"`
	Rule      string `yaml:"rule"`
	Suspended bool   `yaml:"suspended"`
}

// SpareNodeCapability is what a run must provide for MoveFreeswitchOf: an edge node the fleet doesn't use, which
// a moved pod can go to.
const SpareNodeCapability = "spare-node"

// CallRecoveryCapability is what a run must provide for CrashFreeswitchOf, ExpectRecovered and MoveFreeswitchOf: a
// fleet that keeps its calls in a shared recovery table (TRACK_CALLS and CORE_DB_DSN in its env) and recovers them
// each time FreeSWITCH starts (spec.recovery). Without it a crash only drops the node's calls. The runner offers it
// when the fleet's spec says so.
const CallRecoveryCapability = "call-recovery"

// LiveKitCapability is what a run must provide for expect.livekit: the edge sends calls to lk numbers to LiveKit
// SIP, which takes them into the room of the bench's stand-in agent (cmd/lkagent), and the runner can ask the agent
// what it saw (-lkagent).
const LiveKitCapability = "livekit"

// IVRCapability is the capability of a run whose fleet hands calls to the bench's IVR application, mockivr
// (docs/ivr.md).
const IVRCapability = "ivr"

// CallTraceCapability is what a run must provide for expect.callTrace: a call tracer (cmd/call-tracer) the runner
// sends HEP copies of each call's SIP to, and which exports its spans to the runner (-call-tracer).
const CallTraceCapability = "call-trace"

// CallTraceExpect is what the call tracer's trace of a call must say, as its call span and INVITE spans give it.
type CallTraceExpect struct {
	// Outcome is the call span's call.outcome: answered, refused, cancelled or no_answer.
	Outcome string `yaml:"outcome"`
	// Failed: the call span is marked an error. Unset means it must not be.
	Failed bool `yaml:"failed,omitempty"`
	// AckMissing: the call span carries call.ack_missing (its answer never ACKed, and the answering side hung up).
	AckMissing bool `yaml:"ackMissing,omitempty"`
	// Invites is how many INVITE spans the trace has (0: unchecked): with a challenge, the challenged INVITE and
	// the retry, in one trace.
	Invites int `yaml:"invites,omitempty"`
}

// CDRCapability is what a run must provide for expect.cdr: the call tracer of CallTraceCapability writing its call
// detail records to a PostgreSQL the runner reads (-cdr-dsn), with -cdr-conversation-header=X-Conversation-ID. The
// runner puts a conversation id on each such call's INVITE and looks the record up by it, as a backend would.
const CDRCapability = "cdr"

// EdgeCaptureCapability is what a run must provide for expect.cdr on a call through the edge: Kamailio and the
// FreeSWITCH fleet send HEP copies of their SIP, the backend legs included, to a call tracer writing to the same
// PostgreSQL as CDRCapability's (on kind, deploy/kind/call-tracer.yaml). That record has every hop, so it shows
// failovers, the node and the backend leg; the runner sends no copies of such a call itself. A call at the mock
// still gets its record from the runner's copies.
const EdgeCaptureCapability = "edge-capture"

// CDRExpect is what a call's detail record (docs/cdr.md) must say.
type CDRExpect struct {
	// Outcome: answered, busy, no_answer, cancelled, refused or failed.
	Outcome string `yaml:"outcome"`
	// Hangup: caller, callee, or empty, which it must be.
	Hangup string `yaml:"hangup,omitempty"`
	// SIPStatus is the final status of the caller's INVITE (0: unchecked).
	SIPStatus int `yaml:"sipStatus,omitempty"`
	// Legs are each leg's final status, in order (empty: unchecked).
	Legs []int `yaml:"legs,omitempty"`
	// Incomplete: the record says complete false. Unset means it must say true.
	Incomplete bool `yaml:"incomplete,omitempty"`
	// Talked: the record has a talk time; unset, it must not.
	Talked bool `yaml:"talked,omitempty"`
	// MinSetupMs bounds the record's setup time from below (a failover's wait, say).
	MinSetupMs int `yaml:"minSetupMs,omitempty"`
	// Failovers is how many nodes the edge tried before the last one (unset: unchecked).
	Failovers *int `yaml:"failovers,omitempty"`
	// Transfers are the record's transfers, in order (empty: unchecked).
	Transfers []CDRTransfer `yaml:"transfers,omitempty"`
}

// CDRTransfer is one of a record's transfers; every field must be as given.
type CDRTransfer struct {
	Mode      string `yaml:"mode" json:"mode"`
	Kind      string `yaml:"kind" json:"kind"`
	Target    string `yaml:"target" json:"target"`
	Peer      string `yaml:"peer,omitempty" json:"peer"`
	Outcome   string `yaml:"outcome" json:"outcome"`
	SIPStatus int    `yaml:"sipStatus" json:"sip_status"`
	Fallback  bool   `yaml:"fallback,omitempty" json:"fallback"`
}

// LiveKitExpect checks what the stand-in LiveKit agent saw of a call: the participant LiveKit SIP brought into its
// room for the call, and the data packets that participant sent.
type LiveKitExpect struct {
	// Joined is whether a participant for the call joined the room (default true). With false nothing else is
	// checked.
	Joined *bool `yaml:"joined,omitempty"`
	// Attributes must each be the participant's, with this value: LiveKit SIP's own (sip.callID, sip.trunkPhoneNumber
	// and so on) and those the agent's trunk maps from the call's headers (sipbench.bargeIn, from X-Barge-In-VAD).
	Attributes map[string]string `yaml:"attributes,omitempty"`
	// Data checks the data packets the participant sent: each entry counts those it matches.
	Data []DataExpect `yaml:"data,omitempty"`
}

// WantJoined is whether a participant for the call must have joined.
func (x LiveKitExpect) WantJoined() bool { return x.Joined == nil || *x.Joined }

// DataExpect matches data packets a call's participant sent to the room, by topic and JSON payload fields, and
// bounds how many match.
type DataExpect struct {
	// Topic must equal the packet's. Empty matches any.
	Topic string `yaml:"topic,omitempty"`
	// Fields must each be in the packet's payload, a JSON object, with this value (compared as text).
	Fields map[string]string `yaml:"fields,omitempty"`
	// Min is the fewest that must match: default 1, or 0 when max is set.
	Min *int `yaml:"min,omitempty"`
	// Max is the most that may match. 0 means none may.
	Max *int `yaml:"max,omitempty"`
}

// Bounds returns the fewest and most packets that may match (most -1: no limit).
func (x DataExpect) Bounds() (lo, hi int) { return InfoExpect{Min: x.Min, Max: x.Max}.Bounds() }

// String describes what x matches, for messages.
func (x DataExpect) String() string {
	topic := x.Topic
	if topic == "" {
		topic = "any topic"
	}
	fields := make([]string, 0, len(x.Fields))
	for _, k := range slices.Sorted(maps.Keys(x.Fields)) {
		fields = append(fields, k+"="+x.Fields[k])
	}
	if len(fields) == 0 {
		return "data packet (" + topic + ")"
	}
	return "data packet (" + topic + ") with " + strings.Join(fields, " ")
}

// BlackoutCapability is what a run must provide for BlackoutNodeOf: it can start a privileged pod on an edge
// node (see k8s/runner-rbac.yaml) from an image with sipbench in it.
const BlackoutCapability = "node-blackout"

// ProxyStandbyCapability is what a run must provide for BlackoutProxy and WaitProxyTakeover: the edge's address is
// a KamailioCluster's one pool address, held by an active Kamailio with a standby waiting for it.
const ProxyStandbyCapability = "proxy-standby"

// ProxyBlackout is BlackoutProxy's settings: how long the active Kamailio's node stays dark.
type ProxyBlackout struct {
	ForMs int `yaml:"forMs"`
}

// MaxBlackoutMs bounds a blackout: a node left dark can't be reached to bring it back.
const MaxBlackoutMs = 10 * 60 * 1000

// Blackout is BlackoutNodeOf's settings: the call whose node goes dark, and for how long.
type Blackout struct {
	Of    string `yaml:"of"`
	ForMs int    `yaml:"forMs"`
}

// WaitFailoverOf is WaitFailover's settings: the call whose pod must come back on another node.
type WaitFailoverOf struct {
	Of        string `yaml:"of"`
	TimeoutMs int    `yaml:"timeoutMs,omitempty"`
}

// WaitNode waits for the node that carries call Of to be State: Ready or NotReady.
type WaitNode struct {
	Of        string `yaml:"of"`
	State     string `yaml:"state"`
	TimeoutMs int    `yaml:"timeoutMs,omitempty"`
}

// Empty is an action with no settings: write it as {}.
type Empty struct{}

// BreakConfig replaces text in one key of a ConfigMap: the first occurrence of Replace (literal text), or the
// first match of Match (a Go regular expression, for text that differs between clusters, such as a port), never
// both. With may refer to Match's groups as $1 or ${name}.
type BreakConfig struct {
	ConfigMap string `yaml:"configMap"`
	Key       string `yaml:"key"`
	Replace   string `yaml:"replace,omitempty"`
	Match     string `yaml:"match,omitempty"`
	With      string `yaml:"with"`
}

// Apply returns s with the replacement made. It fails if there is nothing to replace or the replacement changes
// nothing, since a scenario that breaks nothing would test nothing.
func (b *BreakConfig) Apply(s string) (string, error) {
	var out string
	if b.Match == "" {
		if !strings.Contains(s, b.Replace) {
			return "", fmt.Errorf("no %q to replace", b.Replace)
		}
		out = strings.Replace(s, b.Replace, b.With, 1)
	} else {
		re, err := regexp.Compile(b.Match)
		if err != nil {
			return "", err
		}
		loc := re.FindStringSubmatchIndex(s)
		if loc == nil {
			return "", fmt.Errorf("nothing matches %q", b.Match)
		}
		out = s[:loc[0]] + string(re.ExpandString(nil, b.With, s, loc)) + s[loc[1]:]
	}
	if out == s {
		return "", fmt.Errorf("replacing with %q changes nothing", b.With)
	}
	return out, nil
}

// Target is what b looks for: Replace or Match.
func (b *BreakConfig) Target() string { return b.Replace + b.Match }

// WaitMember waits for the pod that carries call Of to reach State: Active, Draining, Starting, or Gone (no
// longer a member).
type WaitMember struct {
	Of        string `yaml:"of"`
	State     string `yaml:"state"`
	TimeoutMs int    `yaml:"timeoutMs,omitempty"`
}

// Wait bounds a wait. Default 300000 ms.
type Wait struct {
	TimeoutMs int `yaml:"timeoutMs,omitempty"`
}

// RollStuck is ExpectRollStuck's settings.
type RollStuck struct {
	// ForMs is how long the roll must stay stuck once its first pod is replaced.
	ForMs int `yaml:"forMs"`
	// TimeoutMs bounds the wait for the first pod to be replaced. Default 120000.
	TimeoutMs int `yaml:"timeoutMs,omitempty"`
}

// Kind names what the action does.
func (a *Action) Kind() string {
	var kinds []string
	add := func(set bool, name string) {
		if set {
			kinds = append(kinds, name)
		}
	}
	add(a.DrainNodeOf != "", "drainNodeOf")
	add(a.Uncordon != nil, "uncordon")
	add(a.RollFleet != nil, "rollFleet")
	add(a.BreakConfig != nil, "breakConfig")
	add(a.RestoreConfig != nil, "restoreConfig")
	add(a.WaitMember != nil, "waitMember")
	add(a.WaitFleetCurrent != nil, "waitFleetCurrent")
	add(a.ExpectRollStuck != nil, "expectRollStuck")
	add(a.BlackoutNodeOf != nil, "blackoutNodeOf")
	add(a.BlackoutProxy != nil, "blackoutProxy")
	add(a.WaitProxyTakeover != nil, "waitProxyTakeover")
	add(a.WaitNode != nil, "waitNode")
	add(a.WaitFailover != nil, "waitFailover")
	add(a.Hangup != "", "hangup")
	add(a.CrashFreeswitchOf != "", "crashFreeswitchOf")
	add(a.ExpectRecovered != "", "expectRecovered")
	add(a.MoveFreeswitchOf != "", "moveFreeswitchOf")
	add(a.FailOverOf != "", "failOverOf")
	add(a.RemovePeers != nil, "removePeers")
	add(a.MoveName != nil, "moveName")
	add(a.DownDestination != "", "downDestination")
	add(a.WaitPeerAvailable != nil, "waitPeerAvailable")
	add(a.SuspendRule != nil, "suspendRule")
	add(a.KillAppOf != "", "killAppOf")
	add(a.ExpectAppElsewhere != "", "expectAppElsewhere")
	add(a.RenewCertificate != nil, "renewCertificate")
	if len(kinds) != 1 {
		return ""
	}
	return kinds[0]
}

// OnFleet reports whether the action needs the fleet capability.
func (a *Action) OnFleet() bool { return a.Kind() != "hangup" }

// Load reads one scenario file.
func Load(path string) (*Scenario, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	s, err := Parse(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	s.File = path
	return s, nil
}

// Parse reads a scenario from YAML and validates it.
func Parse(b []byte) (*Scenario, error) {
	var s Scenario
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&s); err != nil {
		return nil, err
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	s.expand()
	return &s, nil
}

// expand replaces each repeated call with its copies.
func (s *Scenario) expand() {
	var calls []Call
	for _, c := range s.Calls {
		if c.Repeat == nil || c.Group != "" {
			calls = append(calls, c)
			continue
		}
		for i := range c.Repeat.Count {
			cp := c
			cp.ID = fmt.Sprintf("%s-%d", c.ID, i+1)
			cp.Group = c.ID
			cp.StartMs = c.StartMs + i*c.Repeat.EveryMs
			calls = append(calls, cp)
		}
	}
	s.Calls = calls
}

// NeedsTrace reports whether the scenario's calls keep all their SIP on their own socket and record it: when the
// runner's SIP layer impairs them, or the scenario checks their messages, call trace or detail record. Such a scenario requires
// sip-trace.
func (s *Scenario) NeedsTrace() bool {
	if slices.ContainsFunc(s.Impaired, (*netem.Impairment).SIPLayer) {
		return true
	}
	for _, c := range s.Calls {
		if len(c.Expect.SIP) > 0 || c.Expect.CallTrace != nil || c.Expect.CDR != nil {
			return true
		}
	}
	return false
}

// LoadDir loads every *.yaml file in dir, sorted by file name.
func LoadDir(dir string) ([]*Scenario, error) {
	matches, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, err
	}
	slices.Sort(matches)
	var out []*Scenario
	for _, m := range matches {
		s, err := Load(m)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// Validate checks the scenario is complete and consistent.
func (s *Scenario) Validate() error {
	if s.Name == "" {
		return fmt.Errorf("name is required")
	}
	if len(s.Calls) == 0 && s.Options == nil && len(s.Raw) == 0 {
		return fmt.Errorf("scenario %q has no calls, raw messages or options check", s.Name)
	}
	if err := errors.Join(s.validateRaw(), s.validatePeers(), s.validateRoutes()); err != nil {
		return err
	}
	ids := map[string]bool{}
	for i, c := range s.Calls {
		if c.ID == "" {
			return fmt.Errorf("call %d: id is required", i+1)
		}
		if ids[c.ID] {
			return fmt.Errorf("call %q: duplicate id", c.ID)
		}
		ids[c.ID] = true
		if err := validateCall(c); err != nil {
			return fmt.Errorf("call %q: %w", c.ID, err)
		}
	}
	if err := s.validateCallCaps(); err != nil {
		return err
	}
	if err := s.validateRepeats(); err != nil {
		return err
	}
	if err := s.validateImpairments(); err != nil {
		return err
	}
	if err := s.validateMetrics(); err != nil {
		return err
	}
	for _, c := range s.Calls {
		if b := c.Expect.Backend; b != nil && b.OtherNodeThan != "" && (!ids[b.OtherNodeThan] || b.OtherNodeThan == c.ID) {
			return fmt.Errorf("call %q: otherNodeThan names no other call %q", c.ID, b.OtherNodeThan)
		}
	}
	if err := s.validateTransfers(ids); err != nil {
		return err
	}
	if err := s.validateActions(ids); err != nil {
		return err
	}
	if s.addressesFromFleet() && !slices.Contains(s.Requires, "fleet") {
		return fmt.Errorf("scenario %q checks media addresses against the fleet, so it must require fleet", s.Name)
	}
	if s.Backend != nil {
		for name, r := range s.Backend.Routes {
			if err := r.Validate(); err != nil {
				return fmt.Errorf("backend route %q: %w", name, err)
			}
		}
	}
	if err := s.validateAt(); err != nil {
		return err
	}
	if s.Target != nil {
		if err := script.Validate(s.Target.Steps, true); err != nil {
			return fmt.Errorf("target: %w", err)
		}
	}
	return nil
}

// validateAudioBack checks that each call's expect.audioBack has the actions it is timed from.
func (s *Scenario) validateAudioBack() error {
	failover := slices.ContainsFunc(s.Actions, func(a Action) bool { return a.WaitFailover != nil })
	dark := slices.ContainsFunc(s.Actions, func(a Action) bool { return a.BlackoutNodeOf != nil })
	for _, c := range s.Calls {
		ab := c.Expect.AudioBack
		switch {
		case ab == nil:
		case ab.AfterFailoverMs < 0 || ab.AfterDarkMs < 0 || ab.AfterFailoverMs+ab.AfterDarkMs == 0:
			return fmt.Errorf("call %q: expect.audioBack needs afterFailoverMs or afterDarkMs, neither negative", c.ID)
		case len(c.Expect.TonesHeard) == 0:
			return fmt.Errorf("call %q: expect.audioBack times the tones in tonesHeard, and there are none", c.ID)
		case !failover:
			return fmt.Errorf("call %q: expect.audioBack needs a waitFailover action", c.ID)
		case ab.AfterDarkMs > 0 && !dark:
			return fmt.Errorf("call %q: expect.audioBack.afterDarkMs needs a blackoutNodeOf action", c.ID)
		}
	}
	return nil
}

// validateCall checks one call on its own; errors leave the call's id to the caller.
func validateCall(c Call) error {
	if c.To == "" {
		return fmt.Errorf("to is required")
	}
	if (c.Expect.Status == 0) != c.Expect.TLSRefused {
		return fmt.Errorf("expect.status or expect.tlsRefused is required, and not both")
	}
	for _, codec := range c.Codecs {
		switch strings.ToLower(codec) {
		case "pcmu", "pcma", "g722":
		default:
			return fmt.Errorf("unknown codec %q (pcmu, pcma, g722)", codec)
		}
	}
	if err := script.Validate(c.Steps, false); err != nil {
		return err
	}
	switch c.Expect.EndedBy {
	case "", "local", "remote":
	default:
		return fmt.Errorf("expect.endedBy must be local or remote")
	}
	if c.Expect.Target != nil && c.Expect.Target.OtherNodeThan != "" {
		return fmt.Errorf("otherNodeThan is for the backend only")
	}
	for name, e := range map[string]*EndExpect{"backend": c.Expect.Backend, "target": c.Expect.Target} {
		if e == nil {
			continue
		}
		for i, x := range e.Infos {
			if lo, hi := x.Bounds(); lo < 0 || (x.Max != nil && (hi < 0 || lo > hi)) {
				return fmt.Errorf("expect.%s.infos[%d]: min and max must be 0 or more, min no more than max", name, i)
			}
		}
	}
	if lk := c.Expect.LiveKit; lk != nil {
		for i, x := range lk.Data {
			if lo, hi := x.Bounds(); lo < 0 || (x.Max != nil && (hi < 0 || lo > hi)) {
				return fmt.Errorf("expect.livekit.data[%d]: min and max must be 0 or more, min no more than max", i)
			}
		}
	}
	if a := c.Expect.MediaAddress; a != "" && a != MediaAddressFleet && net.ParseIP(a) == nil {
		return fmt.Errorf("expect.mediaAddress %q is neither an IP address nor %s", a, MediaAddressFleet)
	}
	return validateMeasures(c)
}

func validateMeasures(c Call) error {
	e := c.Expect
	if e.MinToneCoverage < 0 || e.MinToneCoverage > 1 {
		return fmt.Errorf("expect.minToneCoverage is a share, 0 to 1")
	}
	for name, b := range map[string]*Bounds{"rtpLossPct": e.RTPLossPct, "echoMs": e.EchoMs, "durationMs": e.DurationMs} {
		if err := b.validate("expect." + name); err != nil {
			return err
		}
	}
	for i, x := range e.SIP {
		if (x.In == "") == (x.Out == "") {
			return fmt.Errorf("expect.sip %d: give in or out", i+1)
		}
		_, msg := x.Message()
		if _, err := netem.ParseSelector(msg); err != nil {
			return fmt.Errorf("expect.sip %d: %w", i+1, err)
		}
		if (x.Min != nil && *x.Min < 0) || (x.Max != nil && *x.Max < 0) ||
			(x.Min != nil && x.Max != nil && *x.Min > *x.Max) {
			return fmt.Errorf("expect.sip %d: min and max are counts, min no more than max", i+1)
		}
		if err := x.FirstMs.validate(fmt.Sprintf("expect.sip %d: firstMs", i+1)); err != nil {
			return err
		}
	}
	return nil
}

// validateCallCaps checks the scenario requires the capabilities its calls' expectations need.
func (s *Scenario) validateCallCaps() error {
	for _, c := range s.Calls {
		switch {
		case c.Transport != "" && c.Transport != TransportTLS:
			return fmt.Errorf("call %q: transport must be tls, or unset for UDP", c.ID)
		case c.SRTP && c.Transport != TransportTLS:
			return fmt.Errorf("call %q: srtp needs transport: tls", c.ID)
		case (c.LegacyCipher || c.KeepaliveMs != 0 || c.Expect.TLSRefused) && c.Transport != TransportTLS:
			return fmt.Errorf("call %q: legacyCipher, keepaliveMs and expect.tlsRefused need transport: tls", c.ID)
		case c.KeepaliveMs < 0:
			return fmt.Errorf("call %q: keepaliveMs must not be negative", c.ID)
		case c.Transport == TransportTLS && !slices.Contains(s.Requires, TLSCapability):
			return fmt.Errorf("call %q: transport: tls needs requires: [%s]", c.ID, TLSCapability)
		case c.Transport == TransportTLS && c.At != "" && c.At != AtEdge:
			return fmt.Errorf("call %q: transport: tls is for calls at the edge", c.ID)
		case c.Transport == TransportTLS && s.NeedsTrace():
			return fmt.Errorf("call %q: the runner can't impair or trace a call over TLS", c.ID)
		}
		if c.Expect.LiveKit != nil && !slices.Contains(s.Requires, LiveKitCapability) {
			return fmt.Errorf("call %q: expect.livekit needs requires: [%s]", c.ID, LiveKitCapability)
		}
		if c.Expect.CallTrace != nil && !slices.Contains(s.Requires, CallTraceCapability) {
			return fmt.Errorf("call %q: expect.callTrace needs requires: [%s]", c.ID, CallTraceCapability)
		}
		if c.Expect.CDR != nil && !slices.Contains(s.Requires, CDRCapability) {
			return fmt.Errorf("call %q: expect.cdr needs requires: [%s]", c.ID, CDRCapability)
		}
		if c.Expect.CDR != nil && c.At != AtMock && !slices.Contains(s.Requires, EdgeCaptureCapability) {
			return fmt.Errorf("call %q: expect.cdr through the edge needs requires: [%s]", c.ID, EdgeCaptureCapability)
		}
	}
	return nil
}

func (s *Scenario) validateRepeats() error {
	repeated := map[string]bool{}
	for _, c := range s.Calls {
		if r := c.Repeat; r != nil && c.Group == "" {
			if r.Count < 1 || r.EveryMs < 0 || r.SetupP95Ms < 0 {
				return fmt.Errorf("call %q: repeat needs a count of at least 1", c.ID)
			}
			repeated[c.ID] = true
		}
	}
	for _, c := range s.Calls {
		if b := c.Expect.Backend; b != nil && repeated[b.OtherNodeThan] {
			return fmt.Errorf("call %q: otherNodeThan names a repeated call", c.ID)
		}
	}
	for i, a := range s.Actions {
		refs := []string{a.AfterAnswered, a.AfterEnded, a.DrainNodeOf, a.Hangup, a.CrashFreeswitchOf, a.ExpectRecovered, a.MoveFreeswitchOf, a.FailOverOf,
			a.KillAppOf, a.ExpectAppElsewhere}
		if a.WaitMember != nil {
			refs = append(refs, a.WaitMember.Of)
		}
		if a.BlackoutNodeOf != nil {
			refs = append(refs, a.BlackoutNodeOf.Of)
		}
		if a.WaitNode != nil {
			refs = append(refs, a.WaitNode.Of)
		}
		for _, call := range refs {
			if repeated[call] {
				return fmt.Errorf("action %d names a repeated call %q", i+1, call)
			}
		}
	}
	return nil
}

func (s *Scenario) validateImpairments() error {
	s.Impaired = nil
	for i, spec := range s.Impairments {
		im, err := netem.Parse(spec)
		if err != nil {
			return fmt.Errorf("impairment %d: %w", i+1, err)
		}
		if need := im.Requires(); need != "" && !slices.Contains(s.Requires, need) {
			return fmt.Errorf("impairment %d needs %s, so the scenario must require it", i+1, need)
		}
		if im.HasAt && len(s.Calls) == 0 {
			return fmt.Errorf("impairment %d: at counts from the first call's answer, and there are no calls", i+1)
		}
		s.Impaired = append(s.Impaired, im)
	}
	if s.NeedsTrace() && !slices.Contains(s.Requires, netem.TraceCapability) {
		return fmt.Errorf("sip expectations and SIP-layer impairments need %s, so the scenario must require it",
			netem.TraceCapability)
	}
	return nil
}

// validateTransfers checks the target's scripts per called user, and what calls replace, by ID.
func (s *Scenario) validateTransfers(ids map[string]bool) error {
	if s.Target != nil {
		for user, steps := range s.Target.Routes {
			if err := script.Validate(steps, true); err != nil {
				return fmt.Errorf("target route %s: %w", user, err)
			}
		}
	}
	for _, c := range s.Calls {
		names := []string{c.Replaces}
		for _, st := range c.Steps {
			if st.Refer != nil {
				names = append(names, st.Refer.Replaces)
			}
		}
		for _, n := range names {
			if n != "" && (!ids[n] || n == c.ID) {
				return fmt.Errorf("call %q: replaces names no other call %q", c.ID, n)
			}
		}
		if c.Member != 0 && (c.Member < 0 || c.At != AtBackend) {
			return fmt.Errorf("call %q: member is a place among the fleet's members, for a call at: backend", c.ID)
		}
	}
	return nil
}

func (s *Scenario) validateMetrics() error {
	for i, m := range s.Metrics {
		if strings.TrimSpace(m.Query) == "" {
			return fmt.Errorf("metrics %d: query is required", i+1)
		}
		if m.Increase <= 0 {
			return fmt.Errorf("metrics %d: increase must be above 0", i+1)
		}
	}
	return nil
}

// validateAt checks where each call and raw message goes.
func (s *Scenario) validateAt() error {
	ats := map[string]string{}
	for _, c := range s.Calls {
		ats["call "+c.ID] = c.At
	}
	for _, x := range s.Raw {
		ats["raw "+x.ID] = x.At
	}
	for what, at := range ats {
		switch at {
		case "", AtEdge:
		case AtMock:
			if !slices.Contains(s.Requires, "mock") {
				return fmt.Errorf("%s: at: mock needs requires: [mock]", what)
			}
		case AtNode:
			if !strings.HasPrefix(what, "raw ") || !slices.Contains(s.Requires, "fleet") {
				return fmt.Errorf("%s: at: node is for raw messages, and needs requires: [fleet]", what)
			}
		case AtBackend:
			if strings.HasPrefix(what, "raw ") || !slices.Contains(s.Requires, "fleet") {
				return fmt.Errorf("%s: at: backend is for calls, and needs requires: [fleet]", what)
			}
		default:
			return fmt.Errorf("%s: at must be %s, %s, %s or %s", what, AtEdge, AtMock, AtNode, AtBackend)
		}
	}
	return nil
}

func (s *Scenario) validateRaw() error {
	ids := map[string]bool{}
	for i, x := range s.Raw {
		if x.ID == "" {
			return fmt.Errorf("raw %d: id is required", i+1)
		}
		if ids[x.ID] {
			return fmt.Errorf("raw %q: duplicate id", x.ID)
		}
		ids[x.ID] = true
		if strings.TrimSpace(x.Message) == "" {
			return fmt.Errorf("raw %q: message is required", x.ID)
		}
		switch x.Transport {
		case "", "udp", "tcp":
		default:
			return fmt.Errorf("raw %q: transport must be udp or tcp", x.ID)
		}
		if x.Port < 0 || x.Port > 65535 {
			return fmt.Errorf("raw %q: port must be 1 to 65535", x.ID)
		}
		if err := x.validateFrom(); err != nil {
			return err
		}
		e := x.Expect
		if e.Status == 0 && !e.NoResponse && !e.Closed {
			return fmt.Errorf("raw %q: expect needs status, noResponse or closed", x.ID)
		}
		if e.NoResponse && (e.Status != 0 || len(e.Provisional) > 0 || len(e.Headers) > 0 || len(e.Copied) > 0 || e.KamailioReply) {
			return fmt.Errorf("raw %q: noResponse can't be combined with expectations about a response", x.ID)
		}
		if e.KamailioReply && requestToTag.MatchString(x.Message) {
			return fmt.Errorf("raw %q: kamailioReply needs a request with no To-tag (the reply keeps the request's)", x.ID)
		}
		if e.Closed && x.Transport != "tcp" {
			return fmt.Errorf("raw %q: closed is for tcp", x.ID)
		}
		if e.Backend != nil && e.Backend.OtherNodeThan != "" {
			return fmt.Errorf("raw %q: otherNodeThan is for calls", x.ID)
		}
	}
	return nil
}

// validateFrom checks where a raw message is sent from: the runner, or a pod on the node, which can only send
// over udp and report the status.
func (x Raw) validateFrom() error {
	e := x.Expect
	switch x.From {
	case "":
		return nil
	case RawFromNodePod:
		if x.At != AtNode || (x.Transport != "" && x.Transport != "udp") || e.Status == 0 || e.NoResponse || e.Closed || len(e.Provisional) > 0 ||
			e.WithinMs > 0 || len(e.Headers) > 0 || len(e.Copied) > 0 || e.KamailioReply || e.Backend != nil {
			return fmt.Errorf("raw %q: from: %s goes at: node over udp, and checks expect.status only", x.ID, RawFromNodePod)
		}
		return nil
	default:
		return fmt.Errorf("raw %q: from must be %s, or left out", x.ID, RawFromNodePod)
	}
}

func (s *Scenario) validateActions(calls map[string]bool) error { //nolint:gocyclo // one case per action kind
	names := map[string]bool{}
	fleet := false
	for i, a := range s.Actions {
		label := fmt.Sprintf("action %d", i+1)
		if a.Name != "" {
			label = fmt.Sprintf("action %q", a.Name)
			if names[a.Name] {
				return fmt.Errorf("%s: duplicate name", label)
			}
			names[a.Name] = true
		}
		kind := a.Kind()
		if kind == "" {
			return fmt.Errorf("%s: needs exactly one of drainNodeOf, uncordon, rollFleet, breakConfig, "+
				"restoreConfig, waitMember, waitFleetCurrent, expectRollStuck, blackoutNodeOf, waitNode, hangup, "+
				"crashFreeswitchOf, expectRecovered, moveFreeswitchOf, failOverOf, removePeers, moveName, downDestination, "+
				"waitPeerAvailable, suspendRule, killAppOf, expectAppElsewhere, renewCertificate", label)
		}
		if kind == "removePeers" && len(s.Peers) == 0 {
			return fmt.Errorf("%s: removePeers with no peers", label)
		}
		if kind == "moveName" && !slices.ContainsFunc(s.Names, func(n Name) bool { return n.Name == a.MoveName.Name }) {
			return fmt.Errorf("%s: moveName names %q, which isn't in names", label, a.MoveName.Name)
		}
		if kind == "moveName" {
			if err := validateNameAddresses(a.MoveName); err != nil {
				return fmt.Errorf("%s: %w", label, err)
			}
		}
		fleet = fleet || a.OnFleet()
		for field, call := range map[string]string{
			"afterAnswered": a.AfterAnswered, "afterEnded": a.AfterEnded, "drainNodeOf": a.DrainNodeOf, "hangup": a.Hangup,
			"crashFreeswitchOf": a.CrashFreeswitchOf, "expectRecovered": a.ExpectRecovered, "moveFreeswitchOf": a.MoveFreeswitchOf,
			"failOverOf": a.FailOverOf, "killAppOf": a.KillAppOf, "expectAppElsewhere": a.ExpectAppElsewhere,
		} {
			if call != "" && !calls[call] {
				return fmt.Errorf("%s: %s names no call %q", label, field, call)
			}
		}
		if a.AfterMs < 0 {
			return fmt.Errorf("%s: afterMs must not be negative", label)
		}
		switch {
		case a.BreakConfig != nil:
			b := a.BreakConfig
			if b.ConfigMap == "" || b.Key == "" || (b.Replace == "") == (b.Match == "") ||
				(b.Replace != "" && b.Replace == b.With) {
				return fmt.Errorf("%s: breakConfig needs configMap, key, and one of replace (different from with) "+
					"or match", label)
			}
			if _, err := regexp.Compile(b.Match); err != nil {
				return fmt.Errorf("%s: breakConfig.match: %w", label, err)
			}
		case a.WaitMember != nil:
			if !calls[a.WaitMember.Of] {
				return fmt.Errorf("%s: waitMember.of names no call %q", label, a.WaitMember.Of)
			}
			switch a.WaitMember.State {
			case "Active", "Draining", "Starting", "Gone":
			default:
				return fmt.Errorf("%s: waitMember.state must be Active, Draining, Starting or Gone", label)
			}
		case a.ExpectRollStuck != nil:
			if a.ExpectRollStuck.ForMs <= 0 {
				return fmt.Errorf("%s: expectRollStuck.forMs is required", label)
			}
		case a.BlackoutNodeOf != nil:
			b := a.BlackoutNodeOf
			if !calls[b.Of] {
				return fmt.Errorf("%s: blackoutNodeOf.of names no call %q", label, b.Of)
			}
			if b.ForMs <= 0 || b.ForMs > MaxBlackoutMs {
				return fmt.Errorf("%s: blackoutNodeOf.forMs must be between 1 and %d", label, MaxBlackoutMs)
			}
			if !slices.Contains(s.Requires, BlackoutCapability) {
				return fmt.Errorf("%s: blackoutNodeOf needs requires: [%s]", label, BlackoutCapability)
			}
		case a.BlackoutProxy != nil:
			if a.BlackoutProxy.ForMs <= 0 || a.BlackoutProxy.ForMs > MaxBlackoutMs {
				return fmt.Errorf("%s: blackoutProxy.forMs must be between 1 and %d", label, MaxBlackoutMs)
			}
			if !slices.Contains(s.Requires, BlackoutCapability) || !slices.Contains(s.Requires, ProxyStandbyCapability) {
				return fmt.Errorf("%s: blackoutProxy needs requires: [%s, %s]", label, BlackoutCapability, ProxyStandbyCapability)
			}
		case a.WaitProxyTakeover != nil:
			if !slices.ContainsFunc(s.Actions[:i], func(b Action) bool { return b.BlackoutProxy != nil }) {
				return fmt.Errorf("%s: waitProxyTakeover needs a blackoutProxy action before it", label)
			}
		case a.MoveFreeswitchOf != "":
			if !slices.Contains(s.Requires, SpareNodeCapability) || !slices.Contains(s.Requires, CallRecoveryCapability) {
				return fmt.Errorf("%s: moveFreeswitchOf needs requires: [%s, %s]", label, SpareNodeCapability, CallRecoveryCapability)
			}
		case a.FailOverOf != "":
			if !slices.Contains(s.Requires, SpareNodeCapability) {
				return fmt.Errorf("%s: failOverOf needs requires: [%s]", label, SpareNodeCapability)
			}
		case a.CrashFreeswitchOf != "" || a.ExpectRecovered != "":
			if !slices.Contains(s.Requires, CallRecoveryCapability) {
				return fmt.Errorf("%s: crashFreeswitchOf and expectRecovered need requires: [%s]", label, CallRecoveryCapability)
			}
		case a.RenewCertificate != nil:
			if !slices.Contains(s.Requires, TLSCapability) {
				return fmt.Errorf("%s: renewCertificate needs requires: [%s]", label, TLSCapability)
			}
		case a.KillAppOf != "":
			if !slices.Contains(s.Requires, IVRCapability) {
				return fmt.Errorf("%s: killAppOf needs requires: [%s]", label, IVRCapability)
			}
		case a.ExpectAppElsewhere != "":
			if !slices.ContainsFunc(s.Actions[:i], func(b Action) bool { return b.KillAppOf == a.ExpectAppElsewhere }) {
				return fmt.Errorf("%s: expectAppElsewhere needs a killAppOf of the same call before it", label)
			}
		case a.WaitNode != nil:
			if !calls[a.WaitNode.Of] {
				return fmt.Errorf("%s: waitNode.of names no call %q", label, a.WaitNode.Of)
			}
			if a.WaitNode.State != "Ready" && a.WaitNode.State != "NotReady" {
				return fmt.Errorf("%s: waitNode.state must be Ready or NotReady", label)
			}
		case a.WaitFailover != nil:
			if !calls[a.WaitFailover.Of] {
				return fmt.Errorf("%s: waitFailover.of names no call %q", label, a.WaitFailover.Of)
			}
		}
	}
	for _, c := range s.Calls {
		if c.StartAfter != "" && !names[c.StartAfter] {
			return fmt.Errorf("call %q: startAfter names no action %q", c.ID, c.StartAfter)
		}
	}
	if fleet && !slices.Contains(s.Requires, "fleet") {
		return fmt.Errorf("scenario %q acts on the fleet, so it must require fleet", s.Name)
	}
	return s.validateAudioBack()
}

// validatePeers checks the scenario's names and Peers: each named once, with addresses or sources.
func (s *Scenario) validatePeers() error {
	dns := map[string]bool{}
	for i := range s.Names {
		n := &s.Names[i]
		if n.Name == "" || dns[n.Name] {
			return fmt.Errorf("name %d: a name, and one no other has, is required", i+1)
		}
		dns[n.Name] = true
		if err := validateNameAddresses(n); err != nil {
			return err
		}
	}
	names := map[string]bool{}
	for i, p := range s.Peers {
		if p.Name == "" || names[p.Name] {
			return fmt.Errorf("peer %d: a name, and one no other peer has, is required", i+1)
		}
		names[p.Name] = true
		if len(p.Sources) == 0 {
			return fmt.Errorf("peer %q: sources are required", p.Name)
		}
		for _, src := range p.Sources {
			if src == PeerEndpointMock && !slices.Contains(s.Requires, "mock") {
				return fmt.Errorf("peer %q: source %s needs requires: [mock]", p.Name, PeerEndpointMock)
			}
			if _, err := netip.ParsePrefix(src); err != nil && !slices.Contains([]string{PeerSourceRunner, PeerEndpointMock, PeerEndpointTarget}, src) && !dns[src] {
				return fmt.Errorf("peer %q: source %q is neither a CIDR, %q, %q, %q nor one of names", p.Name, src, PeerSourceRunner, PeerEndpointMock, PeerEndpointTarget)
			}
		}
		if m := p.Match; m != nil && (m.Header != nil) == (len(m.CalledNumbers) > 0) {
			return fmt.Errorf("peer %q: match needs exactly one of header and calledNumbers", p.Name)
		}
		if a := p.Auth; a != nil && (a.Username == "" || a.Password == "") {
			return fmt.Errorf("peer %q: auth needs a username and a password", p.Name)
		}
	}
	return s.validateDestinations(names)
}

// validateDestinations checks the Peers' destinations name each endpoint once, and the actions and calls that name
// endpoints and Peers name the scenario's.
func (s *Scenario) validateDestinations(peers map[string]bool) error {
	endpoints := map[string]bool{}
	for _, p := range s.Peers {
		for _, d := range p.Destinations {
			if d.Endpoint == PeerEndpointMock {
				if !slices.Contains(s.Requires, "mock") {
					return fmt.Errorf("peer %q: endpoint %s needs requires: [mock]", p.Name, PeerEndpointMock)
				}
				continue
			}
			if d.Endpoint == PeerEndpointTarget {
				continue
			}
			if TLSEndpoints[d.Endpoint] != 0 {
				if !slices.Contains(s.Requires, TLSCapability) {
					return fmt.Errorf("peer %q: endpoint %s needs requires: [%s]", p.Name, d.Endpoint, TLSCapability)
				}
				continue
			}
			if len(d.Endpoint) != 1 || d.Endpoint[0] < 'a' || d.Endpoint[0] > 'z' || endpoints[d.Endpoint] {
				return fmt.Errorf("peer %q: endpoint %q is not a letter a to z that no other destination has", p.Name, d.Endpoint)
			}
			endpoints[d.Endpoint] = true
		}
	}
	for i, a := range s.Actions {
		if a.DownDestination != "" && !endpoints[a.DownDestination] {
			return fmt.Errorf("action %d: downDestination names no endpoint %q", i+1, a.DownDestination)
		}
		if w := a.WaitPeerAvailable; w != nil && (!peers[w.Peer] || w.Message == "") {
			return fmt.Errorf("action %d: waitPeerAvailable needs one of the scenario's peers and a message", i+1)
		}
	}
	for _, c := range s.Calls {
		if c.Expect.Destination != "" && !endpoints[c.Expect.Destination] {
			return fmt.Errorf("call %s: expect.destination names no endpoint %q", c.ID, c.Expect.Destination)
		}
	}
	return nil
}

// validateRoutes checks what the API server can't: each route has a name no other has, and rules. The API server
// checks the rest when the runner creates it.
func (s *Scenario) validateRoutes() error {
	names := map[string]bool{}
	for i, r := range s.Routes {
		if r.Name == "" || names[r.Name] {
			return fmt.Errorf("route %d: a name, and one no other route has, is required", i+1)
		}
		names[r.Name] = true
		if len(r.Rules) == 0 {
			return fmt.Errorf("route %q: rules are required", r.Name)
		}
		for typ, st := range r.Expect {
			if st != "True" && st != "False" {
				return fmt.Errorf("route %q: expect %s is %q, not True or False", r.Name, typ, st)
			}
		}
	}
	return nil
}

func validateNameAddresses(n *Name) error {
	if len(n.Addresses) == 0 {
		return fmt.Errorf("name %q: addresses are required", n.Name)
	}
	for _, a := range n.Addresses {
		if ip, err := netip.ParseAddr(a); (err != nil || !ip.Is4()) && a != PeerSourceRunner {
			return fmt.Errorf("name %q: address %q is neither IPv4 nor %q", n.Name, a, PeerSourceRunner)
		}
	}
	return nil
}

// NeedsFleet reports whether the scenario needs the runner's fleet: an action acts on it, a call's media
// address is checked against it, it creates Peers, routes or names, or a raw message goes to a node.
func (s *Scenario) NeedsFleet() bool {
	for i := range s.Actions {
		if s.Actions[i].OnFleet() {
			return true
		}
	}
	return s.addressesFromFleet() || len(s.Peers) > 0 || len(s.Routes) > 0 || len(s.Names) > 0 || slices.ContainsFunc(s.Raw, func(x Raw) bool { return x.At == AtNode })
}

func (s *Scenario) addressesFromFleet() bool {
	return slices.ContainsFunc(s.Calls, func(c Call) bool { return c.Expect.MediaAddress == MediaAddressFleet })
}

// Missing returns the capabilities s requires that caps lacks.
func (s *Scenario) Missing(caps map[string]bool) []string {
	var out []string
	for _, r := range s.Requires {
		if !caps[r] {
			out = append(out, r)
		}
	}
	return out
}
