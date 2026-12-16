package runner

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spiegela/freeswitch-operator/sipbench/internal/scenario"
)

func TestPeersAppliedAndRemovedWithNoRestart(t *testing.T) {
	ff := &fakeFleet{proxyPods: map[string]string{"proxy-kamailio-0": "uid a, 0 restarts"}}
	r := New(Config{Fleet: ff})
	ps, err := r.createPeers(context.Background(), nil, []scenario.Peer{{Name: "carrier", Sources: []string{"192.0.2.0/24"}}}, false)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := ps.loaded(context.Background())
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
	ps, err := r.createPeers(context.Background(), nil, []scenario.Peer{{Name: "carrier", Sources: []string{"192.0.2.0/24"}}}, false)
	if err != nil {
		t.Fatal(err)
	}
	_, err = ps.loaded(context.Background())
	if err == nil || !strings.Contains(err.Error(), "restarted, rolled or was replaced") {
		t.Fatalf("a Kamailio restart for a Peer must fail the scenario: %v", err)
	}
}

func TestPeersByNameFollowTheName(t *testing.T) {
	ff := &fakeFleet{proxyPods: map[string]string{"proxy-kamailio-0": "uid a, 0 restarts"}}
	r := New(Config{Fleet: ff})
	ctx := context.Background()
	m := &scenario.PeerMatch{CalledNumbers: []string{"+1555"}}
	ps, err := r.createPeers(ctx, []scenario.Name{{Name: "carrier-dns", Addresses: []string{"192.0.2.10"}}},
		[]scenario.Peer{{Name: "carrier", Sources: []string{"carrier-dns", "198.51.100.0/24"}, Match: m}}, false)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := ps.loaded(ctx)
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

func TestRoutesAppliedCheckedAndRemoved(t *testing.T) {
	ff := &fakeFleet{proxyPods: map[string]string{"proxy-kamailio-0": "uid a, 0 restarts"},
		routeConditions: map[string]map[string]map[string]string{"newer": {"proxy": {"Conflicted": "False"}}}}
	r := New(Config{Fleet: ff})
	rule := map[string]any{"matches": []any{map[string]any{"number": map[string]any{"prefix": "+1555"}}},
		"backendRefs": []any{map[string]any{"name": scenario.RouteBackendFleet}, map[string]any{"name": "other"}}}
	rs, msg, wrong, err := r.applyRoutes(context.Background(), []scenario.SIPRoute{
		{Name: "older", Rules: []map[string]any{rule}},
		{Name: "newer", Rules: []map[string]any{rule}, Expect: map[string]string{"Conflicted": "True"}},
	})
	if err != nil || !strings.Contains(msg, "[older newer] loaded") {
		t.Fatalf("apply: %q, %v", msg, err)
	}
	refs := ff.routes["older"][0]["backendRefs"].([]any)
	if refs[0].(map[string]any)["name"] == scenario.RouteBackendFleet || refs[1].(map[string]any)["name"] != "other" {
		t.Errorf("backendRefs %v: fleet should name the run's FreeswitchCluster, others stay", refs)
	}
	if rule["backendRefs"].([]any)[0].(map[string]any)["name"] != scenario.RouteBackendFleet {
		t.Error("the scenario's own rules must not change")
	}
	if !slices.Equal(wrong, []string{`route newer on proxy: Conflicted is "False", want "True"`}) {
		t.Errorf("wrong %v", wrong)
	}
	if err := rs.remove(context.Background()); err != nil || len(ff.routes) != 0 {
		t.Fatalf("remove: %v, left %v", err, ff.routes)
	}
	if msg, err := rs.gone(context.Background()); err != nil || !strings.Contains(msg, "removed SIPRoutes [older newer]") {
		t.Fatalf("gone: %q, %v", msg, err)
	}
}

// edgeWaits records what exists each time the runner waits for the Peers to load or go.
type edgeWaits struct {
	*fakeFleet
	seen []string
}

func (f *edgeWaits) PeersLoaded(ctx context.Context, present, absent []string) (bool, string, error) {
	f.seen = append(f.seen, fmt.Sprintf("%d peers, %d routes", len(f.peers), len(f.routes)))
	return f.fakeFleet.PeersLoaded(ctx, present, absent)
}

// Each wait costs a table reload, so Peers and routes must share one, both when created and when removed.
func TestPeersAndRoutesShareOneWait(t *testing.T) {
	ff := &edgeWaits{fakeFleet: &fakeFleet{proxyPods: map[string]string{"proxy-kamailio-0": "uid a, 0 restarts"}}}
	r := New(Config{Fleet: ff})
	s := &scenario.Scenario{Peers: []scenario.Peer{{Name: "carrier", Sources: []string{"192.0.2.0/24"}}},
		Routes: []scenario.SIPRoute{{Name: "in"}}}
	tl := newTimeline(r, s, "key", nil, time.Now())
	if err := r.startEdge(context.Background(), s, tl); err != nil {
		t.Fatal(err)
	}
	tl.cleanup()
	if len(tl.failures) > 0 || !slices.Equal(ff.seen, []string{"1 peers, 1 routes", "0 peers, 0 routes"}) {
		t.Fatalf("waits %q, failures %v", ff.seen, tl.failures)
	}
}
