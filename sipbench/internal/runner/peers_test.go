package runner

import (
	"context"
	"strings"
	"testing"

	"github.com/spiegela/freeswitch-operator/sipbench/internal/scenario"
)

func TestPeersAppliedAndRemovedWithNoRestart(t *testing.T) {
	ff := &fakeFleet{proxyPods: map[string]string{"proxy-kamailio-0": "uid a, 0 restarts"}}
	r := New(Config{Fleet: ff})
	ps, msg, err := r.applyPeers(context.Background(), []scenario.Peer{{Name: "carrier", Sources: []string{"192.0.2.0/24"}}})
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
	_, _, err := r.applyPeers(context.Background(), []scenario.Peer{{Name: "carrier", Sources: []string{"192.0.2.0/24"}}})
	if err == nil || !strings.Contains(err.Error(), "restarted, rolled or was replaced") {
		t.Fatalf("a Kamailio restart for a Peer must fail the scenario: %v", err)
	}
}
