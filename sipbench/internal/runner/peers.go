package runner

import (
	"context"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"strconv"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"

	"github.com/spiegela/freeswitch-operator/sipbench/internal/scenario"
)

// peersWait bounds how long every Kamailio may take to load a change to its Peers: the operator waits for the
// kubelet (reloadDelaySeconds) before it reloads, then reloads every 10 s until each pod holds the table.
const peersWait = 3 * time.Minute

// peerSet is a scenario's Peers while they exist.
type peerSet struct {
	r       *Runner
	peers   []scenario.Peer
	removed bool
}

// applyPeers creates the scenario's Peers and waits until every Kamailio has loaded them, failing if one restarted
// or rolled meanwhile. "runner" in a Peer's sources is the runner's address as the edge sees it, which the runner
// learns before the Peers exist, while the edge still answers it.
func (r *Runner) applyPeers(ctx context.Context, peers []scenario.Peer) (*peerSet, string, error) {
	f := r.cfg.Fleet
	var self string
	tags := make([]string, 0, len(peers))
	for _, p := range peers {
		tags = append(tags, p.Name)
	}
	before, err := f.ProxyPods(ctx)
	if err != nil {
		return nil, "", err
	}
	set := &peerSet{r: r, peers: peers}
	for _, p := range peers {
		sources := make([]string, 0, len(p.Sources))
		for _, s := range p.Sources {
			if s == scenario.PeerSourceRunner {
				if self == "" {
					if self, err = r.sourceSeen(ctx); err != nil {
						return nil, "", fmt.Errorf("learning the runner's address as the edge sees it: %w", err)
					}
				}
				s = self
			}
			sources = append(sources, s)
		}
		if err := f.ApplyPeer(ctx, p.Name, sources); err != nil {
			return set, "", fmt.Errorf("creating Peer %s: %w", p.Name, err)
		}
	}
	took, err := r.waitPeers(ctx, before, tags, nil)
	if err != nil {
		return set, "", err
	}
	return set, fmt.Sprintf("Peers %v loaded by every Kamailio in %s, with no restart or roll (runner seen as %s)", tags, took.Round(time.Second), orNone([]string{self})), nil
}

// remove deletes the Peers, once, and waits until every Kamailio has loaded the change.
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
	}
	took, err := ps.r.waitPeers(ctx, before, nil, tags)
	if err != nil {
		return "", err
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
			return 0, fmt.Errorf("Kamailio didn't load the Peers within %s: %s", peersWait, detail)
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
	host, portS, err := net.SplitHostPort(r.cfg.Edge)
	if err != nil {
		return "", err
	}
	port, _ := strconv.Atoi(portS)
	ua, err := sipgo.NewUA(sipgo.WithUserAgent("sipbench"))
	if err != nil {
		return "", err
	}
	defer func() { _ = ua.Close() }()
	client, err := sipgo.NewClient(ua)
	if err != nil {
		return "", err
	}
	req := sip.NewRequest(sip.OPTIONS, sip.Uri{Scheme: "sip", Host: host, Port: port})
	octx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	res, err := client.Do(octx, req)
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
