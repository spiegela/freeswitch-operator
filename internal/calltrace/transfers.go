package calltrace

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

// Headers and modes the edge marks a transfer with (docs/transfers.md).
const (
	edgeTransferHeader = "X-Edge-Transfer"
	methodRefer        = "REFER"
	methodBye          = "BYE"

	modeEdge     = "edge"
	modePass     = "pass"
	modePeer     = "peer"
	modeReplaces = "replaces"

	kindBlind    = "blind"
	kindAttended = "attended"

	// phraseAtEdge is what Kamailio refuses a passed REFER with when the Peer's referAtEdge has the edge place it.
	phraseAtEdge = "Transfer At Edge"
)

// Transfer is one transfer in a call, as docs/transfers.md names its parts.
type Transfer struct {
	// Mode is edge (a backend's, placed at the edge), pass (passed to the Peer), peer (a Peer's REFER) or replaces (a
	// Peer's INVITE with Replaces).
	Mode string `json:"mode"`
	// Kind is blind or attended.
	Kind string `json:"kind"`
	// Target is the Refer-To's user, or in mode replaces the caller of the new INVITE; as Record.Callee is written.
	Target string `json:"target"`
	// Peer took the transfer leg (edge) or the REFER (pass), or sent the REFER or INVITE (peer, replaces).
	Peer string `json:"peer,omitempty"`
	// Outcome is empty when the tracer never saw how the transfer ended.
	Outcome string `json:"outcome,omitempty"`
	// SIPStatus is the status the one who asked was given in its final NOTIFY, or failing that the leg's.
	SIPStatus int `json:"sip_status,omitempty"`
	Q850Cause int `json:"q850_cause,omitempty"`
	// Fallback says the transfer failed and the caller went back to the one who asked.
	Fallback bool `json:"fallback"`
	// CallID is the transfer leg's, if one was placed.
	CallID string `json:"call_id,omitempty"`
}

// sign is one message that says something about a transfer. They are kept as they come and read together, in time
// order: two components' copies can reach the tracer out of order.
type sign struct {
	at     time.Time
	method string // REFER, NOTIFY (with a final status), INVITE (a transfer leg) or BYE
	callID string
	cseq   uint32
	// status is a NOTIFY's sipfrag, or a REFER's refusal, with its phrase.
	status int
	phrase string
	target string
	// attended: the Refer-To, or the INVITE, has Replaces; replaced is the Call-ID an INVITE's names.
	attended bool
	replaced string
	// mode and peer are X-Edge-Transfer and X-Edge-Peer; route the Peer the request's Route goes to.
	mode, peer, route string
}

// maxSigns bounds what one call's in-dialog requests can make the tracer keep.
const maxSigns = 200

func (c *call) sign(s sign) {
	if len(c.signs) < maxSigns {
		s.callID, s.phrase, s.target, s.replaced = strings.Clone(s.callID), strings.Clone(s.phrase), strings.Clone(s.target), strings.Clone(s.replaced)
		s.mode, s.peer, s.route = strings.Clone(s.mode), strings.Clone(s.peer), strings.Clone(s.route)
		c.signs = append(c.signs, s)
	}
}

// requestSign keeps what a request says about a transfer, if anything.
func (c *call) requestSign(at time.Time, msg *Message) {
	s := sign{at: at, method: msg.Method, callID: msg.CallID, cseq: msg.CSeq, mode: msg.Header(edgeTransferHeader),
		peer: msg.Header(edgePeerHeader), route: routePeer(msg, "route")}
	switch msg.Method {
	case methodRefer:
		to := msg.Header("refer-to")
		s.target, s.attended = referUser(to), strings.Contains(strings.ToLower(to), "replaces=")
	case methodInvite:
		s.replaced = replacesCallID(msg)
		s.attended = s.replaced != ""
		if msg.ToTag != "" || (s.mode == "" && !s.attended) {
			return
		}
		s.target = uriUser(msg.RequestURI)
		if s.attended {
			s.target = msg.FromUser
		}
	case "NOTIFY":
		if msg.Sipfrag < 200 {
			return
		}
		s.status = msg.Sipfrag
	case methodBye:
	default:
		return
	}
	c.sign(s)
}

// referRefused keeps a REFER's refusal. A challenge isn't one: Kamailio answers it.
func (c *call) referRefused(at time.Time, msg *Message) {
	if msg.Status >= 300 && msg.Status != 401 && msg.Status != 407 {
		c.sign(sign{at: at, method: methodRefer, callID: msg.CallID, cseq: msg.CSeq, status: msg.Status, phrase: msg.Phrase})
	}
}

// joins is the call a new INVITE belongs to though its trace ID is another's: the one holding the dialog its
// Replaces names, or the leg its correlation header does (a transfer leg that reached another node).
func (t *Tracker) joins(root string, msg *Message) *call {
	if c := t.byCallID[root]; c != nil {
		return c
	}
	return t.byCallID[replacesCallID(msg)]
}

// transferring is a transfer as it is read from the signs.
type transferring struct {
	Transfer
	asked     string // the Call-ID of the dialog the REFER came on, with its CSeq
	cseq      uint32
	passed    string // the Call-ID of the dialog it was passed on in
	replaced  string
	answered  int  // the peer's final NOTIFY, to a passed REFER
	refused   int  // the status the REFER itself was refused with
	over      bool // the one who asked has its outcome
	askerGone bool // it, or the one it was passed to, hung up before it had one
}

// transferList is the transfers read so far, oldest first.
type transferList []*transferring

// find is the latest transfer ok holds for, or nil.
func (l transferList) find(ok func(*transferring) bool) *transferring {
	for _, x := range slices.Backward(l) {
		if ok(x) {
			return x
		}
	}
	return nil
}

// waiting says the transfer was asked for and nothing has come of it yet.
func (x *transferring) waiting() bool {
	return !x.over && x.asked != "" && x.CallID == "" && x.passed == ""
}

// transfers reads the call's transfers from its signs.
func (c *call) transfers() transferList {
	if !slices.ContainsFunc(c.signs, func(s sign) bool { return s.method != methodBye }) {
		return nil
	}
	slices.SortStableFunc(c.signs, func(a, b sign) int { return a.at.Compare(b.at) })
	var list transferList
	for _, s := range c.signs {
		switch s.method {
		case methodRefer:
			if s.status != 0 {
				list.referRefused(s)
			} else {
				list = list.refer(s)
			}
		case methodInvite:
			list = list.invite(s)
		case "NOTIFY":
			if x := list.find(func(x *transferring) bool { return x.asked == s.callID && !x.over }); x != nil {
				x.SIPStatus, x.over = s.status, true
			} else if x := list.find(func(x *transferring) bool { return x.passed == s.callID && !x.over }); x != nil {
				x.answered = s.status
			}
		case methodBye:
			for _, x := range list {
				if !x.over && (x.asked == s.callID || x.passed == s.callID) {
					x.askerGone = true
				}
			}
		}
	}
	for _, x := range list {
		c.settleTransfer(x)
	}
	return list
}

// referRefused reads a REFER's refusal.
func (l transferList) referRefused(s sign) {
	if x := l.find(func(x *transferring) bool { return x.passed == s.callID }); x != nil && s.phrase == phraseAtEdge {
		x.passed, x.Mode, x.Peer = "", modeEdge, ""
	} else if x := l.find(func(x *transferring) bool { return x.asked == s.callID && x.cseq == s.cseq }); x != nil {
		x.refused = s.status
	}
}

// refer reads a REFER: a new transfer, a copy of one seen, or one passed on to a Peer.
func (l transferList) refer(s sign) transferList {
	x := l.find(func(x *transferring) bool {
		return (x.asked == s.callID && x.cseq == s.cseq) || x.passed == s.callID && !x.over
	})
	if x == nil {
		// On another of the call's dialogs while one waits, it is that one, passed on.
		if x = l.find(func(x *transferring) bool { return x.waiting() && x.asked != s.callID && x.Kind == kindBlind }); x != nil {
			x.passed, x.Mode, x.Peer = s.callID, modePass, s.route
			return l
		}
		x = &transferring{asked: s.callID, cseq: s.cseq, Transfer: Transfer{Mode: modeEdge, Kind: kindBlind, Target: e164(s.target)}}
		if s.attended {
			x.Kind = kindAttended
		}
		l = append(l, x)
	}
	if s.mode == modePeer && x.asked == s.callID {
		x.Mode, x.Peer = modePeer, s.peer
	}
	return l
}

// invite reads a transfer leg's INVITE, or a Peer's with Replaces.
func (l transferList) invite(s sign) transferList {
	x := l.find(func(x *transferring) bool { return x.CallID == s.callID })
	if x == nil {
		if x = l.find(func(x *transferring) bool { return x.waiting() && (x.Kind == kindAttended) == s.attended }); x == nil {
			x = &transferring{replaced: s.replaced, Transfer: Transfer{Mode: s.mode, Kind: kindBlind, Target: e164(s.target)}}
			if s.attended {
				x.Mode, x.Kind = modeReplaces, kindAttended
			}
			l = append(l, x)
		}
		x.CallID = s.callID
	}
	if (x.Mode == modePeer || x.Mode == modeReplaces) && s.peer != "" {
		x.Peer = s.peer
	}
	return l
}

// settleTransfer works out a transfer's outcome, from the status its asker was given and what its leg met.
func (c *call) settleTransfer(x *transferring) {
	var hops []*txn // the leg's INVITE, hop by hop
	for _, tx := range c.list {
		if x.CallID != "" && tx.initial && tx.key.callID == x.CallID {
			hops = append(hops, tx)
		}
	}
	slices.SortStableFunc(hops, func(a, b *txn) int { return a.start.Compare(b.start) })
	for _, h := range hops {
		if x.Mode == modeEdge && h.peer != "" {
			x.Peer = h.peer // the last tried, after a failover
		}
	}
	if len(hops) > 0 && x.SIPStatus == 0 {
		x.SIPStatus = hops[0].status
	}
	x.SIPStatus = cmp.Or(x.SIPStatus, x.answered, x.refused)
	if len(hops) > 0 && x.SIPStatus >= 300 {
		x.Q850Cause = q850Cause(hops[0].reason)
	}
	switch {
	case x.SIPStatus == 0:
		return
	case x.SIPStatus < 300:
		x.Outcome = "completed"
		return
	case x.passed != "" && x.answered == 0 && x.SIPStatus == 408:
		x.Outcome = "no_notify"
	case x.passed != "" && x.answered == 0:
		x.Outcome = "rejected"
	case x.passed != "":
		x.Outcome = transferOutcome(x.SIPStatus)
	case len(hops) == 0:
		x.Outcome = "unroutable"
	case len(hops) == 1 && x.SIPStatus == hops[0].status: // Kamailio's own answer: no Peer saw the leg
		x.Outcome = "unroutable"
		switch hops[0].phrase {
		case "Outbound Limit", "Peer Limit", "Destination Not Allowed":
			x.Outcome = "limited"
		case "No Peer Destination Available", "No FreeSWITCH Available":
			x.Outcome = "failed"
		}
	default:
		x.Outcome = transferOutcome(x.SIPStatus)
	}
	x.Fallback = x.Mode != modeReplaces && x.Outcome != outcomeCancelled && !x.askerGone
}

// transferOutcome names the outcome of a transfer its target, or the target's Peer, ended with status.
func transferOutcome(status int) string {
	if status == 603 {
		return "declined"
	}
	return outcomeOf(status)
}

// lastLeg reports whether bye, answered, ends the call, and the From tag of the side that stands for the caller.
// Without a transfer any leg's BYE does. With one, legs end while the call goes on: only the caller's does, or the
// leg that took its place (an INVITE with Replaces, or the transfer leg when it was the caller who transferred).
func (c *call) lastLeg(bye *txn) (callerTag string, last bool) {
	if c.first == nil {
		return "", true
	}
	list := c.transfers()
	if len(list) == 0 {
		return c.first.fromTag, true
	}
	leg := c.first.key.callID
	for _, x := range list {
		if x.Outcome == "completed" && x.CallID != "" && (x.asked == leg || x.replaced == leg) {
			leg = x.CallID
		}
	}
	for _, tx := range c.list {
		if tx.initial && tx.key.callID == leg {
			return tx.fromTag, bye.key.callID == leg
		}
	}
	return c.first.fromTag, true
}

// routePeer is the Peer in a Route or Record-Route header's ep parameter, which Kamailio records a dialog with.
func routePeer(msg *Message, header string) string {
	for _, v := range msg.Headers[header] {
		if _, p, ok := strings.Cut(v, ";ep="); ok {
			if i := strings.IndexAny(p, ";>, "); i >= 0 {
				p = p[:i]
			}
			return p
		}
	}
	return ""
}

// referUser is the user of a Refer-To's URI, or a tel: URI's number.
func referUser(to string) string {
	if _, n, ok := strings.Cut(to, "tel:"); ok {
		n, _, _ = strings.Cut(n, ";")
		n, _, _ = strings.Cut(n, ">")
		return n
	}
	return uriUser(to)
}

// replacesCallID is the Call-ID a request's Replaces header names (RFC 3891), if it has one.
func replacesCallID(msg *Message) string {
	id, _, _ := strings.Cut(msg.Header("replaces"), ";")
	return strings.TrimSpace(id)
}
