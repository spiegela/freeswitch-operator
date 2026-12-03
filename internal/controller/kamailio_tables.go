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
	return dbtextTable("id(int,auto) table_name(string) table_version(int)", [][]string{{"1", addressTableKey, "6"}})
}

// sourceClaim is one tag's sources: a Peer's, or a spec.trustedPeers entry's.
type sourceClaim struct {
	tag     string
	sources []netip.Prefix
}

// everySource admits every source with no tag: what a fleet with no Peers and no spec.trustedPeers does. The
// permissions module stores a /0 as an exact host, so each family is two halves.
var everySource = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/1"), netip.MustParsePrefix("128.0.0.0/1"),
	netip.MustParsePrefix("::/1"), netip.MustParsePrefix("8000::/1"),
}

// parseSources reads CIDRs (the API validates them) as masked prefixes; one that doesn't parse is left out.
func parseSources(cidrs []string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		if p, err := netip.ParsePrefix(c); err == nil {
			out = append(out, p.Masked())
		}
	}
	return out
}

// peerClaims decides whose sources a fleet takes. spec.trustedPeers entries come first, in order, and always get
// theirs (they overlapped freely before Peers existed). Then the Peers, oldest first (by name among equals): a Peer
// with a source overlapping a source already claimed by another tag is left out, and conflicts says why.
func peerClaims(trusted []sipv1alpha1.TrustedPeer, peers []sipv1alpha1.Peer) (claims []sourceClaim, conflicts map[string]string) {
	for _, t := range trusted {
		claims = append(claims, sourceClaim{tag: t.Name, sources: parseSources(t.Addresses)})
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
		c := sourceClaim{tag: p.Name, sources: parseSources(p.Spec.Sources)}
		if why := overlap(claims, c); why != "" {
			conflicts[p.Name] = why
			continue
		}
		claims = append(claims, c)
	}
	return claims, conflicts
}

// overlap describes the first source of c that overlaps another tag's in claims, or is empty.
func overlap(claims []sourceClaim, c sourceClaim) string {
	for _, other := range claims {
		if other.tag == c.tag {
			continue
		}
		for _, s := range c.sources {
			for _, o := range other.sources {
				if s.Overlaps(o) {
					return fmt.Sprintf("source %s overlaps %s, which %s claimed first", s, o, other.tag)
				}
			}
		}
	}
	return ""
}

// addressTable renders the permissions address table from the claims, and the rows Kamailio should then hold, as
// addressRows gives them. With no claims every source is taken, untagged, as before any peer was configured.
func addressTable(claims []sourceClaim) (content string, want []string) {
	if len(claims) == 0 {
		claims = []sourceClaim{{sources: everySource}}
	}
	var rows [][]string
	for _, c := range claims {
		for _, s := range c.sources {
			rows = append(rows, []string{strconv.Itoa(len(rows) + 1), peerGroup, s.Addr().String(), strconv.Itoa(s.Bits()), "0", c.tag})
			want = append(want, addressRow(s.Addr().String(), s.Bits(), c.tag))
		}
	}
	slices.Sort(want)
	return dbtextTable("id(int,auto) grp(int) ip_addr(string) mask(int) port(int) tag(string,null)", rows), slices.Compact(want)
}

// addressRow is one source as the operator compares what Kamailio holds: "<address>/<bits> <tag>".
func addressRow(addr string, bits int, tag string) string {
	return fmt.Sprintf("%s/%d %s", addr, bits, tag)
}
