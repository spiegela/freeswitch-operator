package controller

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash/fnv"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
)

// A Peer's behaviour at the edge (#48): its number format each way, the hosts written toward it, the credentials its
// challenges are answered with, and who carries out its transfers. All of it is data: number formats are dialplan
// rules (dpids below firstRouteDPID), the rest is keys of the peer htable and, for credentials, the cred htable,
// which the fleet's Secret holds so a password never lands in a ConfigMap.
const (
	// credTableKey is the htable of the credentials Kamailio answers peers' challenges with, in the fleet's Secret.
	credTableKey = "cred"
	// firstNumberDPID is the lowest dialplan ID a number format's rule takes.
	firstNumberDPID = 1
	// credentialsEvery is how often a Peer's Secret is read again: the operator's cache holds only the Secrets it
	// labels, so a user's isn't watched, and a changed password reaches Kamailio within this.
	credentialsEvery = time.Minute
)

// numberRule is one number format's dialplan rule, one way: to E.164 from the format ("from"), or from E.164 to it
// ("to"). Formats, not peers, own the rules, so peers that write numbers alike share one.
type numberRule struct {
	key, regex, repl string
	dpid             int
}

// formatRule is the rule that rewrites a number in format f (with country code cc) to E.164 (dir "from"), or an
// E.164 number into f (dir "to"), or nil for E.164 itself. Only digits make a number: a name, a SIP user name, a
// short code (3 digits or fewer) or an extension (ext digits or fewer) matches no rule, and passes as it is.
func formatRule(dir string, f sipv1alpha1.NumberFormat, cc string, ext int32) *numberRule {
	r := &numberRule{key: dir + ":" + string(f)}
	shortest := max(4, int(ext)+1) // digits a number has at least
	switch f {
	case sipv1alpha1.NumberFormatE164NoPlus:
		r.regex, r.repl = `^([1-9][0-9]{`+strconv.Itoa(shortest-1)+`,14})$`, `+\1`
		if dir == "to" {
			r.regex, r.repl = `^\+([1-9][0-9]{3,14})$`, `\1`
		}
	case sipv1alpha1.NumberFormatNational:
		r.key += ":" + cc
		// The national number is what E.164's 15 digits leave after the country code.
		n := strconv.Itoa(15 - len(cc))
		r.regex, r.repl = `^([0-9]{`+strconv.Itoa(shortest)+`,`+n+`})$`, `+`+cc+`\1`
		if dir == "to" {
			r.regex, r.repl = `^\+`+cc+`([0-9]{4,`+n+`})$`, `\1`
		}
	default:
		return nil
	}
	if dir == "from" && shortest > 4 {
		r.key += ":x" + strconv.Itoa(shortest-1)
	}
	return r
}

// peerBehaviour is what the fleet's accepted Peers and dispatched fleets add to its tables.
type peerBehaviour struct {
	entries map[string]string // peer htable keys
	rules   []numberRule      // dialplan rules, by dpid
	cred    map[string]string // cred htable keys
	cas     map[string][]byte // TLS Peers' CA bundles (caSecretRef's ca.crt), by Peer
}

// peerCredentials are a Peer's credentials from its authSecretRef.
type peerCredentials struct{ username, password, realm string }

// renderPeerBehaviour builds the peer htable keys, the number rules and the cred htable from the fleet's accepted
// Peers (oldest first), its dispatched fleets and the Peers' credentials:
//
//	p::<peer>::dpfrom   the dialplan ID that makes the peer's numbers E.164
//	p::<peer>::dpto     the one that writes E.164 numbers in the peer's format
//	p::<peer>::from     the From host toward the peer
//	p::<peer>::ruri     the Request-URI and To host toward the peer
//	p::<peer>::refer    edge or pass: X-Edge-Refer
//	p::<peer>::re::<prefix>   1 for each of spec.referAtEdge.prefixes
//	p::<peer>::name     pass when spec.callerName is Pass
//	p::<peer>::max      spec.maxCalls
//	p::<peer>::tls      1 for a TLS Peer: its requests must come over TLS, and the edge connects with its profile
//	p::<peer>::tlsname  spec.tls.serverName (unset: each destination's host)
//	p::<peer>::media    optional or required: spec.media.encryption (unset: None)
//	p::<peer>::ad       1 when spec.allowedDestinations is set, with p::<peer>::ad::<prefix> 1 (allowed) or 0 (except)
//	f::<set>::dpfrom, f::<set>::dpto   the same for a fleet's numbers, by its dispatcher set
//	f::<set>::name      the fleet's name, for the outbound gauge
//	f::<set>::maxout    spec.dispatcher.maxOutboundCalls
//	f::<set>::xh::<x-header, lower case>   1 for each of spec.transfers.headers: kept on the fleet's transfer legs
//	f::<set>::notify    spec.transfers.notifySeconds: how long a passed REFER's outcome is awaited
//	cred <peer>::user, ::pass, ::realm
func renderPeerBehaviour(peers []*sipv1alpha1.Peer, fleets []dispatchSet, creds map[string]peerCredentials) peerBehaviour {
	b := peerBehaviour{entries: map[string]string{}, cred: map[string]string{}}
	rules := map[string]*numberRule{} // by the rule's key
	uses := map[string]string{}       // peer htable key to rule key
	use := func(key, dir string, f sipv1alpha1.NumberFormat, cc string, ext int32) {
		if r := formatRule(dir, f, cc, ext); r != nil {
			rules[r.key] = r
			uses[key] = r.key
		}
	}
	for _, p := range peers {
		k := "p::" + p.Name + "::"
		if n := p.Spec.Numbers; n != nil {
			use(k+"dpfrom", "from", n.Inbound, n.CountryCode, n.ExtensionDigits)
			use(k+"dpto", "to", n.Outbound, n.CountryCode, n.ExtensionDigits)
		}
		if h := p.Spec.Hosts; h != nil && h.From != "" {
			b.entries[k+"from"] = h.From
		}
		if h := p.Spec.Hosts; h != nil && h.RequestURI != "" {
			b.entries[k+"ruri"] = h.RequestURI
		}
		if p.Spec.MaxCalls != nil {
			b.entries[k+"max"] = strconv.Itoa(int(*p.Spec.MaxCalls))
		}
		if ad := p.Spec.AllowedDestinations; ad != nil {
			b.entries[k+"ad"] = "1"
			for _, pre := range ad.Prefixes {
				b.entries[k+"ad::"+pre] = "1"
			}
			for _, pre := range ad.Except {
				b.entries[k+"ad::"+pre] = "0"
			}
		}
		if isTLSPeer(p) {
			b.entries[k+"tls"] = "1"
			if p.Spec.TLS != nil && p.Spec.TLS.ServerName != "" {
				b.entries[k+"tlsname"] = p.Spec.TLS.ServerName
			}
		}
		if enc := mediaEncryption(p); enc != sipv1alpha1.MediaEncryptionNone {
			b.entries[k+"media"] = strings.ToLower(string(enc))
		}
		b.entries[k+"refer"] = "edge"
		if p.Spec.Refer == sipv1alpha1.PeerReferPass {
			b.entries[k+"refer"] = "pass"
		}
		if re := p.Spec.ReferAtEdge; re != nil {
			for _, pre := range re.Prefixes {
				b.entries[k+"re::"+pre] = "1"
			}
		}
		if p.Spec.CallerName == sipv1alpha1.PeerCallerNamePass {
			b.entries[k+"name"] = "pass"
		}
		if c, ok := creds[p.Name]; ok {
			b.cred[p.Name+"::user"], b.cred[p.Name+"::pass"] = c.username, c.password
			if c.realm != "" {
				b.cred[p.Name+"::realm"] = c.realm
			}
		}
	}
	for _, s := range fleets {
		k := "f::" + strconv.Itoa(int(s.setID)) + "::"
		b.entries[k+"name"] = s.cluster
		if s.maxOut != nil {
			b.entries[k+"maxout"] = strconv.Itoa(int(*s.maxOut))
		}
		_, notify := transferTimes(s.xfer)
		b.entries[k+"notify"] = strconv.Itoa(int(notify))
		if s.xfer != nil {
			for _, h := range s.xfer.Headers {
				b.entries[k+"xh::"+strings.ToLower(h)] = "1"
			}
		}
		if s.numbers != nil {
			use(k+"dpfrom", "from", s.numbers.Format, s.numbers.CountryCode, s.numbers.ExtensionDigits)
			use(k+"dpto", "to", s.numbers.Format, s.numbers.CountryCode, s.numbers.ExtensionDigits)
		}
	}
	used := map[int]bool{}
	for _, key := range slices.Sorted(maps.Keys(rules)) {
		rules[key].dpid = numberDPID(key, used)
		b.rules = append(b.rules, *rules[key])
	}
	for key, rule := range uses {
		b.entries[key] = strconv.Itoa(rules[rule].dpid)
	}
	return b
}

// numberDPID is a number rule's dialplan ID, below firstRouteDPID: from a hash of its key, so the same format keeps
// its ID across renders and a reload of the peer htable never points at another format's rule.
// shortcut: a collision moves the later key (in sorted order) to the next free ID, as routeDPID does; a two-table
// window then. With a few formats in 999 IDs that is rare; store IDs if it ever matters.
func numberDPID(key string, used map[int]bool) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	span := firstRouteDPID - firstNumberDPID
	dpid := firstNumberDPID + int(h.Sum32()%uint32(span))
	for used[dpid] {
		dpid = firstNumberDPID + (dpid-firstNumberDPID+1)%span
	}
	used[dpid] = true
	return dpid
}

// dialplanRows are the number rules as dialplan table rows, numbered from first, and as the operator reads them back.
func (b peerBehaviour) dialplanRows(first int) (rows [][]string, want []string) {
	for i, r := range b.rules {
		// match_op 1: a regex; the format's key as attrs, which dialplan refuses as NULL.
		rows = append(rows, []string{strconv.Itoa(first + i), strconv.Itoa(r.dpid), "0", "1", r.regex, "0", r.regex, r.repl, r.key})
		want = append(want, dialplanRow(r.dpid, r.regex, r.repl))
	}
	return rows, want
}

// credTable renders the cred htable, and what Kamailio should then hold, with each value as secretDigest gives it,
// so a check that fails never logs a password.
func (b peerBehaviour) credTable() (content string, want []string) {
	content, _ = htableContent(b.cred)
	for _, k := range slices.Sorted(maps.Keys(b.cred)) {
		want = append(want, k+"="+secretDigest(b.cred[k]))
	}
	return content, want
}

// secretDigestKey is this process's own, so a logged digest can't be checked against guessed passwords.
var secretDigestKey = rand.Text()

// secretDigest stands in for a credential value wherever the operator compares or logs it.
func secretDigest(v string) string {
	mac := hmac.New(sha256.New, []byte(secretDigestKey))
	mac.Write([]byte(v))
	return "hmac:" + hex.EncodeToString(mac.Sum(nil)[:8])
}

// peerCAsOf reads the CA bundle each accepted TLS Peer's caSecretRef names: its ca.crt, which must hold at least one
// certificate. A Peer whose Secret is missing or holds none is in unresolved with the reason; connections to it then
// fail, rather than fall back to the public roots it was pinned away from.
func (r *KamailioClusterReconciler) peerCAsOf(ctx context.Context, peers []*sipv1alpha1.Peer) (map[string][]byte, map[string]string, error) {
	cas := map[string][]byte{}
	unresolved := map[string]string{}
	for _, p := range peers {
		if p.Spec.TLS == nil || p.Spec.TLS.CASecretRef == nil {
			continue
		}
		name := p.Spec.TLS.CASecretRef.Name
		var s corev1.Secret
		if err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: p.Namespace, Name: name}, &s); err != nil {
			if !apierrors.IsNotFound(err) {
				return nil, nil, err
			}
			unresolved[p.Name] = fmt.Sprintf("Secret %s not found", name)
			continue
		}
		if _, err := parseCertificates(s.Data[tlsCAKey]); err != nil || len(s.Data[tlsCAKey]) == 0 {
			unresolved[p.Name] = fmt.Sprintf("Secret %s has no certificates in %s", name, tlsCAKey)
			continue
		}
		cas[p.Name] = s.Data[tlsCAKey]
	}
	return cas, unresolved, nil
}

// peerCredentialsOf reads the credentials each accepted Peer's authSecretRef names. A Peer whose Secret is missing,
// or lacks username or password, gets no credentials, and unresolved says why.
func (r *KamailioClusterReconciler) peerCredentialsOf(ctx context.Context, peers []*sipv1alpha1.Peer) (map[string]peerCredentials, map[string]string, error) {
	creds := map[string]peerCredentials{}
	unresolved := map[string]string{}
	for _, p := range peers {
		ref := p.Spec.AuthSecretRef
		if ref == nil {
			continue
		}
		// Straight from the API server: the cache only holds the operator's own Secrets (cmd/main.go).
		var s corev1.Secret
		if err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: p.Namespace, Name: ref.Name}, &s); err != nil {
			if !apierrors.IsNotFound(err) {
				return nil, nil, err
			}
			unresolved[p.Name] = fmt.Sprintf("Secret %s not found", ref.Name)
			continue
		}
		c := peerCredentials{username: string(s.Data["username"]), password: string(s.Data["password"]), realm: string(s.Data["realm"])}
		var missing []string
		for k, v := range map[string]string{"username": c.username, "password": c.password} {
			if v == "" {
				missing = append(missing, k)
			}
		}
		if len(missing) > 0 {
			slices.Sort(missing)
			unresolved[p.Name] = fmt.Sprintf("Secret %s has no %s", ref.Name, strings.Join(missing, " or "))
			continue
		}
		creds[p.Name] = c
	}
	return creds, unresolved, nil
}
