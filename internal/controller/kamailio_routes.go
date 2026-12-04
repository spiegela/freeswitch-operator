package controller

import (
	"context"
	"fmt"
	"hash/fnv"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
	"github.com/spiegela/freeswitch-operator/internal/siproute"
)

const (
	// routeTableKey is the htable route[SIPROUTE] reads: each match's key to its rule, and each rule's settings.
	routeTableKey = "route"
	// dialplanTableKey is the dialplan module's table: one rule per RewriteNumber.
	dialplanTableKey = "dialplan"
	// firstRouteDPID is the lowest dialplan ID a route's rewrite takes; Peers' number formats take those below.
	firstRouteDPID = 1000
)

// +kubebuilder:rbac:groups=sip.instruments.com,resources=siproutes,verbs=get;list;watch
// +kubebuilder:rbac:groups=sip.instruments.com,resources=siproutes/status,verbs=get;update;patch

// routeTables are the fleet's route and dialplan tables, and what Kamailio should hold once it has reloaded them.
// dialplan has the routes' rules alone; dialplanTable adds the Peers' number formats.
type routeTables struct {
	route, dialplan         string
	dialplanRows            [][]string
	wantRoute, wantDialplan []string
}

// dialplanHeader is the dialplan table's db_text header.
const dialplanHeader = "id(int,auto) dpid(int) pr(int) match_op(int) match_exp(string) match_len(int) subst_exp(string) repl_exp(string) attrs(string)"

// dialplanTable is the fleet's dialplan table: the number formats' rules, then the routes', and what Kamailio should
// then hold.
func dialplanTable(b peerBehaviour, rt routeTables) (string, []string) {
	rows, want := b.dialplanRows(1)
	for _, r := range rt.dialplanRows {
		rows = append(rows, append([]string{strconv.Itoa(len(rows) + 1)}, r[1:]...))
	}
	return dbtextTable(dialplanHeader, rows), append(want, rt.wantDialplan...)
}

// routeOutcome is what rendering made of one route for the fleet.
type routeOutcome struct {
	routed     int      // matches in the table
	invalid    []string // rules left out, and why
	unresolved []string // refs that don't resolve
	conflicts  []string // matches another route (or an earlier rule) holds
}

// syncRoutes renders the fleet's SIPRoutes into its route and dialplan tables, and writes each route's entry for this
// fleet in status.parents (removing it from a route that no longer names the fleet). peers are the tags the fleet
// knows (its accepted Peers and spec.trustedPeers entries); sets its dispatched fleets.
func (r *KamailioClusterReconciler) syncRoutes(ctx context.Context, kc *sipv1alpha1.KamailioCluster, sets []dispatchSet, claims []sourceClaim) (routeTables, error) {
	var list sipv1alpha1.SIPRouteList
	if err := r.List(ctx, &list, client.InNamespace(kc.Namespace)); err != nil {
		return routeTables{}, err
	}
	var attached []sipv1alpha1.SIPRoute
	for _, rt := range list.Items {
		if rt.DeletionTimestamp == nil && routeNamesParent(&rt, kc.Name) {
			attached = append(attached, rt)
		}
	}
	peers := make([]string, 0, len(claims))
	for _, c := range claims {
		peers = append(peers, c.tag)
	}
	tables, outcomes := renderRoutes(attached, sets, peers)
	for i := range list.Items {
		if err := r.writeRouteStatus(ctx, &list.Items[i], kc.Name, outcomes[list.Items[i].Name]); err != nil {
			return routeTables{}, err
		}
	}
	return tables, nil
}

func routeNamesParent(rt *sipv1alpha1.SIPRoute, kc string) bool {
	return slices.ContainsFunc(rt.Spec.ParentRefs, func(r sipv1alpha1.PeerParentRef) bool { return r.Name == kc })
}

// ruleID is a rule's name in the tables, X-Edge-Route and status: "<route>/<rule name or index>".
func ruleID(route string, i int, rule sipv1alpha1.SIPRouteRule) string {
	if rule.Name != "" {
		return route + "/" + rule.Name
	}
	return route + "/" + strconv.Itoa(i)
}

// renderRoutes builds the route and dialplan tables from the fleet's routes, oldest first (by name among equals),
// each rule in order, so a key goes to the first match that claims it and a later identical one is a conflict.
func renderRoutes(routes []sipv1alpha1.SIPRoute, sets []dispatchSet, peers []string) (routeTables, map[string]*routeOutcome) {
	routes = slices.Clone(routes)
	slices.SortFunc(routes, func(a, b sipv1alpha1.SIPRoute) int {
		if c := a.CreationTimestamp.Compare(b.CreationTimestamp.Time); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	setOf := map[string]int32{}
	for _, s := range sets {
		setOf[s.cluster] = s.setID
	}
	entries := map[string]string{}
	var rewrites []routeRewrite
	outcomes := map[string]*routeOutcome{}
	for _, rt := range routes {
		out := &routeOutcome{}
		outcomes[rt.Name] = out
		for i, rule := range rt.Spec.Rules {
			id := ruleID(rt.Name, i, rule)
			rw, err := ruleRewrite(rule)
			if err != nil {
				out.invalid = append(out.invalid, fmt.Sprintf("rule %s: %v", id, err))
				continue
			}
			keys := ruleKeys(id, rule, peers, entries, out)
			if len(keys) == 0 {
				continue
			}
			for _, k := range keys {
				entries[k] = id
			}
			out.routed += len(keys)
			ruleSettings(id, rule, setOf, entries, out)
			if rw != nil {
				rw.id = id
				rewrites = append(rewrites, *rw)
			}
		}
	}
	dialplanRows := make([][]string, 0, len(rewrites))
	wantDialplan := make([]string, 0, len(rewrites))
	used := map[int]bool{}
	for _, rw := range rewrites {
		dpid := routeDPID(rw.id, used)
		entries[siproute.RuleKey(rw.id, "dp")] = strconv.Itoa(dpid)
		// match_op 1: a regex; the rule's ID as its attrs, which dialplan refuses as NULL.
		dialplanRows = append(dialplanRows, []string{strconv.Itoa(len(dialplanRows) + 1), strconv.Itoa(dpid), "0", "1", rw.regex, "0", rw.regex, rw.repl, rw.id})
		wantDialplan = append(wantDialplan, dialplanRow(dpid, rw.regex, rw.repl))
	}
	content, want := htableContent(entries)
	return routeTables{
		route: content, wantRoute: want,
		dialplan:     dbtextTable(dialplanHeader, dialplanRows),
		dialplanRows: dialplanRows, wantDialplan: wantDialplan,
	}, outcomes
}

// routeRewrite is a rule's RewriteNumber, checked.
type routeRewrite struct{ id, regex, repl string }

// ruleRewrite is the rule's RewriteNumber, if any, or why it can't run: a regex RE2 can't compile, or a replacement
// naming a group the regex doesn't have.
func ruleRewrite(rule sipv1alpha1.SIPRouteRule) (*routeRewrite, error) {
	for _, f := range rule.Filters {
		if f.RewriteNumber == nil {
			continue
		}
		re, err := regexp.Compile(f.RewriteNumber.Regex)
		if err != nil {
			return nil, fmt.Errorf("the RewriteNumber regex doesn't compile: %v", err)
		}
		if g := siproute.Groups(f.RewriteNumber.Replacement); g > re.NumSubexp() {
			return nil, fmt.Errorf("the RewriteNumber replacement names group %d; the regex has %d", g, re.NumSubexp())
		}
		return &routeRewrite{regex: f.RewriteNumber.Regex, repl: f.RewriteNumber.Replacement}, nil
	}
	return nil, nil
}

// ruleKeys are the table keys a rule's matches claim: each one whose fromPeer resolves and that no earlier match
// holds. The rest go into out.
func ruleKeys(id string, rule sipv1alpha1.SIPRouteRule, peers []string, entries map[string]string, out *routeOutcome) []string {
	var keys []string
	for _, m := range rule.Matches {
		scope := siproute.AnyPeer
		if m.FromPeer != "" {
			if !slices.Contains(peers, m.FromPeer) {
				out.unresolved = append(out.unresolved, fmt.Sprintf("rule %s: fromPeer %s isn't an accepted Peer of the parent", id, m.FromPeer))
				continue
			}
			scope = m.FromPeer
		}
		var key, what string
		if m.User != nil {
			key, what = siproute.UserKey(scope, m.User.Exact), "user "+m.User.Exact
		} else {
			key, what = siproute.PrefixKey(scope, m.Number.Prefix), "prefix "+m.Number.Prefix
		}
		if m.FromPeer != "" {
			what += " from " + m.FromPeer
		}
		if holder, taken := entries[key]; taken {
			out.conflicts = append(out.conflicts, fmt.Sprintf("rule %s: %s is %s's", id, what, holder))
			continue
		}
		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	return keys
}

// ruleSettings adds a routed rule's settings to entries: a Reject's code, or its backends' dispatcher sets (503 when
// none resolves, rather than spec.dispatch: a typo mustn't send a number somewhere else), and its headers.
func ruleSettings(id string, rule sipv1alpha1.SIPRouteRule, setOf map[string]int32, entries map[string]string, out *routeOutcome) {
	var ds []string
	for _, b := range rule.BackendRefs {
		setID, ok := setOf[b.Name]
		if !ok {
			out.unresolved = append(out.unresolved, fmt.Sprintf("rule %s: FreeswitchCluster %s isn't one of the parent's dispatched fleets", id, b.Name))
			continue
		}
		ds = append(ds, strconv.Itoa(int(setID))+"=4")
	}
	n := 0
	for _, f := range rule.Filters {
		switch {
		case f.Reject != nil:
			entries[siproute.RuleKey(id, "reject")] = strconv.Itoa(int(f.Reject.Code))
			entries[siproute.RuleKey(id, "reason")] = "Rejected"
		case f.SetHeader != nil:
			entries[siproute.RuleKey(id, "h::"+strconv.Itoa(n))] = f.SetHeader.Name + ": " + f.SetHeader.Value
			n++
		}
	}
	switch {
	case len(ds) > 0:
		entries[siproute.RuleKey(id, "ds")] = strings.Join(ds, ";")
	case entries[siproute.RuleKey(id, "reject")] == "":
		entries[siproute.RuleKey(id, "reject")] = "503"
		entries[siproute.RuleKey(id, "reason")] = "No Backend Available"
	}
}

// routeDPID is a rule's dialplan ID: from a hash of its ID, so it stays the same across renders and a route reload
// never points a key at another rule's rewrite.
// shortcut: a hash collision moves the later rule (in render order) to the next free ID, and back if the earlier one
// goes; a two-table window then, once in about a million rules. Keep IDs in status if that ever matters.
func routeDPID(id string, used map[int]bool) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	dpid := firstRouteDPID + int(h.Sum32()%(1<<30))
	for used[dpid] {
		dpid++
	}
	used[dpid] = true
	return dpid
}

// dialplanRow is one dialplan rule as the operator compares what Kamailio holds: "<dpid> <regex> <replacement>".
func dialplanRow(dpid int, regex, repl string) string {
	return fmt.Sprintf("%d %s %s", dpid, regex, repl)
}

// htableContent renders a db_text htable from its entries, sorted by key, and what Kamailio should then hold, as
// "<key>=<value>".
func htableContent(entries map[string]string) (content string, want []string) {
	rows := make([][]string, 0, len(entries))
	want = make([]string, 0, len(entries))
	for _, k := range slices.Sorted(maps.Keys(entries)) {
		rows = append(rows, []string{strconv.Itoa(len(rows) + 1), k, "0", "0", entries[k], "0"})
		want = append(want, k+"="+entries[k])
	}
	return dbtextTable("id(int,auto) key_name(string) key_type(int) value_type(int) key_value(string) expires(int)", rows), want
}

// writeRouteStatus brings the route's status.parents entry for the fleet up to date from out, while the route names
// the fleet, and removes it once it doesn't.
func (r *KamailioClusterReconciler) writeRouteStatus(ctx context.Context, rt *sipv1alpha1.SIPRoute, kc string, out *routeOutcome) error {
	want := rt.Status.DeepCopy()
	i := slices.IndexFunc(want.Parents, func(s sipv1alpha1.SIPRouteParentStatus) bool { return s.ParentRef.Name == kc })
	if out == nil {
		if i < 0 {
			return nil
		}
		want.Parents = slices.Delete(want.Parents, i, i+1)
	} else {
		if i < 0 {
			want.Parents = append(want.Parents, sipv1alpha1.SIPRouteParentStatus{ParentRef: sipv1alpha1.PeerParentRef{Name: kc}})
			i = len(want.Parents) - 1
		}
		for _, c := range routeConditions(out, rt.Generation) {
			meta.SetStatusCondition(&want.Parents[i].Conditions, c)
		}
	}
	if equalJSON(&rt.Status, want) {
		return nil
	}
	rt.Status = *want
	if err := r.Status().Update(ctx, rt); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		return err
	}
	// A conflict means the route changed meanwhile: its update event brings the fleet back here.
	return nil
}

// routeConditions are a route's Accepted, ResolvedRefs and Conflicted conditions for one fleet.
func routeConditions(out *routeOutcome, gen int64) []metav1.Condition {
	accepted := metav1.Condition{Type: sipv1alpha1.SIPRouteAccepted, Status: metav1.ConditionTrue, Reason: sipv1alpha1.SIPRouteReasonAccepted,
		Message: fmt.Sprintf("%d matches route calls", out.routed), ObservedGeneration: gen}
	if len(out.invalid) > 0 {
		accepted.Message += "; left out: " + strings.Join(out.invalid, "; ")
	}
	if out.routed == 0 {
		accepted.Status, accepted.Reason = metav1.ConditionFalse, sipv1alpha1.SIPRouteReasonNothingRouted
		why := slices.Concat(out.invalid, out.conflicts, out.unresolved)
		accepted.Message = "no match routes calls: " + strings.Join(why, "; ")
	}
	resolved := metav1.Condition{Type: sipv1alpha1.SIPRouteResolvedRefs, Status: metav1.ConditionTrue, Reason: sipv1alpha1.SIPRouteReasonResolvedRefs,
		Message: "every backendRef and fromPeer resolves", ObservedGeneration: gen}
	if len(out.unresolved) > 0 {
		resolved.Status, resolved.Reason, resolved.Message = metav1.ConditionFalse, sipv1alpha1.SIPRouteReasonRefNotResolved, strings.Join(out.unresolved, "; ")
	}
	conflicted := metav1.Condition{Type: sipv1alpha1.SIPRouteConflicted, Status: metav1.ConditionFalse, Reason: sipv1alpha1.SIPRouteReasonNoConflicts,
		Message: "no match is another route's", ObservedGeneration: gen}
	if len(out.conflicts) > 0 {
		conflicted.Status, conflicted.Reason, conflicted.Message = metav1.ConditionTrue, sipv1alpha1.SIPRouteReasonConflicted, strings.Join(out.conflicts, "; ")
	}
	return []metav1.Condition{accepted, resolved, conflicted}
}

// routeToParents maps a SIPRoute to the KamailioClusters it names (on an update, the old object's too).
func routeToParents(_ context.Context, o client.Object) []reconcile.Request {
	rt, ok := o.(*sipv1alpha1.SIPRoute)
	if !ok {
		return nil
	}
	out := make([]reconcile.Request, 0, len(rt.Spec.ParentRefs))
	for _, ref := range rt.Spec.ParentRefs {
		out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: rt.Namespace, Name: ref.Name}})
	}
	return out
}
