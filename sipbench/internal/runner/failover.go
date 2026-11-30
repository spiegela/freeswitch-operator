package runner

import (
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/spiegela/freeswitch-operator/sipbench/internal/scenario"
)

// Phase is one step of a failover, for the report's breakdown: what happened, and when.
type Phase struct {
	Name string    `json:"name"`
	At   time.Time `json:"at"`
}

// failoverPhases puts together, in time order, each step of the scenario's last failover that something recorded:
// the node going dark (the runner), the member's signals and its failover (the operator's record, to the second),
// the replacement's start (Kubernetes, to the second), its recovery on start (its hook, to the millisecond), and each
// call's audio coming back after the outage at either end. Nil when the scenario waited for no failover.
func (t *timeline) failoverPhases(calls []scenario.Call, results []CallResult) []Phase {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.failover == nil {
		return nil
	}
	f, pt, rt := t.failover, t.podTimes, t.recovered
	var out []Phase
	add := func(name string, at time.Time) {
		if !at.IsZero() {
			out = append(out, Phase{Name: name, At: at})
		}
	}
	add("node dark", t.darkAt)
	add("member's signals began (NodeLost: its last lease renewal)", f.SignalsSince)
	add("member Failed", f.FailedAt)
	add("failover started", f.StartedAt)
	add("node fenced, pod deleted", f.PodDeletedAt)
	if pt.UID != "" && pt.UID != f.PodUID {
		add("replacement created", pt.Created)
		add("replacement scheduled", pt.Scheduled)
		add("replacement's external address bound", pt.AddressReady)
		add("replacement's FreeSWITCH started", pt.Started)
		add("recovery on start: SIP profiles all running", rt.profiles)
		add("recovery on start: calls recovered", rt.done)
		add("replacement ready", pt.Ready)
	}
	from := firstNonZero(t.darkAt, f.StartedAt)
	for i, c := range calls {
		if !hadOutage(results[i]) {
			continue
		}
		caller, backend := audioBack(c.Expect, results[i])
		if caller.After(from) {
			add("call "+c.ID+": audio back at the caller", caller)
		}
		if backend.After(from) {
			add("call "+c.ID+": audio back at the backend", backend)
		}
	}
	slices.SortStableFunc(out, func(a, b Phase) int { return a.At.Compare(b.At) })
	return out
}

// audioBackChecks checks each call's expect.audioBack against the scenario's last failover and the last node it took
// dark.
func (t *timeline) audioBackChecks(calls []scenario.Call, results []CallResult) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []string
	for i, c := range calls {
		ab := c.Expect.AudioBack
		if ab == nil {
			continue
		}
		fail := func(format string, args ...any) {
			out = append(out, fmt.Sprintf("call %s: ", c.ID)+fmt.Sprintf(format, args...))
		}
		caller, backend := audioBack(c.Expect, results[i])
		if missing := missingAudioBack(c.Expect, results[i]); missing != "" {
			fail("audio back: %s", missing)
			continue
		}
		back := caller
		if backend.After(back) {
			back = backend
		}
		if ab.AfterFailoverMs > 0 {
			if t.failover == nil {
				fail("audio back: no failover record to time it from")
			} else if took := back.Sub(t.failover.StartedAt); took > time.Duration(ab.AfterFailoverMs)*time.Millisecond {
				fail("audio back %s after the failover started, want within %dms", took.Round(100*time.Millisecond), ab.AfterFailoverMs)
			}
		}
		if ab.AfterDarkMs > 0 {
			if t.darkAt.IsZero() {
				fail("audio back: no node went dark to time it from")
			} else if took := back.Sub(t.darkAt); took > time.Duration(ab.AfterDarkMs)*time.Millisecond {
				fail("audio back %s after the node went dark, want within %dms", took.Round(100*time.Millisecond), ab.AfterDarkMs)
			}
		}
	}
	return out
}

// outageGap is the shortest gap in a call's audio the breakdown counts as an outage, not jitter.
const outageGap = time.Second

// hadOutage reports whether any tone went missing, at either end, for outageGap or longer.
func hadOutage(cr CallResult) bool {
	gaps := make([]map[string]int, 0, 1+len(cr.Backend))
	gaps = append(gaps, cr.AudioGapsMs)
	for _, b := range cr.Backend {
		gaps = append(gaps, b.AudioGapsMs)
	}
	for _, g := range gaps {
		for _, ms := range g {
			if time.Duration(ms)*time.Millisecond >= outageGap {
				return true
			}
		}
	}
	return false
}

// audioBack is when a call's audio came back after its longest gap at each end: the latest of the tones that end
// expects to hear. Zero for an end with no such tone back.
func audioBack(e scenario.Expect, cr CallResult) (caller, backend time.Time) {
	caller = latest(cr.AudioBackAt, e.TonesHeard)
	if e.Backend != nil && len(cr.Backend) > 0 {
		backend = latest(cr.Backend[len(cr.Backend)-1].AudioBackAt, e.Backend.TonesHeard)
	}
	return caller, backend
}

// missingAudioBack names the first expected tone, at either end, with no time it came back: it never came back from
// its longest gap, or had none.
func missingAudioBack(e scenario.Expect, cr CallResult) string {
	for _, hz := range e.TonesHeard {
		if _, ok := cr.AudioBackAt[toneKey(hz)]; !ok {
			return fmt.Sprintf("the caller's %v Hz tone never came back after an outage (or had none)", hz)
		}
	}
	if e.Backend == nil || len(e.Backend.TonesHeard) == 0 {
		return ""
	}
	if len(cr.Backend) == 0 {
		return "the backend recorded no leg"
	}
	back := cr.Backend[len(cr.Backend)-1].AudioBackAt
	for _, hz := range e.Backend.TonesHeard {
		if _, ok := back[toneKey(hz)]; !ok {
			return fmt.Sprintf("the backend's %v Hz tone never came back after an outage (or had none)", hz)
		}
	}
	return ""
}

func latest(back map[string]time.Time, tones []float64) time.Time {
	var out time.Time
	for _, hz := range tones {
		if at := back[toneKey(hz)]; at.After(out) {
			out = at
		}
	}
	return out
}

// toneKey is how a tone's frequency keys the per-tone maps (script.Engine).
func toneKey(hz float64) string { return strconv.FormatFloat(hz, 'f', -1, 64) }

func firstNonZero(ts ...time.Time) time.Time {
	for _, t := range ts {
		if !t.IsZero() {
			return t
		}
	}
	return time.Time{}
}
