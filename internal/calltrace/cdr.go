package calltrace

import (
	"encoding/hex"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// CDRVersion is the version of Record's JSON schema, docs/cdr.schema.json. It changes only when a field is removed
// or changes meaning; new optional fields keep it.
const CDRVersion = 1

// edgePeerHeader is the peer tag Kamailio stamps on each new call it sends on (docs/peers.md).
const edgePeerHeader = "X-Edge-Peer"

// Cluster names the KamailioCluster or FreeswitchCluster a capture ID belongs to.
type Cluster struct {
	Kind string // KamailioCluster or FreeswitchCluster
	Name string
}

// Cluster kinds.
const (
	KindKamailio   = "KamailioCluster"
	KindFreeswitch = "FreeswitchCluster"
)

// Record is a call detail record: one per call, made when the tracer closes the call. Its JSON is
// docs/cdr.schema.json.
type Record struct {
	Version int    `json:"version"`
	TraceID string `json:"trace_id"`
	// CallIDs are the call's Call-IDs, the one it arrived with first.
	CallIDs []string `json:"call_ids"`
	// ConversationID is the backend's own id for the call, from the header Config.ConversationHeader names.
	ConversationID string `json:"conversation_id,omitempty"`
	// Caller and Callee are From's and To's users, in E.164 where they parse as a number, raw otherwise.
	Caller string `json:"caller"`
	Callee string `json:"callee"`
	// Peer is the peer tag Kamailio stamped (X-Edge-Peer); Source the address the call came from.
	Peer              string `json:"peer,omitempty"`
	Source            string `json:"source,omitempty"`
	KamailioCluster   string `json:"kamailio_cluster,omitempty"`
	FreeswitchCluster string `json:"freeswitch_cluster,omitempty"`
	// Node is the address of the node the edge sent the call to last: the one that answered, if one did.
	Node   string     `json:"node,omitempty"`
	Start  time.Time  `json:"start"`
	Answer *time.Time `json:"answer,omitempty"`
	End    time.Time  `json:"end"`
	// SetupMs is from the first message to the answer, or to the final refusal; TalkMs from answer to hang-up.
	SetupMs *int64 `json:"setup_ms,omitempty"`
	TalkMs  *int64 `json:"talk_ms,omitempty"`
	// Outcome is answered, busy, no_answer, cancelled, refused or failed.
	Outcome string `json:"outcome"`
	// Hangup is who ended an answered call (caller or callee); caller for a cancelled call.
	Hangup string `json:"hangup,omitempty"`
	// SIPStatus is the final response to the caller's INVITE; Q850Cause the cause in a Reason header, if any.
	SIPStatus int `json:"sip_status,omitempty"`
	Q850Cause int `json:"q850_cause,omitempty"`
	// Failovers counts the nodes the edge tried before the last one.
	Failovers int   `json:"failovers"`
	Legs      []Leg `json:"legs"`
	// Transfers are the call's transfers, in order (docs/transfers.md).
	Transfers   []Transfer `json:"transfers,omitempty"`
	Room        string     `json:"livekit_room,omitempty"`
	AgentJoinMs *int64     `json:"agent_join_ms,omitempty"`
	// Complete is false when the tracer closed the call on a timeout, eviction or shutdown, or never saw its
	// final answer.
	Complete bool `json:"complete"`
	// Closed is how the tracer closed the call: ended, timeout, evicted or shutdown.
	Closed string `json:"closed"`
}

// Leg is one Call-ID of the call (the caller's, and each a B2BUA started for it) and its INVITE's final status.
type Leg struct {
	CallID    string `json:"call_id"`
	SIPStatus int    `json:"sip_status,omitempty"`
}

// record makes c's record. Called with t.mu held, from close.
func (t *Tracker) record(c *call, how string) Record {
	r := Record{
		Version: CDRVersion, TraceID: hex.EncodeToString(c.trace[:]), CallIDs: c.callIDs,
		ConversationID: c.conversation, Caller: e164(c.fromUser), Callee: e164(c.toUser), Peer: c.peer,
		Start: c.start.UTC(), End: c.last.UTC(), Closed: how, Outcome: outcomeNoAnswer,
	}
	if !c.endAt.IsZero() {
		r.End = c.endAt.UTC()
	}
	ms := func(from, to time.Time) *int64 { d := to.Sub(from).Milliseconds(); return &d }
	f := c.first
	if f != nil {
		r.Source, r.SIPStatus = f.key.src.String(), f.status
		if !f.end.IsZero() {
			r.SetupMs = ms(c.start, f.end)
		}
	}
	r.Complete = how == "ended" && f != nil && f.status != 0
	switch {
	case !c.answered.IsZero():
		at := c.answered.UTC()
		r.Outcome, r.Answer, r.Hangup, r.SetupMs = "answered", &at, c.hangup, ms(c.start, c.answered)
		if !c.endAt.IsZero() {
			r.TalkMs = ms(c.answered, c.endAt)
		}
	case f != nil && f.status != 0:
		r.Outcome = outcomeOf(f.status)
		if r.Outcome == outcomeCancelled {
			r.Hangup = "caller"
		}
	}
	for _, id := range c.callIDs {
		r.Legs = append(r.Legs, Leg{CallID: id, SIPStatus: c.legStatus(id)})
	}
	for _, x := range c.transfers() {
		r.Transfers = append(r.Transfers, x.Transfer)
	}
	r.Q850Cause = c.q850()
	t.edgeOf(c, &r)
	if c.room != nil {
		r.Room = c.room.name
	}
	if !c.agentAt.IsZero() {
		r.AgentJoinMs = ms(c.start, c.agentAt)
	}
	return r
}

// outcomeOf names the outcome of a call refused with status.
func outcomeOf(status int) string {
	switch status {
	case 486, 600:
		return "busy"
	case 408, 480:
		return outcomeNoAnswer
	case 487:
		return outcomeCancelled
	}
	if status >= 500 && status < 600 {
		return "failed"
	}
	return "refused"
}

// legStatus is the final status of a Call-ID's INVITE: the caller's, or for a B2BUA's leg its first hop's, past
// any challenge.
func (c *call) legStatus(id string) int {
	if c.first != nil && c.first.key.callID == id {
		return c.first.status
	}
	got := 0
	for _, tx := range c.list {
		if !tx.initial || tx.key.callID != id || tx.status == 0 {
			continue
		}
		if tx.status != 401 && tx.status != 407 {
			return tx.status
		}
		if got == 0 {
			got = tx.status
		}
	}
	return got
}

// q850 is the Q.850 cause the call ended with: from the BYE that ended it, the caller's final response, or failing
// those any other Reason the call carried.
func (c *call) q850() int {
	cands := make([]*txn, 0, len(c.list)+1)
	for _, tx := range c.list {
		if tx.key.method == methodBye && tx.status != 0 {
			cands = append(cands, tx)
			break
		}
	}
	if c.first != nil {
		cands = append(cands, c.first)
	}
	for _, tx := range append(cands, c.list...) {
		if n := q850Cause(tx.reason); n != 0 {
			return n
		}
	}
	return 0
}

// q850Cause reads the cause of a Reason header's Q.850 value (RFC 3326): Q.850;cause=16;text="...".
func q850Cause(reason string) int {
	for v := range strings.SplitSeq(reason, ",") {
		proto, _, _ := strings.Cut(strings.TrimSpace(v), ";")
		if !strings.EqualFold(strings.TrimSpace(proto), "Q.850") {
			continue
		}
		if n, err := strconv.Atoi(param(v, "cause")); err == nil {
			return n
		}
	}
	return 0
}

// edgeOf fills in the clusters that saw the call, the node it went to and the nodes tried before it: the INVITEs
// the edge sent on with the caller's Call-ID, nested under the caller's.
func (t *Tracker) edgeOf(c *call, r *Record) {
	if c.first == nil {
		return
	}
	var branches []*txn
	var last *txn
	for _, tx := range c.list {
		if tx.initial && tx != c.first && tx.key.callID == c.first.key.callID && c.parentOf(tx) == c.first.id {
			branches = append(branches, tx)
		}
	}
	for i, tx := range branches {
		if tx.status >= 200 && tx.status < 300 {
			last, r.Failovers = tx, i
			break
		}
	}
	if last == nil && len(branches) > 0 {
		last, r.Failovers = branches[len(branches)-1], len(branches)-1
	}
	var all []uint32
	for _, tx := range c.list {
		all = slices.AppendSeq(all, maps.Keys(tx.reporters))
	}
	r.KamailioCluster = t.cluster(all, KindKamailio)
	if last != nil {
		r.Node = last.key.dst.String()
		r.FreeswitchCluster = t.cluster(slices.Collect(maps.Keys(last.reporters)), KindFreeswitch)
	}
	if r.FreeswitchCluster == "" {
		r.FreeswitchCluster = t.cluster(all, KindFreeswitch)
	}
}

// cluster names the cluster of the given kind with the lowest of these capture IDs.
func (t *Tracker) cluster(ids []uint32, kind string) string {
	slices.Sort(ids)
	for _, id := range ids {
		if cl, ok := t.cfg.Clusters[id]; ok && cl.Kind == kind {
			return cl.Name
		}
	}
	return ""
}

// e164 returns a From or To user in E.164 when it is an international number (+ or 00 then the country code),
// ignoring visual separators; otherwise as it came. A national number needs a country to be made E.164 and stays raw.
func e164(user string) string {
	n := strings.Map(func(r rune) rune {
		if strings.ContainsRune("-.() ", r) {
			return -1
		}
		return r
	}, user)
	switch {
	case strings.HasPrefix(n, "+"):
		n = n[1:]
	case strings.HasPrefix(n, "00"):
		n = n[2:]
	default:
		return user
	}
	if len(n) < 7 || len(n) > 15 || n[0] == '0' || strings.Trim(n, "0123456789") != "" {
		return user
	}
	return "+" + n
}
