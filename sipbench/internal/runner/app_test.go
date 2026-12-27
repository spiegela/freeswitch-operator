package runner

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/spiegela/freeswitch-operator/sipbench/internal/fleet"
	"github.com/spiegela/freeswitch-operator/sipbench/internal/scenario"
)

// What mockivr's log says of another call, and of call a's first and later requests.
const (
	appOther = "2026/12/27 10:00:00 INFO request session=s0 bench=run-z step=\"\" digits=\"\" exiting=\"\"\n"
	appFirst = "2026/12/27 10:00:01 INFO request session=s1 bench=run-a step=\"\" digits=\"\" exiting=\"\"\n"
	appNext  = "2026/12/27 10:00:07 INFO request session=s1 bench=\"\" step=digits digits=1234 exiting=\"\"\n"
	appLast  = "2026/12/27 10:00:12 INFO request session=s1 bench=run-a step=done digits=1234 exiting=true\n"
)

func appTimeline(f *fakeFleet) *timeline {
	r := New(Config{Fleet: f, Caps: map[string]bool{}})
	s := &scenario.Scenario{Name: "app", Actions: []scenario.Action{{KillAppOf: "a"}}}
	return newTimeline(r, s, "run", map[string]*callState{"a": newCallState("run-a")}, time.Now())
}

var _ fleet.Fleet = (*fakeFleet)(nil)

func TestKillAppOf(t *testing.T) {
	f := newFakeFleet()
	f.apps = map[string]string{"app-1": appOther, "app-2": appOther + appFirst}
	tl := appTimeline(f)
	if _, err := tl.killApp(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if len(f.deleted) != 1 || f.deleted[0] != "app-2 (now)" {
		t.Fatalf("deleted %v, want app-2, which answered the call's first request", f.deleted)
	}
	f.apps["app-1"] += appNext
	if msg, err := tl.expectAppElsewhere(context.Background(), "a"); err != nil || !strings.HasPrefix(msg, "app-1 answered") {
		t.Errorf("%q %v", msg, err)
	}
}

// With one replica there is none to carry the call on, and killing it would prove nothing.
func TestKillAppOfOnlyReplica(t *testing.T) {
	f := newFakeFleet()
	f.apps = map[string]string{"app-1": appFirst}
	if _, err := appTimeline(f).killApp(context.Background(), "a"); err == nil || len(f.deleted) != 0 {
		t.Errorf("error %v, deleted %v", err, f.deleted)
	}
}

// The last request, sent once the call has ended, doesn't show it went on.
func TestExpectAppElsewhereNotTheLastRequest(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for a request that doesn't come")
	}
	f := newFakeFleet()
	f.apps = map[string]string{"app-1": "", "app-2": appFirst}
	tl := appTimeline(f)
	if _, err := tl.killApp(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	f.apps["app-1"] = appLast
	if msg, err := tl.expectAppElsewhere(context.Background(), "a"); err == nil {
		t.Errorf("passed: %s", msg)
	}
}
