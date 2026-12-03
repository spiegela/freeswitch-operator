package runner

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/spiegela/freeswitch-operator/sipbench/internal/scenario"
)

func TestPeersAppliedAndRemovedWithNoRestart(t *testing.T) {
	ff := &fakeFleet{proxyPods: map[string]string{"proxy-kamailio-0": "uid a, 0 restarts"}}
	r := New(Config{Fleet: ff})
	ps, msg, err := r.applyPeers(context.Background(), nil, []scenario.Peer{{Name: "carrier", Sources: []string{"192.0.2.0/24"}}}, false)
	if err != nil || !strings.Contains(msg, "[carrier] loaded") {
		t.Fatalf("apply: %q, %v", msg, err)
	}
	if got := ff.peers["carrier"]; len(got) != 1 || got[0] != "192.0.2.0/24" {
		t.Fatalf("peer sources %v", got)
	}
	if msg, err = ps.remove(context.Background()); err != nil || len(ff.peers) != 0 {
		t.Fatalf("remove: %q, %v, left %v", msg, err, ff.peers)
	}
	if msg, err = ps.remove(context.Background()); msg != "" || err != nil {
		t.Fatal("removing twice (an action, then the cleanup) does nothing the second time")
	}
}

func TestPeersFailWhenKamailioRestarts(t *testing.T) {
	ff := &fakeFleet{proxyPods: map[string]string{"proxy-kamailio-0": "uid a, 0 restarts"}, restartOnPeers: true}
	r := New(Config{Fleet: ff})
	_, _, err := r.applyPeers(context.Background(), nil, []scenario.Peer{{Name: "carrier", Sources: []string{"192.0.2.0/24"}}}, false)
	if err == nil || !strings.Contains(err.Error(), "restarted, rolled or was replaced") {
		t.Fatalf("a Kamailio restart for a Peer must fail the scenario: %v", err)
	}
}

func TestPeersByNameFollowTheName(t *testing.T) {
	ff := &fakeFleet{proxyPods: map[string]string{"proxy-kamailio-0": "uid a, 0 restarts"}}
	r := New(Config{Fleet: ff})
	ctx := context.Background()
	m := &scenario.PeerMatch{CalledNumbers: []string{"+1555"}}
	ps, msg, err := r.applyPeers(ctx, []scenario.Name{{Name: "carrier-dns", Addresses: []string{"192.0.2.10"}}},
		[]scenario.Peer{{Name: "carrier", Sources: []string{"carrier-dns", "198.51.100.0/24"}, Match: m}}, false)
	if err != nil || !strings.Contains(msg, "carrier 192.0.2.10/32") {
		t.Fatalf("apply: %q, %v", msg, err)
	}
	if got := ff.peers["carrier"]; !slices.Equal(got, []string{"carrier-dns.bench.svc.cluster.local", "198.51.100.0/24"}) || ff.matches["carrier"] != m {
		t.Fatalf("peer %v match %v", got, ff.matches["carrier"])
	}
	if msg, err := ps.moveName(ctx, &scenario.Name{Name: "carrier-dns", Addresses: []string{"192.0.2.11"}}); err != nil || !strings.Contains(msg, "moved carrier-dns to [192.0.2.11]") {
		t.Fatalf("move: %q, %v", msg, err)
	}
	if _, err := ps.remove(ctx); err != nil || len(ff.names) != 0 {
		t.Fatalf("remove: %v, names left %v", err, ff.names)
	}
}
