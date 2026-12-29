package controller

import (
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
)

// Kamailio's db_text tables live in one directory per fleet: the operator's ConfigMap (the dispatcher list, the
// permissions address table and db_text's version table) and, for credential tables, a Secret, projected together.
const (
	// addressTableKey is the permissions module's address table, a file in the ConfigMap.
	addressTableKey = "address"
	// peerMatchTableKey is the htable of the rules that tell apart Peers sharing a source (peerMatchTable).
	peerMatchTableKey = "peermatch"
	// versionTableKey is db_text's version table: every table a module reads needs its row.
	versionTableKey = "version"
	// peerGroup is the address group every source is in (allow_source_address("1") in the config).
	peerGroup = "1"
)

// dbtextTable renders one db_text table: its header, then one line per row. Every row ends in a newline, the last
// one included: db_text silently drops a last row without one. An empty value is NULL, which only a column declared
// (…,null) in the header takes; a column that may be empty must be declared so, or the table (and Kamailio with it,
// at start) fails to load.
func dbtextTable(header string, rows [][]string) string {
	var b strings.Builder
	b.WriteString(header + "\n")
	for _, r := range rows {
		vals := make([]string, len(r))
		for i, v := range r {
			vals[i] = dbtextEscape(v)
		}
		b.WriteString(strings.Join(vals, ":") + "\n")
	}
	return b.String()
}

// dbtextEscape escapes db_text's separator and its escape character: an IPv6 address, a SIP URI and an htable key
// (carrier-a::refer) each need it.
var dbtextEscape = strings.NewReplacer(`\`, `\\`, `:`, `\:`).Replace

// versionTable lists each table's version as its module expects it.
func versionTable() string {
	return dbtextTable("id(int,auto) table_name(string) table_version(int)", [][]string{
		{"1", addressTableKey, "6"}, {"2", peerMatchTableKey, "2"}, {"3", routeTableKey, "2"}, {"4", dialplanTableKey, "2"}, {"5", peerTableKey, "2"}, {"6", credTableKey, "2"},
	})
}

// sourceClaim is one tag's sources: a Peer's, or a spec.trustedPeers entry's. A claim with a match shares its sources
// with the other such claims that name the same ones.
type sourceClaim struct {
	tag     string
	sources []netip.Prefix
	match   *sipv1alpha1.PeerMatch
}

// everySource admits every source with no tag: what a fleet with no Peers and no spec.trustedPeers does. The
// permissions module stores a /0 as an exact host, so each family is two halves.
var everySource = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/1"), netip.MustParsePrefix("128.0.0.0/1"),
	netip.MustParsePrefix("::/1"), netip.MustParsePrefix("8000::/1"),
}

// parseSources reads CIDRs (the API validates them) as masked prefixes, and DNS names as the host prefixes of the
// addresses resolved gives them, with duplicates left out. A name not in resolved adds nothing.
func parseSources(sources []string, resolved map[string][]netip.Addr) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(sources))
	for _, c := range sources {
		if p, err := netip.ParsePrefix(c); err == nil {
			out = append(out, p.Masked())
			continue
		}
		for _, a := range resolved[c] {
			out = append(out, netip.PrefixFrom(a, a.BitLen()))
		}
	}
	slices.SortFunc(out, netip.Prefix.Compare)
	return slices.Compact(out)
}

// isDNSName is whether a source is a name rather than a CIDR.
func isDNSName(source string) bool {
	_, err := netip.ParsePrefix(source)
	return err != nil
}

// peerClaims decides whose sources a fleet takes. spec.trustedPeers entries come first, in order, and always get
// theirs (they overlapped freely before Peers existed). Then the Peers, oldest first (by name among equals): a Peer
// with a source overlapping a source already claimed by another tag, unless both say how to tell them apart, is
// left out, and conflicts says why. resolved has the addresses of the DNS names in the Peers' sources.
func peerClaims(trusted []sipv1alpha1.TrustedPeer, peers []sipv1alpha1.Peer, resolved map[string][]netip.Addr) (claims []sourceClaim, conflicts map[string]string) {
	for _, t := range trusted {
		claims = append(claims, sourceClaim{tag: t.Name, sources: parseSources(t.Addresses, nil)})
	}
	peers = slices.Clone(peers)
	slices.SortFunc(peers, func(a, b sipv1alpha1.Peer) int {
		if c := a.CreationTimestamp.Compare(b.CreationTimestamp.Time); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	conflicts = map[string]string{}
	for _, p := range peers {
		c := sourceClaim{tag: p.Name, sources: parseSources(p.Spec.Sources, resolved), match: p.Spec.Match}
		if why := overlap(claims, c); why != "" {
			conflicts[p.Name] = why
			continue
		}
		claims = append(claims, c)
	}
	return claims, conflicts
}

// mediaEncryption is the Peer's spec.media.encryption, None when unset.
func mediaEncryption(p *sipv1alpha1.Peer) sipv1alpha1.MediaEncryption {
	if p.Spec.Media == nil || p.Spec.Media.Encryption == "" {
		return sipv1alpha1.MediaEncryptionNone
	}
	return p.Spec.Media.Encryption
}

// plainMediaPeers are the Peers whose calls can carry plain RTP, by name, and belowMinimum why the fleet refuses those
// of them its minimumEncryption doesn't take.
func plainMediaPeers(media *sipv1alpha1.KamailioMediaSpec, peers []sipv1alpha1.Peer) (plain []sipv1alpha1.PlainMediaPeer, belowMinimum map[string]string) {
	belowMinimum = map[string]string{}
	for i := range peers {
		p := &peers[i]
		enc := mediaEncryption(p)
		if enc == sipv1alpha1.MediaEncryptionRequired {
			continue
		}
		reason := ""
		if p.Spec.Media != nil {
			reason = p.Spec.Media.PlainRTPReason
		}
		plain = append(plain, sipv1alpha1.PlainMediaPeer{Name: p.Name, Encryption: enc, Reason: reason})
		if reason == "" && media != nil && media.MinimumEncryption == sipv1alpha1.MinimumEncryptionRequired {
			belowMinimum[p.Name] = "the cluster's spec.media.minimumEncryption is Required and spec.media.encryption is " + string(enc) +
				": set it to Required, or say in spec.media.plainRTPReason why this peer may send plain RTP"
		}
	}
	slices.SortFunc(plain, func(a, b sipv1alpha1.PlainMediaPeer) int { return strings.Compare(a.Name, b.Name) })
	return plain, belowMinimum
}

// overlap describes the first source of c that overlaps another tag's in claims and can't be shared, or is empty.
// Two claims share a source when both have a match, name the same CIDR (Kamailio takes the first subnet a source
// is in, so a source in two different ones would only ever reach one set of rules), and their rules differ.
func overlap(claims []sourceClaim, c sourceClaim) string {
	for _, other := range claims {
		if other.tag == c.tag {
			continue
		}
		for _, s := range c.sources {
			for _, o := range other.sources {
				if !s.Overlaps(o) {
					continue
				}
				first := fmt.Sprintf("source %s overlaps %s, which %s claimed first", s, o, other.tag)
				switch {
				case c.match == nil && other.match == nil:
					return first
				case c.match == nil || other.match == nil:
					return first + "; Peers that share sources each need spec.match"
				case s != o:
					return first + "; Peers that share sources must name the same CIDRs"
				case sameRule(c.match, other.match):
					return first + ", with a spec.match that picks out the same requests"
				}
			}
		}
	}
	return ""
}

// sameRule is whether two matches can pick out the same request first: the same header and value, or a called
// number prefix in common. (A header rule and a number rule don't: headers are checked first.)
func sameRule(a, b *sipv1alpha1.PeerMatch) bool {
	if a.Header != nil && b.Header != nil {
		return strings.EqualFold(a.Header.Name, b.Header.Name) && a.Header.Value == b.Header.Value
	}
	return slices.ContainsFunc(a.CalledNumbers, func(n string) bool { return slices.Contains(b.CalledNumbers, n) })
}

// sharedTag is the address table's tag for a source Peers share: the key of its rules in the peermatch htable.
// Named by the CIDR, so a key never names another source's rules, even between the two tables' reloads.
func sharedTag(p netip.Prefix) string { return "~" + p.String() }

// addressTable renders the permissions address table from the claims, and the rows Kamailio should then hold, as
// addressRows gives them. With no claims every source is taken, untagged, as before any peer was configured. A
// source Peers share is one row, tagged sharedTag.
func addressTable(claims []sourceClaim) (content string, want []string) {
	if len(claims) == 0 {
		claims = []sourceClaim{{sources: everySource}}
	}
	var rows [][]string
	seen := map[string]bool{}
	for _, c := range claims {
		for _, s := range c.sources {
			tag := c.tag
			if c.match != nil {
				tag = sharedTag(s)
			}
			row := addressRow(s.Addr().String(), s.Bits(), tag)
			if seen[row] {
				continue
			}
			seen[row] = true
			rows = append(rows, []string{strconv.Itoa(len(rows) + 1), peerGroup, s.Addr().String(), strconv.Itoa(s.Bits()), "0", tag})
			want = append(want, row)
		}
	}
	slices.Sort(want)
	return dbtextTable("id(int,auto) grp(int) ip_addr(string) mask(int) port(int) tag(string,null)", rows), want
}

// peerMatchTable renders the peermatch htable: for each shared source (keyed by sharedTag), the header names its
// Peers' rules read (<tag>::h::<i>, from 0), each header value's Peer (<tag>::hv::<name>::<value>) and each called
// number prefix's Peer (<tag>::n::<prefix>). Kamailio's route[SHARED_PEER] reads them. want is what Kamailio should
// then hold, as "<key>=<value>".
func peerMatchTable(claims []sourceClaim) (content string, want []string) {
	entries := map[string]string{}
	headers := map[string][]string{}
	for _, c := range claims {
		if c.match == nil {
			continue
		}
		for _, s := range c.sources {
			pool := sharedTag(s)
			if h := c.match.Header; h != nil {
				if !slices.Contains(headers[pool], h.Name) {
					headers[pool] = append(headers[pool], h.Name)
				}
				entries[pool+"::hv::"+h.Name+"::"+h.Value] = c.tag
			}
			for _, n := range c.match.CalledNumbers {
				entries[pool+"::n::"+n] = c.tag
			}
		}
	}
	for pool, names := range headers {
		for i, n := range names {
			entries[pool+"::h::"+strconv.Itoa(i)] = n
		}
	}
	return htableContent(entries)
}

// addressRow is one source as the operator compares what Kamailio holds: "<address>/<bits> <tag>".
func addressRow(addr string, bits int, tag string) string {
	return fmt.Sprintf("%s/%d %s", addr, bits, tag)
}
