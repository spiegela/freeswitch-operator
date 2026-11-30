package runner

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/spiegela/freeswitch-operator/sipbench/internal/fleet"
	"github.com/spiegela/freeswitch-operator/sipbench/internal/scenario"
	"github.com/spiegela/freeswitch-operator/sipbench/internal/uas"
)

// A failover's breakdown puts every step recorded in time order, and expect.audioBack times the later end's audio
// from the failover's start and from the node going dark.
func TestFailoverPhasesAndAudioBack(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	at := func(s float64) time.Time { return t0.Add(time.Duration(s * float64(time.Second))) }
	tl := &timeline{
		darkAt: at(0),
		failover: &fleet.Failover{Pod: "edge-0", PodUID: "old", SignalsSince: at(-1), FailedAt: at(14),
			StartedAt: at(14), PodDeletedAt: at(14)},
		podTimes:  fleet.PodTimes{UID: "new", Created: at(15), Scheduled: at(15), AddressReady: at(16), Started: at(17), Ready: at(26)},
		recovered: parseRecoveryTimes(fmt.Sprintf("started=%d profiles=%d done=%d", at(17).UnixMilli(), at(22.5).UnixMilli(), at(23).UnixMilli())),
	}
	call := scenario.Call{ID: "a", Expect: scenario.Expect{TonesHeard: []float64{1000},
		Backend:   &scenario.EndExpect{TonesHeard: []float64{600}},
		AudioBack: &scenario.AudioBack{AfterFailoverMs: 5000, AfterDarkMs: 15000}}}
	other := scenario.Call{ID: "b", Expect: scenario.Expect{TonesHeard: []float64{1000}}}
	results := []CallResult{
		{AudioGapsMs: map[string]int{"1000": 23200}, AudioBackAt: map[string]time.Time{"1000": at(23.2)},
			Backend: []uas.Call{{AudioGapsMs: map[string]int{"600": 23600}, AudioBackAt: map[string]time.Time{"600": at(23.6)}}}},
		// A call placed elsewhere whose longest gap was jitter, during the outage: not part of the breakdown.
		{AudioGapsMs: map[string]int{"1000": 40}, AudioBackAt: map[string]time.Time{"1000": at(5)}},
	}
	calls := []scenario.Call{call, other}

	phases := tl.failoverPhases(calls, results)
	names := make([]string, 0, len(phases))
	for _, p := range phases {
		names = append(names, fmt.Sprintf("%.1f %s", p.At.Sub(t0).Seconds(), p.Name))
	}
	want := []string{
		"-1.0 member's signals began (NodeLost: its last lease renewal)",
		"0.0 node dark",
		"14.0 member Failed", "14.0 failover started", "14.0 node fenced, pod deleted",
		"15.0 replacement created", "15.0 replacement scheduled", "16.0 replacement's external address bound",
		"17.0 replacement's FreeSWITCH started",
		"22.5 recovery on start: SIP profiles all running", "23.0 recovery on start: calls recovered",
		"23.2 call a: audio back at the caller", "23.6 call a: audio back at the backend", "26.0 replacement ready",
	}
	if fmt.Sprint(names) != fmt.Sprint(want) {
		t.Errorf("phases:\n%s\nwant:\n%s", strings.Join(names, "\n"), strings.Join(want, "\n"))
	}

	// Back 9.6 s after the failover started and 23.6 s after dark: both bounds missed, timed by the backend's end.
	got := tl.audioBackChecks(calls, results)
	if len(got) != 2 || !strings.Contains(got[0], "9.6s after the failover started") || !strings.Contains(got[1], "23.6s after the node went dark") {
		t.Errorf("checks %q", got)
	}
	call.Expect.AudioBack = &scenario.AudioBack{AfterFailoverMs: 10000, AfterDarkMs: 24000}
	if got := tl.audioBackChecks([]scenario.Call{call}, results[:1]); len(got) != 0 {
		t.Errorf("within bounds: %q", got)
	}
	// The backend's tone never came back.
	results[0].Backend[0].AudioBackAt = nil
	if got := tl.audioBackChecks([]scenario.Call{call}, results[:1]); len(got) != 1 || !strings.Contains(got[0], "backend's 600 Hz tone never came back") {
		t.Errorf("never back: %q", got)
	}
	// No failover seen: no breakdown, and the check says why.
	tl.failover = nil
	if p := tl.failoverPhases(calls, results); p != nil {
		t.Errorf("phases with no failover: %v", p)
	}
	results[0].Backend[0].AudioBackAt = map[string]time.Time{"600": at(23.6)}
	if got := tl.audioBackChecks([]scenario.Call{call}, results[:1]); len(got) != 1 || !strings.Contains(got[0], "no failover record") {
		t.Errorf("no record: %q", got)
	}
}

func TestParseRecoveryTimes(t *testing.T) {
	rt := parseRecoveryTimes("started=1000 profiles= done=2500")
	if !rt.started.Equal(time.UnixMilli(1000)) || !rt.profiles.IsZero() || !rt.done.Equal(time.UnixMilli(2500)) {
		t.Errorf("%+v", rt)
	}
	if rt := parseRecoveryTimes(""); rt != (recoveryTimes{}) {
		t.Errorf("no line: %+v", rt)
	}
}
