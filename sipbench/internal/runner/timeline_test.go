package runner

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spiegela/freeswitch-operator/sipbench/internal/fleet"
	"github.com/spiegela/freeswitch-operator/sipbench/internal/scenario"
	"github.com/spiegela/freeswitch-operator/sipbench/internal/uas"
)

// fakeFleet is a fleet whose status the test scripts. Evicting a pod marks it Draining.
type fakeFleet struct {
	mu sync.Mutex
	// peers are the Peers that exist, by name; proxyPods is what ProxyPods answers, and restartOnPeers, when set,
	// changes it the moment a Peer is applied, as a Kamailio that restarted for it would.
	peers   map[string][]string
	matches map[string]any
	// routes are the SIPRoutes that exist, by name, with their rules; routeConditions is what RouteConditions answers.
	routes          map[string][]map[string]any
	routeConditions map[string]map[string]map[string]string
	names           map[string][]string // served DNS names (SetName), by name
	proxyPods       map[string]string
	restartOnPeers  bool
	status          fleet.Status
	cordoned        map[string]bool
	evicted         []string
	rolls           []string
	cms             map[string]map[string]string
	// next, when set, replaces status on each read, letting a test move the fleet along.
	next  func(n int, s fleet.Status) fleet.Status
	reads int
	// external is each pod's external address annotation.
	external map[string]string
	// execDenied refuses fsctl crash, as a runner without pods/exec is refused: FreeSWITCH keeps running.
	execDenied bool
	// blackouts are the nodes taken dark, and until when; deleted, the pods deleted.
	blackouts map[string]fakeBlackout
	deleted   []string
	// restarts counts each pod's FreeSWITCH restarts (an fsctl crash adds one); execs are the commands run, as
	// "pod: command"; recoverOut is what the recovery on start wrote in a pod that restarted ("" for nothing).
	restarts   map[string]int32
	execs      []string
	recoverOut string
	// spare is the node a pod deleted at once comes back on, Active; moveAddress, when set, is the external
	// address it comes back with.
	spare       string
	moveAddress string
	// unfenced are the nodes unfenced.
	unfenced []string
	// proxies hold the edge's address, in turn: the first whose node isn't dark holds it.
	proxies []fleet.ProxyPod
	// draining are the pods deleted gracefully, whose drain has started.
	draining map[string]bool
	// failovers are the pods the runner asked the operator to fail over; each comes back on spare, as one deleted
	// at once does, having recovered its calls.
	failovers []string
	// podTimes are what PodTimes reports, by pod.
	podTimes map[string]fleet.PodTimes
	// apps are the IVR application's ready replicas, and each one's log.
	apps map[string]string
}

type fakeBlackout struct {
	node  string
	until time.Time
}

func newFakeFleet() *fakeFleet {
	return &fakeFleet{
		status: fleet.Status{Generation: 1, ObservedGeneration: 1, Want: 3, Ready: 3, Updated: 3, CurrentRevision: "old", UpdateRevision: "old",
			Members: []fleet.Member{
				{Pod: "edge-0", Node: "n0", Address: "127.0.0.1", State: "Active", Revision: "old"},
				{Pod: "edge-1", Node: "n1", Address: "10.0.0.1", State: "Active", Revision: "old"},
				{Pod: "edge-2", Node: "n2", Address: "10.0.0.2", State: "Active", Revision: "old"},
			}},
		cordoned: map[string]bool{},
		cms:      map[string]map[string]string{"profiles": {"trunks.xml": `<param name="sip-port" value="5060"/>`}},
	}
}

func (f *fakeFleet) Name() string { return "telephony/edge" }

func (f *fakeFleet) ProxyHolding(context.Context, string) (fleet.ProxyPod, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.proxies {
		if !slices.ContainsFunc(slices.Collect(maps.Values(f.blackouts)), func(b fakeBlackout) bool { return b.node == p.Node }) {
			return p, true, nil
		}
	}
	return fleet.ProxyPod{}, false, nil
}

func (f *fakeFleet) PodTimes(_ context.Context, pod string) (fleet.PodTimes, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.podTimes[pod], nil
}

func (f *fakeFleet) Status(context.Context) (fleet.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.next != nil {
		f.reads++
		f.status = f.next(f.reads, f.status)
	}
	s := f.status
	s.Members = append([]fleet.Member(nil), s.Members...)
	return s, nil
}

func (f *fakeFleet) Cordon(_ context.Context, node string, on bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cordoned[node] = on
	return nil
}

func (f *fakeFleet) Evict(_ context.Context, pod string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.evicted = append(f.evicted, pod)
	for i := range f.status.Members {
		if f.status.Members[i].Pod == pod {
			f.status.Members[i].State = "Draining"
			f.status.Ready--
		}
	}
	return nil
}

func (f *fakeFleet) Roll(_ context.Context, v string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rolls = append(f.rolls, v)
	return nil
}

func (f *fakeFleet) ConfigMapKey(_ context.Context, name, key string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cms[name][key], nil
}

func (f *fakeFleet) SetConfigMapKey(_ context.Context, name, key, value string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cms[name][key] = value
	return nil
}

func (f *fakeFleet) ExternalAddresses(context.Context) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.external), nil
}

// StartBlackout takes the node dark at once: the pod reports having started long enough ago that the runner
// counts the node dark straight away.
func (f *fakeFleet) StartSender(context.Context, string, string, string, string, string) (string, error) {
	return "", errors.New("fakeFleet: no sender pods")
}

func (f *fakeFleet) StartBlackout(_ context.Context, node string, d time.Duration, image string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if image == "" {
		return "", errors.New("no image")
	}
	if f.blackouts == nil {
		f.blackouts = map[string]fakeBlackout{}
	}
	pod := fmt.Sprintf("sipbench-blackout-%d", len(f.blackouts))
	f.blackouts[pod] = fakeBlackout{node: node, until: time.Now().Add(d)}
	return pod, nil
}

func (f *fakeFleet) Blackout(_ context.Context, pod string) (fleet.BlackoutState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.blackouts[pod]
	if !ok {
		return fleet.BlackoutState{}, fmt.Errorf("no pod %s", pod)
	}
	st := fleet.BlackoutState{Phase: "Running", StartedAt: time.Now().Add(-fleet.BlackoutDelay - 2*time.Second)}
	if time.Now().After(b.until) {
		st.Phase = "Succeeded"
	}
	return st, nil
}

func (f *fakeFleet) Unfence(_ context.Context, node string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unfenced = append(f.unfenced, node)
	return false, nil
}

func (f *fakeFleet) NodeReady(_ context.Context, node string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, b := range f.blackouts {
		if b.node == node && time.Now().Before(b.until) {
			return false, nil
		}
	}
	return true, nil
}

func (f *fakeFleet) ReadyPods(context.Context, string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Sorted(maps.Keys(f.apps)), nil
}

func (f *fakeFleet) PodLog(_ context.Context, pod string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if log, ok := f.apps[pod]; ok {
		return log, nil
	}
	return "dark eth0\nrestored eth0\n", nil
}

func (f *fakeFleet) DeletePod(_ context.Context, pod string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, pod)
	if f.draining == nil {
		f.draining = map[string]bool{}
	}
	f.draining[pod] = true
	return nil
}

func (f *fakeFleet) DeletePodNow(_ context.Context, pod string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, pod+" (now)")
	delete(f.apps, pod)
	for i, m := range f.status.Members {
		if m.Pod == pod && f.spare != "" {
			f.status.Members[i].Node, f.status.Members[i].State, f.status.Members[i].Address = f.spare, "Active", "10.0.0.9"
			if f.moveAddress != "" {
				f.external[pod] = f.moveAddress
			}
		}
	}
	return nil
}

func (f *fakeFleet) RequestFailover(ctx context.Context, pod string) error {
	f.mu.Lock()
	f.failovers = append(f.failovers, pod)
	// The operator's graceful delete has the drain stop FreeSWITCH without hanging up, and the replacement recover.
	if f.restarts == nil {
		f.restarts = map[string]int32{}
	}
	f.restarts[pod]++
	f.mu.Unlock()
	return f.DeletePodNow(ctx, pod)
}

func (f *fakeFleet) Exec(_ context.Context, pod, container string, cmd ...string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// fsCLI wraps fs_cli in sh for the event socket's password; record it as the fs_cli command it runs.
	if len(cmd) == 5 && slices.Equal(cmd, fsCLI(cmd[4])) {
		cmd = []string{"fs_cli", "-x", cmd[4]}
	}
	line := strings.Join(cmd, " ")
	f.execs = append(f.execs, pod+": "+line)
	switch {
	case container != fleet.FreeswitchContainer:
		return "", fmt.Errorf("no container %s", container)
	case line == "fs_cli -x fsctl crash":
		if f.execDenied {
			return "", errors.New(`pods "` + pod + `" is forbidden: cannot create resource "pods/exec"`)
		}
		if f.restarts == nil {
			f.restarts = map[string]int32{}
		}
		f.restarts[pod]++
		return "", errors.New("command terminated with exit code 1")
	case line == readRecoveredCmd:
		if f.restarts[pod] == 0 {
			return "", nil
		}
		return f.recoverOut, nil
	case line == "fs_cli -x sofia recover flush":
		return "Flushing recovery database.\n", nil
	case line == "true":
		if f.execDenied {
			return "", errors.New(`pods "` + pod + `" is forbidden: cannot create resource "pods/exec"`)
		}
		return "", nil
	case line == "test -e "+drainMarker:
		if !f.draining[pod] {
			return "", errors.New("command terminated with exit code 1")
		}
		return "", nil
	}
	return "", fmt.Errorf("unexpected command %q", line)
}

func (f *fakeFleet) Container(_ context.Context, pod, _ string) (fleet.ContainerState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fleet.ContainerState{Restarts: f.restarts[pod], Ready: true, Running: true}, nil
}

func (f *fakeFleet) RecoversCalls(context.Context) (bool, error) { return true, nil }

func (f *fakeFleet) PeerAvailable(context.Context, string) (map[string]string, error) {
	return nil, nil
}

func (f *fakeFleet) ApplySecret(context.Context, string, map[string]string) error { return nil }
func (f *fakeFleet) RenewCertificate(context.Context) error                       { return nil }

func (f *fakeFleet) DeleteSecret(context.Context, string) error { return nil }

func (f *fakeFleet) ApplyPeer(_ context.Context, name string, sources []string, match, _ any, _ map[string]any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.peers == nil {
		f.peers, f.matches = map[string][]string{}, map[string]any{}
	}
	f.peers[name], f.matches[name] = sources, match
	if f.restartOnPeers {
		f.proxyPods = map[string]string{"proxy-kamailio-0": "restarted"}
	}
	return nil
}

func (f *fakeFleet) ApplyRoute(_ context.Context, name string, rules []map[string]any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.routes == nil {
		f.routes = map[string][]map[string]any{}
	}
	f.routes[name] = rules
	return nil
}

func (f *fakeFleet) DeleteRoute(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.routes, name)
	return nil
}

func (f *fakeFleet) RoutesLoaded(_ context.Context, present, absent []string) (bool, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range present {
		if _, ok := f.routes[r]; !ok {
			return false, "no route " + r, nil
		}
	}
	for _, r := range absent {
		if _, ok := f.routes[r]; ok {
			return false, "route " + r + " remains", nil
		}
	}
	return true, "", nil
}

func (f *fakeFleet) RouteConditions(_ context.Context, name string) (map[string]map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.routeConditions[name], nil
}

func (f *fakeFleet) DeletePeer(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.peers, name)
	return nil
}

func (f *fakeFleet) SetName(_ context.Context, name string, addrs []string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.names == nil {
		f.names = map[string][]string{}
	}
	f.names[name] = addrs
	return name + ".bench.svc.cluster.local", nil
}

func (f *fakeFleet) DeleteName(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.names, name)
	return nil
}

// holds is whether the fake's tables name e: a Peer, or "<tag> <address>/<bits>", one of its sources or an address
// of a name among them.
func (f *fakeFleet) holds(e string) bool {
	tag, src, row := strings.Cut(e, " ")
	sources, ok := f.peers[tag]
	if !ok || !row {
		return ok
	}
	for _, s := range sources {
		if s == src || slices.Contains(f.names[strings.TrimSuffix(s, ".bench.svc.cluster.local")], strings.TrimSuffix(src, "/32")) {
			return true
		}
	}
	return false
}

func (f *fakeFleet) PeersLoaded(_ context.Context, present, absent []string) (bool, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range present {
		if !f.holds(p) {
			return false, "no " + p, nil
		}
	}
	for _, p := range absent {
		if f.holds(p) {
			return false, "still " + p, nil
		}
	}
	return true, "", nil
}

func (f *fakeFleet) ProxyPods(context.Context) (map[string]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.proxyPods), nil
}

// readRecoveredCmd is how the runner reads what a pod's recovery on start wrote.
const readRecoveredCmd = "/bin/sh -c cat " + recoveredFile + " 2>/dev/null || true"

const longRoute = `
detectHz: [600, 1000]
holdMs: 10000
routes:
  long:
    steps:
      - answer: {}
      - tone: {hz: 1000, ms: 20000}
`

func withFleet(r *Runner, f fleet.Fleet) *Runner {
	r.cfg.Fleet = f
	r.cfg.Caps["fleet"] = true
	if recovers, _ := f.RecoversCalls(context.Background()); recovers {
		r.cfg.Caps[scenario.CallRecoveryCapability] = true
	}
	return r
}

// The drain drill in miniature: the call's pod is found from the mock's record, its node cordoned and the pod
// evicted; once the pod drains the call is hung up, keeping audio both ways throughout.
func TestTimelineDrainsTheCallsNode(t *testing.T) {
	if testing.Short() {
		t.Skip("places real calls over loopback")
	}
	f := newFakeFleet()
	r := withFleet(startMock(t, longRoute), f)
	res := runScenario(t, r, `
name: drain
requires: [mock, fleet]
calls:
  - id: a
    to: long
    steps:
      - tone: {hz: 600, ms: 20000}
    expect:
      status: 200
      tonesHeard: [1000]
      maxAudioGapMs: 300
      endedBy: local
      backend: {tonesHeard: [600], maxAudioGapMs: 300, endedBy: remote}
actions:
  - {name: drained, afterAnswered: a, afterMs: 300, drainNodeOf: a}
  - {waitMember: {of: a, state: Draining, timeoutMs: 2000}}
  - {afterMs: 1000, hangup: a}
  - {afterEnded: a, uncordon: {}}
`)
	if len(f.evicted) != 1 || f.evicted[0] != "edge-0" {
		t.Errorf("evicted %v, want edge-0 (the pod at the call's source)", f.evicted)
	}
	if on, seen := f.cordoned["n0"]; !seen || on {
		t.Errorf("n0 should have been cordoned, then uncordoned: %v", f.cordoned)
	}
	if len(res.Timeline) != 4 {
		t.Errorf("timeline:\n  %s", strings.Join(res.Timeline, "\n  "))
	}
	if len(res.Calls) == 1 && (res.Calls[0].Error != "" || res.Calls[0].Backend[0].Source == "") {
		t.Errorf("call: error %q, backend source %q", res.Calls[0].Error, res.Calls[0].Backend[0].Source)
	}
}

// A failing action stops the timeline, hangs up the calls rather than letting them run out, and the cleanup
// still puts the config back.
func TestTimelineFailureHangsUpAndRestores(t *testing.T) {
	if testing.Short() {
		t.Skip("places real calls over loopback")
	}
	f := newFakeFleet()
	f.next = func(_ int, s fleet.Status) fleet.Status { s.UpdateRevision = "new"; return s }
	r := withFleet(startMock(t, longRoute), f)
	s, err := scenario.Parse([]byte(`
name: broken
requires: [mock, fleet]
calls:
  - {id: a, to: long, steps: [{tone: {hz: 600, ms: 20000}}], expect: {status: 200}}
actions:
  - {afterAnswered: a, breakConfig: {configMap: profiles, key: trunks.xml, match: 'value="[0-9]+"', with: 'value="5061"'}}
  - {waitFleetCurrent: {timeoutMs: 600}}
`))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	res := r.Run(context.Background(), s)
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("took %s: the call should have been hung up when the timeline failed", took)
	}
	if res.Status != statusFail || !strings.Contains(strings.Join(res.Failures, "\n"), "fleet not current") {
		t.Errorf("got %s: %v", res.Status, res.Failures)
	}
	if got := f.cms["profiles"]["trunks.xml"]; got != `<param name="sip-port" value="5060"/>` {
		t.Errorf("config not restored: %s", got)
	}
}

func rollingFleet(advance bool) *fakeFleet {
	f := newFakeFleet()
	f.next = func(n int, s fleet.Status) fleet.Status {
		s.UpdateRevision, s.Updated, s.Ready = "new", 1, 2
		s.Members[2].Revision, s.Members[2].State = "new", "Starting"
		if advance && n > 3 {
			s.Updated = 2
			s.Members[1].Revision = "new"
		}
		return s
	}
	return f
}

func TestRollStuck(t *testing.T) {
	tl := newTimeline(withFleet(New(Config{Caps: map[string]bool{}}), rollingFleet(false)), &scenario.Scenario{Name: "x"}, "k", nil, time.Now())
	detail, err := tl.rollStuck(context.Background(), &scenario.RollStuck{ForMs: 1200})
	if err != nil || !strings.Contains(detail, "stuck at edge-2") {
		t.Errorf("stuck roll: %q %v", detail, err)
	}

	tl = newTimeline(withFleet(New(Config{Caps: map[string]bool{}}), rollingFleet(true)), &scenario.Scenario{Name: "x"}, "k", nil, time.Now())
	if _, err := tl.rollStuck(context.Background(), &scenario.RollStuck{ForMs: 3000}); err == nil || !strings.Contains(err.Error(), "went past its first pod") {
		t.Errorf("a roll that moves on should fail: %v", err)
	}
}

func TestCrossChecks(t *testing.T) {
	calls := []scenario.Call{
		{ID: "a"},
		{ID: "b", Expect: scenario.Expect{Backend: &scenario.EndExpect{OtherNodeThan: "a"}}},
	}
	rec := func(src string) []uas.Call { return []uas.Call{{Source: src}} }
	if out := crossChecks(calls, []CallResult{{Backend: rec("10.0.0.1:5080")}, {Backend: rec("10.0.0.2:5080")}}); len(out) != 0 {
		t.Errorf("different nodes: %v", out)
	}
	if out := crossChecks(calls, []CallResult{{Backend: rec("10.0.0.1:5080")}, {Backend: rec("10.0.0.1:5080")}}); len(out) != 1 {
		t.Errorf("same node should fail: %v", out)
	}
	if out := crossChecks(calls, []CallResult{{Backend: rec("10.0.0.1:5080")}, {}}); len(out) != 1 {
		t.Errorf("no record should fail: %v", out)
	}
}

// A node taken dark: the call's node goes NotReady, comes back Ready once the blackout ends, and the blackout pod
// is seen to finish, its log noted, and deleted.
func TestTimelineBlacksOutTheCallsNode(t *testing.T) {
	if testing.Short() {
		t.Skip("places real calls over loopback")
	}
	f := newFakeFleet()
	// Once the node is dark, the operator fails edge-0 over to the spare, n3.
	f.next = func(_ int, s fleet.Status) fleet.Status {
		if len(f.blackouts) > 0 {
			s.Members[0].Node = "n3"
		}
		return s
	}
	r := withFleet(startMock(t, longRoute), f)
	r.cfg.BlackoutImage = "sipbench:test"
	r.cfg.Caps[scenario.BlackoutCapability] = true
	res := runScenario(t, r, `
name: dark
requires: [mock, fleet, node-blackout]
calls:
  - id: a
    to: long
    steps:
      - tone: {hz: 600, ms: 20000}
    expect: {status: 200}
actions:
  - {afterAnswered: a, afterMs: 300, blackoutNodeOf: {of: a, forMs: 1500}}
  - {waitNode: {of: a, state: NotReady, timeoutMs: 1000}}
  - {waitFailover: {of: a, timeoutMs: 1000}}
  - {waitNode: {of: a, state: Ready, timeoutMs: 3000}}
  - {hangup: a}
`)
	if len(f.unfenced) != 1 || f.unfenced[0] != "n0" {
		t.Errorf("unfenced %v, want the dark node n0 once it was back", f.unfenced)
	}
	if len(f.blackouts) != 1 || f.blackouts["sipbench-blackout-0"].node != "n0" {
		t.Errorf("blackouts %v, want one on n0 (the node at the call's source)", f.blackouts)
	}
	if len(f.deleted) != 1 || f.deleted[0] != "sipbench-blackout-0" {
		t.Errorf("deleted %v, want the blackout pod", f.deleted)
	}
	tl := strings.Join(res.Timeline, "\n  ")
	for _, want := range []string{"n0 is dark for 1.5s", "node n0 (call a) is NotReady", "failed over from n0 to n3", "node n0 (call a) is Ready",
		"blackout sipbench-blackout-0 on n0: restored eth0"} {
		if !strings.Contains(tl, want) {
			t.Errorf("timeline lacks %q:\n  %s", want, tl)
		}
	}
	if res.Status == statusFail {
		t.Errorf("failed: %v", res.Failures)
	}
}

// Without an image to run, a blackout fails the timeline rather than skipping silently.
// The active Kamailio's node goes dark, and the standby takes the edge's address over.
func TestTimelineProxyBlackout(t *testing.T) {
	if testing.Short() {
		t.Skip("places real calls over loopback")
	}
	f := newFakeFleet()
	f.proxies = []fleet.ProxyPod{{Pod: "proxy-kamailio-0", Node: "p0", Ready: true}, {Pod: "proxy-kamailio-1", Node: "p1", Ready: true}}
	r := withFleet(startMock(t, longRoute), f)
	r.cfg.BlackoutImage = "sipbench:test"
	r.cfg.Caps[scenario.BlackoutCapability] = true
	r.cfg.Caps[scenario.ProxyStandbyCapability] = true
	res := runScenario(t, r, `
name: proxy-dark
requires: [mock, fleet, node-blackout, proxy-standby]
calls:
  - id: a
    to: long
    steps:
      - tone: {hz: 600, ms: 20000}
    expect: {status: 200}
actions:
  - {afterAnswered: a, afterMs: 300, blackoutProxy: {forMs: 1500}}
  - {waitProxyTakeover: {timeoutMs: 1000}}
  - {hangup: a}
`)
	if len(f.blackouts) != 1 || f.blackouts["sipbench-blackout-0"].node != "p0" {
		t.Errorf("blackouts %v, want one on p0 (the active Kamailio's node)", f.blackouts)
	}
	tl := strings.Join(res.Timeline, "\n  ")
	for _, want := range []string{"Kamailio proxy-kamailio-0 holds 127.0.0.1; p0 is dark for 1.5s", "Kamailio proxy-kamailio-1 on p1 holds 127.0.0.1 and is ready"} {
		if !strings.Contains(tl, want) {
			t.Errorf("timeline lacks %q:\n  %s", want, tl)
		}
	}
	if res.Status == statusFail {
		t.Errorf("failed: %v", res.Failures)
	}
}

func TestTimelineBlackoutNeedsAnImage(t *testing.T) {
	if testing.Short() {
		t.Skip("places real calls over loopback")
	}
	f := newFakeFleet()
	r := withFleet(startMock(t, longRoute), f)
	r.cfg.Caps[scenario.BlackoutCapability] = true
	s, err := scenario.Parse([]byte(`
name: dark
requires: [mock, fleet, node-blackout]
calls:
  - {id: a, to: long, steps: [{tone: {hz: 600, ms: 20000}}], expect: {status: 200}}
actions:
  - {afterAnswered: a, blackoutNodeOf: {of: a, forMs: 1000}}
`))
	if err != nil {
		t.Fatal(err)
	}
	res := r.Run(context.Background(), s)
	if res.Status != statusFail || !strings.Contains(strings.Join(res.Failures, "\n"), "-blackout-image") {
		t.Errorf("got %s: %v", res.Status, res.Failures)
	}
}

func TestParseRecovered(t *testing.T) {
	for out, want := range map[string]int{
		"Recovered 2 call(s)\n\n":  2,
		"Recovered 12 call(s)\n":   12,
		"No calls to recover.\n\n": 0,
	} {
		if got, err := parseRecovered(out); err != nil || got != want {
			t.Errorf("parseRecovered(%q) = %d, %v; want %d", out, got, err, want)
		}
	}
	if _, err := parseRecovered("-ERR no reply\n"); err == nil {
		t.Error("parseRecovered took an error for an answer")
	}
}

const crashRecoverScenario = `
name: crash
requires: [mock, fleet, call-recovery]
calls:
  - id: a
    to: long
    steps:
      - tone: {hz: 600, ms: 20000}
    expect: {status: 200}
actions:
  - {afterAnswered: a, afterMs: 300, crashFreeswitchOf: a}
  - {expectRecovered: a}
  - {hangup: a}
`

// A crash restarts the call's FreeSWITCH; a recovery on start there that took its one call's two legs passes.
func TestTimelineCrashesAndRecovers(t *testing.T) {
	if testing.Short() {
		t.Skip("places real calls over loopback")
	}
	f := newFakeFleet()
	f.external = map[string]string{"edge-0": "192.0.2.10"}
	f.recoverOut = "Recovered 2 call(s)\nstarted=1000 profiles=2000 done=2500\n" // with the hook's times line
	r := withFleet(startMock(t, longRoute), f)
	res := runScenario(t, r, crashRecoverScenario)
	want := []string{"edge-0: fs_cli -x fsctl crash", "edge-0: " + readRecoveredCmd}
	if fmt.Sprint(f.execs) != fmt.Sprint(want) {
		t.Errorf("ran %q, want %q", f.execs, want)
	}
	tl := strings.Join(res.Timeline, "\n  ")
	for _, s := range []string{"crashed its FreeSWITCH, which restarted (restart 1)", "the recovery on start in edge-0 took 2 call legs: call(s) a"} {
		if !strings.Contains(tl, s) {
			t.Errorf("timeline lacks %q:\n  %s", s, tl)
		}
	}
	if res.Status == statusFail {
		t.Errorf("failed: %v", res.Failures)
	}
}

// A recovery that takes more than its own node's calls (other nodes' too) fails the scenario.
func TestTimelineRecoverTakingOtherNodesCallsFails(t *testing.T) {
	if testing.Short() {
		t.Skip("places real calls over loopback")
	}
	f := newFakeFleet()
	f.external = map[string]string{"edge-0": "192.0.2.10"}
	f.recoverOut = "Recovered 6 call(s)\n"
	r := withFleet(startMock(t, longRoute), f)
	s, err := scenario.Parse([]byte(crashRecoverScenario))
	if err != nil {
		t.Fatal(err)
	}
	res := r.Run(context.Background(), s)
	if res.Status != statusFail || !strings.Contains(strings.Join(res.Failures, "\n"), "took 6 call legs, want 2") {
		t.Errorf("got %s: %v", res.Status, res.Failures)
	}
}

const moveScenario = `
name: move
requires: [mock, fleet, spare-node, call-recovery]
calls:
  - id: a
    to: long
    steps:
      - tone: {hz: 600, ms: 20000}
    expect: {status: 200}
  - id: b
    to: long
    steps:
      - tone: {hz: 600, ms: 20000}
    expect: {status: 200}
actions:
  - {afterAnswered: b, afterMs: 300, moveFreeswitchOf: a}
  - {expectRecovered: a}
  - {hangup: a}
  - {hangup: b}
`

// A move cordons the call's node, deletes the pod gracefully, crashes FreeSWITCH once its drain has started (so the
// kubelet doesn't restart it in place, where it would recover the calls itself), deletes the pod at once, and waits
// for the replacement to take calls on the spare node with the same address, which recovered the calls on start.
func TestTimelineMovesToASpareAndRecovers(t *testing.T) {
	if testing.Short() {
		t.Skip("places real calls over loopback")
	}
	f := newFakeFleet()
	f.recoverOut = "Recovered 4 call(s)\n"
	f.spare = "n3"
	f.external = map[string]string{"edge-0": "192.0.2.10"}
	r := withFleet(startMock(t, longRoute), f)
	r.cfg.Caps[scenario.SpareNodeCapability] = true
	res := runScenario(t, r, moveScenario)
	want := []string{"edge-0: true", "edge-0: test -e " + drainMarker, "edge-0: fs_cli -x fsctl crash", "edge-0: " + readRecoveredCmd}
	if fmt.Sprint(f.execs) != fmt.Sprint(want) {
		t.Errorf("ran %q, want %q", f.execs, want)
	}
	if fmt.Sprint(f.deleted) != "[edge-0 edge-0 (now)]" {
		t.Errorf("deleted %q, want edge-0 gracefully, then at once", f.deleted)
	}
	if f.cordoned["n0"] {
		t.Error("n0 left cordoned")
	}
	tl := strings.Join(res.Timeline, "\n  ")
	for _, s := range []string{"cordoned it, deleted the pod and crashed FreeSWITCH under its drain; its replacement takes calls on n3, with the same external address \"192.0.2.10\"",
		"the recovery on start in edge-0 took 4 call legs: call(s) a, b"} {
		if !strings.Contains(tl, s) {
			t.Errorf("timeline lacks %q:\n  %s", s, tl)
		}
	}
	if res.Status == statusFail {
		t.Errorf("failed: %v", res.Failures)
	}
}

// failOverOf annotates the call's pod for the operator to fail it over; the replacement recovers the call on the
// spare, and the operator's fence on the call's node is lifted when the scenario ends.
func TestTimelineFailOverOf(t *testing.T) {
	if testing.Short() {
		t.Skip("places real calls over loopback")
	}
	f := newFakeFleet()
	f.recoverOut = "Recovered 2 call(s)\n"
	f.spare = "n3"
	f.external = map[string]string{"edge-0": "192.0.2.10"}
	r := withFleet(startMock(t, longRoute), f)
	r.cfg.Caps[scenario.SpareNodeCapability] = true
	res := runScenario(t, r, `
name: fail-over
requires: [mock, fleet, spare-node, call-recovery]
calls:
  - id: a
    to: long
    steps:
      - tone: {hz: 600, ms: 20000}
    expect: {status: 200}
actions:
  - {afterAnswered: a, afterMs: 300, failOverOf: a}
  - waitFailover: {of: a, timeoutMs: 5000}
  - {expectRecovered: a}
  - {hangup: a}
`)
	if fmt.Sprint(f.failovers) != "[edge-0]" || len(f.execs) != 1 {
		t.Errorf("failovers %q, execs %q: want edge-0 annotated, and nothing run in it but reading its recovery", f.failovers, f.execs)
	}
	if !slices.Contains(f.unfenced, "n0") {
		t.Errorf("unfenced %q, want n0", f.unfenced)
	}
	tl := strings.Join(res.Timeline, "\n  ")
	for _, s := range []string{"call a is on edge-0 on n0; asked the operator to fail it over", "failed over from n0 to n3"} {
		if !strings.Contains(tl, s) {
			t.Errorf("timeline lacks %q:\n  %s", s, tl)
		}
	}
	if res.Status == statusFail {
		t.Errorf("failed: %v", res.Failures)
	}
}

// A replacement with another address would run other profiles and recover nothing of the moved pod's: the move
// fails.
func TestTimelineMoveToAnotherAddressFails(t *testing.T) {
	if testing.Short() {
		t.Skip("places real calls over loopback")
	}
	f := newFakeFleet()
	f.spare, f.moveAddress = "n3", "192.0.2.11"
	f.external = map[string]string{"edge-0": "192.0.2.10"}
	r := withFleet(startMock(t, longRoute), f)
	r.cfg.Caps[scenario.SpareNodeCapability] = true
	s, err := scenario.Parse([]byte(moveScenario))
	if err != nil {
		t.Fatal(err)
	}
	res := r.Run(context.Background(), s)
	if res.Status != statusFail || !strings.Contains(strings.Join(res.Failures, "\n"), `holds "192.0.2.11", not "192.0.2.10"`) {
		t.Errorf("got %s: %v", res.Status, res.Failures)
	}
	// The crashed FreeSWITCH's rows are under the old address's profiles, which a flush in the replacement can't
	// reach: none is run, and the timeline says the rows stay.
	if want := []string{"edge-0: true", "edge-0: test -e " + drainMarker, "edge-0: fs_cli -x fsctl crash"}; fmt.Sprint(f.execs) != fmt.Sprint(want) {
		t.Errorf("ran %q, want %q", f.execs, want)
	}
	if tl := strings.Join(res.Timeline, "\n"); !strings.Contains(tl, `cleanup: edge-0's calls stay in the recovery table under profiles named for 192.0.2.10`) {
		t.Errorf("timeline:\n%s", tl)
	}
}

// A replacement that recovered nothing on start leaves the crashed FreeSWITCH's calls in the table: cleanup flushes
// them in the replacement, which runs the same profiles.
func TestTimelineMoveWithoutRecoveryFlushes(t *testing.T) {
	if testing.Short() {
		t.Skip("places real calls over loopback")
	}
	f := newFakeFleet()
	f.spare = "n3"
	f.external = map[string]string{"edge-0": "192.0.2.10"}
	r := withFleet(startMock(t, longRoute), f)
	r.cfg.Caps[scenario.SpareNodeCapability] = true
	runScenario(t, r, strings.Replace(moveScenario, "  - {expectRecovered: a}\n", "", 1))
	if want := []string{"edge-0: true", "edge-0: test -e " + drainMarker, "edge-0: fs_cli -x fsctl crash", "edge-0: " + readRecoveredCmd, "edge-0: fs_cli -x sofia recover flush"}; fmt.Sprint(f.execs) != fmt.Sprint(want) {
		t.Errorf("ran %q, want %q", f.execs, want)
	}
}

// A crash that never happens (the runner may not exec) says why, and a move then deletes nothing: deleting the pod
// would stop FreeSWITCH gracefully and hang its calls up.
func TestTimelineCrashThatDoesntHappenFails(t *testing.T) {
	if testing.Short() {
		t.Skip("places real calls over loopback")
	}
	defer func(d time.Duration) { crashSeen = d }(crashSeen)
	crashSeen = time.Second
	for _, tc := range []struct{ name, scenario string }{{"crash", crashRecoverScenario}, {"move", moveScenario}} {
		f := newFakeFleet()
		f.spare, f.execDenied = "n3", true
		f.external = map[string]string{"edge-0": "192.0.2.10"}
		r := withFleet(startMock(t, longRoute), f)
		r.cfg.Caps[scenario.SpareNodeCapability] = true
		s, err := scenario.Parse([]byte(tc.scenario))
		if err != nil {
			t.Fatal(err)
		}
		res := r.Run(context.Background(), s)
		want := "didn't crash"
		if tc.name == "move" {
			want = "can't run commands in edge-0"
		}
		if got := strings.Join(res.Failures, "\n"); res.Status != statusFail || !strings.Contains(got, want) || !strings.Contains(got, "forbidden") {
			t.Errorf("%s: got %s: %v", tc.name, res.Status, res.Failures)
		}
		if len(f.deleted) != 0 || slices.ContainsFunc(f.execs, func(e string) bool { return strings.Contains(e, "flush") }) {
			t.Errorf("%s: acted on a crash that didn't happen: deleted %q, ran %q", tc.name, f.deleted, f.execs)
		}
	}
}

// A recovery whose answer can't be read isn't known to have run: cleanup still flushes the pod's rows.
func TestTimelineUnreadableRecoverStillFlushes(t *testing.T) {
	if testing.Short() {
		t.Skip("places real calls over loopback")
	}
	f := newFakeFleet()
	f.recoverOut = "-ERR no reply\n"
	f.external = map[string]string{"edge-0": "192.0.2.10"}
	r := withFleet(startMock(t, longRoute), f)
	s, err := scenario.Parse([]byte(crashRecoverScenario))
	if err != nil {
		t.Fatal(err)
	}
	res := r.Run(context.Background(), s)
	if res.Status != statusFail {
		t.Errorf("got %s", res.Status)
	}
	if want := "edge-0: fs_cli -x sofia recover flush"; !slices.Contains(f.execs, want) {
		t.Errorf("ran %q, want %q among them", f.execs, want)
	}
}

// A pod with no external address can't be moved: there would be nothing to check its replacement against.
func TestTimelineMoveWithoutAnAddressFails(t *testing.T) {
	if testing.Short() {
		t.Skip("places real calls over loopback")
	}
	f := newFakeFleet()
	f.spare = "n3"
	r := withFleet(startMock(t, longRoute), f)
	r.cfg.Caps[scenario.SpareNodeCapability] = true
	s, err := scenario.Parse([]byte(moveScenario))
	if err != nil {
		t.Fatal(err)
	}
	res := r.Run(context.Background(), s)
	if res.Status != statusFail || !strings.Contains(strings.Join(res.Failures, "\n"), "has no external address") {
		t.Errorf("got %s: %v", res.Status, res.Failures)
	}
	if len(f.execs) != 0 || len(f.deleted) != 0 {
		t.Errorf("acted anyway: ran %q, deleted %q", f.execs, f.deleted)
	}
}

// A recovery on start the scenario doesn't check has still taken the rows: cleanup flushes nothing, which would only
// drop what it recovered.
func TestTimelineRecoveryOnStartNeedsNoFlush(t *testing.T) {
	if testing.Short() {
		t.Skip("places real calls over loopback")
	}
	f := newFakeFleet()
	f.spare = "n3"
	f.recoverOut = "Recovered 4 call(s)"
	f.external = map[string]string{"edge-0": "192.0.2.10"}
	r := withFleet(startMock(t, longRoute), f)
	r.cfg.Caps[scenario.SpareNodeCapability] = true
	res := runScenario(t, r, strings.Replace(moveScenario, "  - {expectRecovered: a}\n", "", 1))
	if want := []string{"edge-0: true", "edge-0: test -e " + drainMarker, "edge-0: fs_cli -x fsctl crash", "edge-0: " + readRecoveredCmd}; fmt.Sprint(f.execs) != fmt.Sprint(want) {
		t.Errorf("ran %q, want %q", f.execs, want)
	}
	if tl := strings.Join(res.Timeline, "\n"); !strings.Contains(tl, "cleanup: edge-0 recovered its calls on start (Recovered 4 call(s)): nothing to flush") {
		t.Errorf("timeline:\n%s", tl)
	}
}

// A recovery on start that didn't run fails the check with the hook's reason, and cleanup flushes the rows it left;
// one that wrote nothing at all fails once the wait is up.
func TestTimelineRecoveryThatDidntRunFails(t *testing.T) {
	if testing.Short() {
		t.Skip("places real calls over loopback")
	}
	defer func(d time.Duration) { recoveredWait = d }(recoveredWait)
	recoveredWait = time.Second
	for _, tc := range []struct{ out, want string }{
		{"skipped: SIP profile backend is not named for this pod's address (NAME-192-0-2-10); calls not recovered",
			"the recovery on start in edge-0 didn't run: SIP profile backend is not named"},
		{"", "edge-0 recovered nothing on start within 1s"},
	} {
		f := newFakeFleet()
		f.recoverOut = tc.out
		f.external = map[string]string{"edge-0": "192.0.2.10"}
		r := withFleet(startMock(t, longRoute), f)
		s, err := scenario.Parse([]byte(crashRecoverScenario))
		if err != nil {
			t.Fatal(err)
		}
		res := r.Run(context.Background(), s)
		if res.Status != statusFail || !strings.Contains(strings.Join(res.Failures, "\n"), tc.want) {
			t.Errorf("%q: got %s: %v", tc.out, res.Status, res.Failures)
		}
		if want := "edge-0: fs_cli -x sofia recover flush"; !slices.Contains(f.execs, want) {
			t.Errorf("%q: ran %q, want %q among them", tc.out, f.execs, want)
		}
	}
}
