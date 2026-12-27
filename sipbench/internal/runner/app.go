package runner

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	// appSelector picks the replicas of the bench's IVR application, mockivr (k8s/mockivr.yaml).
	appSelector = "app.kubernetes.io/name=mockivr"
	// appSeen bounds the wait for a request of a call to show in a replica's log: the kill must come while
	// FreeSWITCH still waits for the caller's keys.
	appSeen = 5 * time.Second
)

// killedApp is a replica of the IVR application the runner killed, and the session it had been answering.
type killedApp struct{ pod, session string }

// appRequest is a request mockivr logged.
type appRequest struct {
	session, bench, step string
	exiting              bool
}

// appField is one field of a line mockivr logs.
var appField = regexp.MustCompile(`(\w+)=("[^"]*"|\S*)`)

// appRequests are the requests in a mockivr log, oldest first.
func appRequests(log string) []appRequest {
	var out []appRequest
	for line := range strings.Lines(log) {
		_, fields, ok := strings.Cut(line, " request ")
		if !ok {
			continue
		}
		var r appRequest
		for _, m := range appField.FindAllStringSubmatch(fields, -1) {
			v := strings.Trim(m[2], `"`)
			switch m[1] {
			case "session":
				r.session = v
			case "bench":
				r.bench = v
			case "step":
				r.step = v
			case "exiting":
				r.exiting = v == "true"
			}
		}
		out = append(out, r)
	}
	return out
}

// appAnswering returns the ready replica that logged a request ok holds for, and that request, waiting up to
// appSeen; with every ready replica's name.
func (t *timeline) appAnswering(ctx context.Context, ok func(pod string, r appRequest) bool) (string, appRequest, []string, error) {
	f := t.r.cfg.Fleet
	ctx, cancel := context.WithTimeout(ctx, appSeen)
	defer cancel()
	for {
		pods, err := f.ReadyPods(ctx, appSelector)
		for _, pod := range pods {
			log, lerr := f.PodLog(ctx, pod)
			if lerr != nil {
				err = lerr
				continue
			}
			for _, r := range appRequests(log) {
				if ok(pod, r) {
					return pod, r, pods, nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", appRequest{}, pods, fmt.Errorf("no replica among %s logged it within %s (last error: %v)", orNone(pods), appSeen, err)
		case <-time.After(pollEvery / 2):
		}
	}
}

// killApp kills the replica of the IVR application that answered a call's first request, while another is ready.
func (t *timeline) killApp(ctx context.Context, call string) (string, error) {
	bench := t.calls[call].bench
	pod, first, pods, err := t.appAnswering(ctx, func(_ string, r appRequest) bool {
		return r.bench == bench && r.step == "" && !r.exiting
	})
	if err != nil {
		return "", fmt.Errorf("call %s's first request to the application: %w", call, err)
	}
	others := slices.DeleteFunc(slices.Clone(pods), func(p string) bool { return p == pod })
	if len(others) == 0 {
		return "", fmt.Errorf("%s is the application's only ready replica", pod)
	}
	if err := t.r.cfg.Fleet.DeletePodNow(ctx, pod); err != nil {
		return "", fmt.Errorf("deleting %s: %w", pod, err)
	}
	t.killedApps[call] = killedApp{pod: pod, session: first.session}
	return fmt.Sprintf("%s answered call %s's first request; killed it, leaving %s", pod, call, strings.Join(others, ", ")), nil
}

// expectAppElsewhere checks that another replica answered a later request of a call whose replica killApp killed.
func (t *timeline) expectAppElsewhere(ctx context.Context, call string) (string, error) {
	killed := t.killedApps[call]
	pod, r, _, err := t.appAnswering(ctx, func(pod string, r appRequest) bool {
		return pod != killed.pod && r.session == killed.session && r.step != "" && !r.exiting
	})
	if err != nil {
		return "", fmt.Errorf("a later request of call %s, after %s was killed: %w", call, killed.pod, err)
	}
	return fmt.Sprintf("%s answered call %s's next request (step %s), after %s was killed", pod, call, r.step, killed.pod), nil
}
