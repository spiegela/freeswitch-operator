package runner

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/spiegela/freeswitch-operator/sipbench/internal/scenario"
)

// routeSet is a scenario's SIPRoutes while they exist.
type routeSet struct {
	r       *Runner
	names   []string
	secrets []string
	before  map[string]string // the Kamailio pods before the routes were deleted
}

// routeAgeGap separates the routes' creation: the API's creation time is in whole seconds, and the older route wins
// a conflict.
const routeAgeGap = 1100 * time.Millisecond

// startEdge creates the scenario's Peers, then its routes, which may name them, and waits for every Kamailio to load
// both. The wait is only once both exist: one table reload then takes them all, and a reload is what takes the time.
func (r *Runner) startEdge(ctx context.Context, s *scenario.Scenario, tl *timeline) error {
	if err := r.startPeers(ctx, s, tl); err != nil {
		return fmt.Errorf("peers: %w", err)
	}
	if err := r.startRoutes(ctx, s, tl); err != nil {
		return fmt.Errorf("routes: %w", err)
	}
	if tl.peers == nil {
		return nil
	}
	msg, err := tl.peers.loaded(ctx)
	if err != nil {
		return fmt.Errorf("peers: %w", err)
	}
	tl.note("%s", msg)
	return nil
}

// startRoutes creates the scenario's routes, if it has any, for the timeline to remove when it ends; a route whose
// conditions aren't as expected fails the scenario.
func (r *Runner) startRoutes(ctx context.Context, s *scenario.Scenario, tl *timeline) error {
	if len(s.Routes) == 0 {
		return nil
	}
	rs, msg, wrong, err := r.applyRoutes(ctx, s.Routes)
	tl.routes = rs
	if err != nil {
		return err
	}
	tl.note("%s", msg)
	for _, w := range wrong {
		tl.fail("%s", w)
	}
	return nil
}

// applyRoutes creates the scenario's routes in order, waits until every Kamailio has loaded them (failing if one
// restarted or rolled meanwhile), and checks each route's expected conditions. It returns what it did, and any
// condition that isn't as expected.
func (r *Runner) applyRoutes(ctx context.Context, routes []scenario.SIPRoute) (*routeSet, string, []string, error) {
	f := r.cfg.Fleet
	before, err := f.ProxyPods(ctx)
	if err != nil {
		return nil, "", nil, err
	}
	set := &routeSet{r: r}
	_, fleetName, _ := strings.Cut(f.Name(), "/")
	for i, rt := range routes {
		if i > 0 {
			time.Sleep(routeAgeGap)
		}
		for _, name := range slices.Sorted(maps.Keys(rt.Secrets)) {
			a := rt.Secrets[name]
			data := map[string]string{"username": a.Username, "password": a.Password}
			if a.Realm != "" {
				data["realm"] = a.Realm
			}
			if err := f.ApplySecret(ctx, name, data); err != nil {
				return set, "", nil, fmt.Errorf("creating Secret %s for SIPRoute %s: %w", name, rt.Name, err)
			}
			set.secrets = append(set.secrets, name)
		}
		if err := f.ApplyRoute(ctx, rt.Name, rulesForFleet(rt.Rules, fleetName)); err != nil {
			return set, "", nil, fmt.Errorf("creating SIPRoute %s: %w", rt.Name, err)
		}
		set.names = append(set.names, rt.Name)
	}
	took, err := r.waitRoutes(ctx, before, set.names, nil)
	if err != nil {
		return set, "", nil, err
	}
	var wrong []string
	for _, rt := range routes {
		if len(rt.Expect) == 0 {
			continue
		}
		byParent, err := f.RouteConditions(ctx, rt.Name)
		if err != nil {
			return set, "", nil, err
		}
		for _, parent := range slices.Sorted(maps.Keys(byParent)) {
			for _, typ := range slices.Sorted(maps.Keys(rt.Expect)) {
				if got := byParent[parent][typ]; got != rt.Expect[typ] {
					wrong = append(wrong, fmt.Sprintf("route %s on %s: %s is %q, want %q", rt.Name, parent, typ, got, rt.Expect[typ]))
				}
			}
		}
	}
	return set, fmt.Sprintf("SIPRoutes %v loaded by every Kamailio in %s, with no restart or roll", set.names, took.Round(time.Second)), wrong, nil
}

// rulesForFleet is rules with each backendRef named scenario.RouteBackendFleet naming the run's FreeswitchCluster.
func rulesForFleet(rules []map[string]any, fleet string) []map[string]any {
	out := make([]map[string]any, len(rules))
	for i, rule := range rules {
		out[i] = maps.Clone(rule)
		refs, _ := rule["backendRefs"].([]any)
		if refs == nil {
			continue
		}
		named := make([]any, len(refs))
		for j, ref := range refs {
			m, ok := ref.(map[string]any)
			if ok && m["name"] == scenario.RouteBackendFleet {
				m = maps.Clone(m)
				m["name"] = fleet
			}
			if ok {
				named[j] = m
			} else {
				named[j] = ref
			}
		}
		out[i]["backendRefs"] = named
	}
	return out
}

// remove deletes the routes, for gone to wait for.
func (rs *routeSet) remove(ctx context.Context) error {
	f := rs.r.cfg.Fleet
	var err error
	if rs.before, err = f.ProxyPods(ctx); err != nil {
		return err
	}
	for _, n := range rs.names {
		if err := f.DeleteRoute(ctx, n); err != nil {
			return fmt.Errorf("deleting SIPRoute %s: %w", n, err)
		}
	}
	return nil
}

// gone waits until every Kamailio has loaded the routes' removal, then deletes their Secrets.
func (rs *routeSet) gone(ctx context.Context) (string, error) {
	f := rs.r.cfg.Fleet
	took, err := rs.r.waitRoutes(ctx, rs.before, nil, rs.names)
	if err != nil {
		return "", err
	}
	for _, n := range rs.secrets {
		if err := f.DeleteSecret(ctx, n); err != nil {
			return "", fmt.Errorf("deleting Secret %s: %w", n, err)
		}
	}
	return fmt.Sprintf("removed SIPRoutes %v; every Kamailio loaded the change in %s, with no restart or roll", rs.names, took.Round(time.Second)), nil
}

// waitRoutes waits until every Kamailio holds the current route tables, has reported on each route in present and
// dropped each in absent,
// then checks no Kamailio pod was replaced, rolled or restarted since before.
func (r *Runner) waitRoutes(ctx context.Context, before map[string]string, present, absent []string) (time.Duration, error) {
	f := r.cfg.Fleet
	start := time.Now()
	wctx, cancel := context.WithTimeout(ctx, peersWait)
	defer cancel()
	var detail string
	for {
		ok, d, err := f.RoutesLoaded(wctx, present, absent)
		if err == nil && ok {
			break
		}
		if err != nil {
			d = err.Error()
		}
		detail = d
		select {
		case <-wctx.Done():
			return 0, fmt.Errorf("the routes weren't loaded by every Kamailio within %s: %s", peersWait, detail)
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

// suspendRule sets a rule's kill switch by updating its route, which must be one of the scenario's.
func (r *Runner) suspendRule(ctx context.Context, routes []scenario.SIPRoute, sr *scenario.SuspendRule) (string, error) {
	i := slices.IndexFunc(routes, func(rt scenario.SIPRoute) bool { return rt.Name == sr.Route })
	if i < 0 {
		return "", fmt.Errorf("no route %s in the scenario", sr.Route)
	}
	rules := make([]map[string]any, len(routes[i].Rules))
	found := false
	for j, rule := range routes[i].Rules {
		rules[j] = maps.Clone(rule)
		if rule["name"] == sr.Rule {
			rules[j]["suspended"] = sr.Suspended
			found = true
		}
	}
	if !found {
		return "", fmt.Errorf("no rule %s in route %s", sr.Rule, sr.Route)
	}
	_, fleetName, _ := strings.Cut(r.cfg.Fleet.Name(), "/")
	if err := r.cfg.Fleet.ApplyRoute(ctx, sr.Route, rulesForFleet(rules, fleetName)); err != nil {
		return "", err
	}
	return fmt.Sprintf("set suspended: %t on %s/%s", sr.Suspended, sr.Route, sr.Rule), nil
}
