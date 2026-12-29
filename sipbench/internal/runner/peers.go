package runner

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/spiegela/freeswitch-operator/sipbench/internal/fleet"
	"github.com/spiegela/freeswitch-operator/sipbench/internal/scenario"
)

// peersWait bounds how long every Kamailio may take to load a change to its Peers: the operator waits for the
// kubelet (reloadDelaySeconds) before it reloads, then reloads every 10 s until each pod holds the table.
const peersWait = 3 * time.Minute

// peerSet is a scenario's Peers, and the DNS names it serves them, while they exist.
type peerSet struct {
	r       *Runner
	peers   []scenario.Peer
	names   map[string][]string // each name's addresses, as served now
	self    string              // the runner's address as the edge sees it, once learnt
	eps     endpoints           // the Peers' destinations, served by the runner
	removed bool

	created time.Time
	before  map[string]string // the Kamailio pods before the Peers existed
	present []string          // what every Kamailio's tables must name once they have loaded the Peers
	uris    map[string]string // the Peers' endpoints' URIs
}

// startPeers creates the scenario's Peers, if it has any, for the timeline to remove when it ends. They aren't loaded
// until loaded returns.
func (r *Runner) startPeers(ctx context.Context, s *scenario.Scenario, tl *timeline) error {
	if len(s.Peers) == 0 {
		return nil
	}
	learnSelf := slices.ContainsFunc(s.Actions, func(a scenario.Action) bool {
		return a.MoveName != nil && slices.Contains(a.MoveName.Addresses, scenario.PeerSourceRunner)
	})
	ps, err := r.createPeers(ctx, s.Names, s.Peers, learnSelf)
	tl.peers = ps
	return err
}

// createPeers serves the scenario's names and creates its Peers, for loaded to wait for. "runner" in a Peer's sources
// or a name's addresses is the runner's address as the edge sees it, which the runner learns before the Peers exist,
// while the edge still answers it; learnSelf learns it then for a later action too (a moveName to the runner), when
// the edge may no longer answer.
func (r *Runner) createPeers(ctx context.Context, names []scenario.Name, peers []scenario.Peer, learnSelf bool) (*peerSet, error) {
	f := r.cfg.Fleet
	before, err := f.ProxyPods(ctx)
	if err != nil {
		return nil, err
	}
	set := &peerSet{r: r, peers: peers, names: map[string][]string{}, created: time.Now(), before: before}
	if learnSelf {
		if _, err := set.addresses(ctx, []string{scenario.PeerSourceRunner}); err != nil {
			return set, err
		}
	}
	fqdns := map[string]string{}
	for _, n := range names {
		addrs, err := set.addresses(ctx, n.Addresses)
		if err != nil {
			return set, err
		}
		fqdn, err := f.SetName(ctx, n.Name, addrs)
		if err != nil {
			return set, fmt.Errorf("serving name %s: %w", n.Name, err)
		}
		set.names[n.Name], fqdns[n.Name] = addrs, fqdn
	}
	eps, uris, err := r.startEndpoints(&scenario.Scenario{Peers: peers})
	if err != nil {
		return set, err
	}
	set.eps, r.endpoints = eps, eps
	present := make([]string, 0, len(peers))
	if slices.ContainsFunc(peers, trustsRunnerCA) {
		if err := f.ApplySecret(ctx, scenario.RunnerCASecret, map[string]string{"ca.crt": string(r.ca.pem)}); err != nil {
			return set, fmt.Errorf("creating the runner's CA Secret: %w", err)
		}
	}
	for _, p := range peers {
		present = append(present, p.Name)
		sources := make([]string, 0, len(p.Sources))
		for _, s := range p.Sources {
			switch {
			case s == scenario.PeerSourceRunner:
				self, err := set.addresses(ctx, []string{s})
				if err != nil {
					return set, err
				}
				a := netip.MustParseAddr(self[0])
				s = netip.PrefixFrom(a, a.BitLen()).String()
			case s == scenario.PeerEndpointMock:
				addr, _, err := mockAddr(r.cfg.MockSIP)
				if err != nil {
					return set, err
				}
				a, err := netip.ParseAddr(addr)
				if err != nil {
					return set, fmt.Errorf("the mock backend's address %q: %w", addr, err)
				}
				s = netip.PrefixFrom(a, a.BitLen()).String()
			case s == scenario.PeerEndpointTarget:
				host, err := localHostToward(r.cfg.Edge)
				if err != nil {
					return set, err
				}
				a, err := netip.ParseAddr(host)
				if err != nil {
					return set, fmt.Errorf("the target's address %q: %w", host, err)
				}
				s = netip.PrefixFrom(a, a.BitLen()).String()
			case fqdns[s] != "":
				for _, a := range set.names[s] {
					present = append(present, p.Name+" "+a+"/32")
				}
				s = fqdns[s]
			}
			sources = append(sources, s)
		}
		var match any
		if p.Match != nil {
			match = p.Match
		}
		var dests []map[string]any
		for _, d := range p.Destinations {
			dest := map[string]any{"uri": uris[d.Endpoint]}
			if d.HealthCheck != nil {
				dest["healthCheck"] = *d.HealthCheck
			}
			dests = append(dests, dest)
		}
		var destinations any
		if dests != nil {
			destinations = dests
		}
		behaviour, err := applyPeerAuth(ctx, f, p)
		if err != nil {
			return set, err
		}
		if err := f.ApplyPeer(ctx, p.Name, sources, match, destinations, behaviour); err != nil {
			return set, fmt.Errorf("creating Peer %s: %w", p.Name, err)
		}
	}
	set.present, set.uris = present, uris
	return set, nil
}

// loaded waits until every Kamailio has loaded the Peers, failing if one restarted or rolled since before they existed.
func (ps *peerSet) loaded(ctx context.Context) (string, error) {
	if _, err := ps.r.waitPeers(ctx, ps.before, ps.present, nil); err != nil {
		return "", err
	}
	what := ps.present
	if len(ps.uris) > 0 {
		what = append(slices.Clone(what), fmt.Sprintf("destinations %v", ps.uris))
	}
	return fmt.Sprintf("Peers %v loaded by every Kamailio in %s, with no restart or roll (runner seen as %s)", what, time.Since(ps.created).Round(time.Second), orNone([]string{ps.self})), nil
}

// applyPeerAuth creates the Secret with a Peer's credentials, if it has any, and returns the Peer's further spec
// fields: numbers, hosts, refer, referAtEdge, callerName, maxCalls, allowedDestinations, transport, tls, media and
// authSecretRef.
func applyPeerAuth(ctx context.Context, f fleet.Fleet, p scenario.Peer) (map[string]any, error) {
	spec := map[string]any{}
	if p.Numbers != nil {
		spec["numbers"] = p.Numbers
	}
	if p.Hosts != nil {
		spec["hosts"] = p.Hosts
	}
	if p.Refer != "" {
		spec["refer"] = p.Refer
	}
	if p.ReferAtEdge != nil {
		spec["referAtEdge"] = p.ReferAtEdge
	}
	if p.CallerName != "" {
		spec["callerName"] = p.CallerName
	}
	if p.MaxCalls != nil {
		spec["maxCalls"] = *p.MaxCalls
	}
	if p.AllowedDestinations != nil {
		spec["allowedDestinations"] = p.AllowedDestinations
	}
	if p.Transport != "" {
		spec["transport"] = p.Transport
	}
	if p.TLS != nil {
		spec["tls"] = p.TLS
	}
	if p.Media != nil {
		spec["media"] = p.Media
	}
	if a := p.Auth; a != nil {
		data := map[string]string{"username": a.Username, "password": a.Password}
		if a.Realm != "" {
			data["realm"] = a.Realm
		}
		if err := f.ApplySecret(ctx, peerAuthSecret(p.Name), data); err != nil {
			return nil, fmt.Errorf("creating Peer %s's credentials: %w", p.Name, err)
		}
		spec["authSecretRef"] = map[string]any{"name": peerAuthSecret(p.Name)}
	}
	return spec, nil
}

// trustsRunnerCA reports whether the Peer's tls.caSecretRef is the runner's CA.
func trustsRunnerCA(p scenario.Peer) bool {
	ref, _ := p.TLS["caSecretRef"].(map[string]any)
	return ref["name"] == scenario.RunnerCASecret
}

// peerAuthSecret names the Secret with a Peer's credentials.
func peerAuthSecret(peer string) string { return peer + "-auth" }

// addresses replaces "runner" among addrs with the runner's address as the edge sees it.
func (ps *peerSet) addresses(ctx context.Context, addrs []string) ([]string, error) {
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if a == scenario.PeerSourceRunner {
			if ps.self == "" {
				self, err := ps.r.sourceSeen(ctx)
				if err != nil {
					return nil, fmt.Errorf("learning the runner's address as the edge sees it: %w", err)
				}
				ps.self = netip.MustParsePrefix(self).Addr().String()
			}
			a = ps.self
		}
		out = append(out, a)
	}
	return out, nil
}

// moveName gives a served name new addresses and waits until every Kamailio holds each Peer naming it at those, and
// at none of the old ones.
func (ps *peerSet) moveName(ctx context.Context, n *scenario.Name) (string, error) {
	f := ps.r.cfg.Fleet
	before, err := f.ProxyPods(ctx)
	if err != nil {
		return "", err
	}
	addrs, err := ps.addresses(ctx, n.Addresses)
	if err != nil {
		return "", err
	}
	if _, err := f.SetName(ctx, n.Name, addrs); err != nil {
		return "", fmt.Errorf("moving name %s: %w", n.Name, err)
	}
	var present, absent []string
	for _, p := range ps.peers {
		if !slices.Contains(p.Sources, n.Name) {
			continue
		}
		for _, a := range addrs {
			present = append(present, p.Name+" "+a+"/32")
		}
		for _, a := range ps.names[n.Name] {
			if !slices.Contains(addrs, a) {
				absent = append(absent, p.Name+" "+a+"/32")
			}
		}
	}
	ps.names[n.Name] = addrs
	took, err := ps.r.waitPeers(ctx, before, present, absent)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("moved %s to %v; every Kamailio followed it in %s, with no restart or roll", n.Name, addrs, took.Round(time.Second)), nil
}

// remove deletes the Peers and the names it served, once, and waits until every Kamailio has loaded the change.
func (ps *peerSet) remove(ctx context.Context) (string, error) {
	if ps == nil || ps.removed {
		return "", nil
	}
	ps.removed = true
	f := ps.r.cfg.Fleet
	before, err := f.ProxyPods(ctx)
	if err != nil {
		return "", err
	}
	tags := make([]string, 0, len(ps.peers))
	for _, p := range ps.peers {
		tags = append(tags, p.Name)
		if err := f.DeletePeer(ctx, p.Name); err != nil {
			return "", fmt.Errorf("deleting Peer %s: %w", p.Name, err)
		}
		if p.Auth != nil {
			if err := f.DeleteSecret(ctx, peerAuthSecret(p.Name)); err != nil {
				return "", fmt.Errorf("deleting Peer %s's credentials: %w", p.Name, err)
			}
		}
	}
	if slices.ContainsFunc(ps.peers, trustsRunnerCA) {
		if err := f.DeleteSecret(ctx, scenario.RunnerCASecret); err != nil {
			return "", fmt.Errorf("deleting the runner's CA Secret: %w", err)
		}
	}
	for _, n := range slices.Sorted(maps.Keys(ps.names)) {
		if err := f.DeleteName(ctx, n); err != nil {
			return "", fmt.Errorf("removing name %s: %w", n, err)
		}
	}
	took, err := ps.r.waitPeers(ctx, before, nil, tags)
	ps.eps.stop()
	if err != nil {
		return "", err
	}
	// Checked once the Peers are gone: Kamailio probes a destination until then.
	if fails := ps.eps.probeFailures(); len(fails) > 0 {
		return "", errors.New(strings.Join(fails, "; "))
	}
	return fmt.Sprintf("removed Peers %v; every Kamailio loaded the change in %s, with no restart or roll", tags, took.Round(time.Second)), nil
}

// waitPeers waits until every Kamailio holds a permissions table with present's tags and none of absent's, then
// checks no Kamailio pod was replaced, rolled or restarted since before.
func (r *Runner) waitPeers(ctx context.Context, before map[string]string, present, absent []string) (time.Duration, error) {
	f := r.cfg.Fleet
	start := time.Now()
	wctx, cancel := context.WithTimeout(ctx, peersWait)
	defer cancel()
	var detail string
	for {
		ok, d, err := f.PeersLoaded(wctx, present, absent)
		if err == nil && ok {
			break
		}
		if err != nil {
			d = err.Error()
		}
		detail = d
		select {
		case <-wctx.Done():
			return 0, fmt.Errorf("not every Kamailio loaded the Peers within %s: %s", peersWait, detail)
		case <-time.After(2 * time.Second):
		}
	}
	took := time.Since(start)
	after, err := f.ProxyPods(ctx)
	if err != nil {
		return took, err
	}
	if !maps.Equal(before, after) {
		return took, fmt.Errorf("a Kamailio pod restarted, rolled or was replaced: before %v, after %v", before, after)
	}
	return took, nil
}

// sourceSeen is the runner's address as the edge sees it, as a host prefix: the received parameter on the top Via of
// the edge's answer to an OPTIONS (Kamailio adds it when the source differs from what the Via names), else the
// runner's own address.
func (r *Runner) sourceSeen(ctx context.Context) (string, error) {
	res, err := r.optionsResponse(ctx)
	if err != nil {
		return "", err
	}
	addr := ""
	if via := res.Via(); via != nil {
		addr = via.Host
		if v, ok := via.Params.Get("received"); ok && v != "" {
			addr = v
		}
	}
	a, err := netip.ParseAddr(addr)
	if err != nil {
		return "", fmt.Errorf("the edge's answer names no address for the runner (Via %v)", res.Via())
	}
	return netip.PrefixFrom(a, a.BitLen()).String(), nil
}
