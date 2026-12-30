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
	"time"

	corev1 "k8s.io/api/core/v1"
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
	// dialplanTableKey is the dialplan module's table: the Peers' number formats, and one rule per RewriteNumber.
	dialplanTableKey = "dialplan"
	// firstRouteDPID is the lowest dialplan ID a route's rewrite takes; Peers' number formats take those below.
	firstRouteDPID = 1000
)

// +kubebuilder:rbac:groups=sip.instruments.com,resources=siproutes,verbs=get;list;watch
// +kubebuilder:rbac:groups=sip.instruments.com,resources=siproutes/status,verbs=get;update;patch

// routeTables are the fleet's route and dialplan tables, and what Kamailio should hold once it has reloaded them.
// dialplan has the routes' rules alone; dialplanTable adds the Peers' number formats.
// cred has the credentials of rules' Peer backends (r::<rule>::<peer>::user, ::pass, ::realm), for the cred htable;
// suspended the rules whose kill switch is on; recheck when to read the Secrets rules name again (0: none named).
type routeTables struct {
	route, dialplan         string
	dialplanRows            [][]string
	wantRoute, wantDialplan []string
	cred                    map[string]string
	suspended               []string
	recheck                 time.Duration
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
	routed     int       // matches in the table
	invalid    []string  // rules left out, and why
	unresolved []string  // refs that don't resolve
	conflicts  []string  // matches another route (or an earlier rule) holds
	creds      []credRef // routed rules' Peer backends with their own credentials
}

// credRef is a rule's Peer backend with an authSecretRef.
type credRef struct{ rule, peer, secret string }

// syncRoutes renders the fleet's SIPRoutes into its route and dialplan tables, and writes each route's entry for this
// fleet in status.parents (removing it from a route that no longer names the fleet). peers are the tags the fleet
// knows (its accepted Peers and spec.trustedPeers entries); sets its dispatched fleets; peerSets its accepted Peers
// with destinations, which rules can send calls to.
func (r *KamailioClusterReconciler) syncRoutes(ctx context.Context, kc *sipv1alpha1.KamailioCluster, sets []dispatchSet, claims []sourceClaim, peerSets []peerSet) (routeTables, error) {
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
	tags := make([]string, 0, len(claims))
	for _, c := range claims {
		tags = append(tags, c.tag)
	}
	withDestinations := make([]string, 0, len(peerSets))
	for _, ps := range peerSets {
		withDestinations = append(withDestinations, ps.peer.Name)
	}
	tables, outcomes := renderRoutes(attached, sets, tags, withDestinations...)
	var err error
	if tables.cred, err = r.routeCredentials(ctx, kc.Namespace, outcomes); err != nil {
		return routeTables{}, err
	}
	for _, out := range outcomes {
		if len(out.creds) > 0 {
			tables.recheck = credentialsEvery
		}
	}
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
// each rule in order, so a key goes to the first match that claims it and a later identical one is a conflict. tags
// are the sources fromPeer may name; peers the Peers with destinations that backendRefs may name.
func renderRoutes(routes []sipv1alpha1.SIPRoute, sets []dispatchSet, tags []string, peers ...string) (routeTables, map[string]*routeOutcome) {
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
			keys, codes := ruleKeys(id, rule, tags, setOf, entries, out)
			if len(keys) == 0 {
				continue
			}
			for _, k := range keys {
				entries[k] = id
			}
			for _, k := range codes {
				entries[k] = "1"
			}
			out.routed += len(keys)
			ruleSettings(id, rule, setOf, peers, entries, out)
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
	var suspended []string
	for k := range entries {
		if id, ok := strings.CutSuffix(strings.TrimPrefix(k, "r::"), "::suspended"); ok && strings.HasPrefix(k, "r::") {
			suspended = append(suspended, id)
		}
	}
	slices.Sort(suspended)
	content, want := htableContent(entries)
	return routeTables{
		route: content, wantRoute: want, suspended: suspended,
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

// ruleKeys are the table keys a rule's matches claim: each one whose fromPeer (or fromBackend's fleet) resolves and
// that no earlier match holds. The rest go into out. codes are the dial code keys its outbound matches name.
func ruleKeys(id string, rule sipv1alpha1.SIPRouteRule, tags []string, setOf map[string]int32, entries map[string]string, out *routeOutcome) (keys, codes []string) {
	for _, m := range rule.Matches {
		key, what, code, ok := matchKey(id, m, tags, setOf, out)
		if !ok {
			continue
		}
		if holder, taken := entries[key]; taken {
			out.conflicts = append(out.conflicts, fmt.Sprintf("rule %s: %s is %s's", id, what, holder))
			continue
		}
		if !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
		if code != "" && !slices.Contains(codes, code) {
			codes = append(codes, code)
		}
	}
	return keys, codes
}

// matchKey is a match's key in the route table, how status names it, and for an outbound match with a dial code that
// code's key; or false, with why in out, when its fromPeer or fleet doesn't resolve.
func matchKey(id string, m sipv1alpha1.SIPRouteMatch, tags []string, setOf map[string]int32, out *routeOutcome) (key, what, code string, ok bool) {
	what = "prefix "
	if m.User != nil {
		what = "user " + m.User.Exact
	} else {
		what += m.Number.Prefix
	}
	if b := m.FromBackend; b != nil {
		set := siproute.AnyPeer
		if b.Fleet != "" {
			s, found := setOf[b.Fleet]
			if !found {
				out.unresolved = append(out.unresolved, fmt.Sprintf("rule %s: fromBackend fleet %s isn't one of the parent's dispatched fleets", id, b.Fleet))
				return "", "", "", false
			}
			set = strconv.Itoa(int(s))
			what += " from fleet " + b.Fleet
		} else {
			what += " from any fleet"
		}
		if b.DialCode != "" {
			what += " with code " + b.DialCode
			code = siproute.CodeKey(set, b.DialCode)
		}
		scope := siproute.OutScope(set, b.DialCode)
		if m.User != nil {
			return siproute.OutUserKey(scope, m.User.Exact), what, code, true
		}
		return siproute.OutPrefixKey(scope, m.Number.Prefix), what, code, true
	}
	scope := siproute.AnyPeer
	if m.FromPeer != "" {
		if !slices.Contains(tags, m.FromPeer) {
			out.unresolved = append(out.unresolved, fmt.Sprintf("rule %s: fromPeer %s isn't an accepted Peer of the parent", id, m.FromPeer))
			return "", "", "", false
		}
		scope = m.FromPeer
		what += " from " + m.FromPeer
	}
	if m.User != nil {
		return siproute.UserKey(scope, m.User.Exact), what, "", true
	}
	return siproute.PrefixKey(scope, m.Number.Prefix), what, "", true
}

// ruleSettings adds a routed rule's settings to entries: a Reject's code, or its backends (fleets' dispatcher sets, or
// Peers by name, in order; 503 when none resolves, rather than spec.dispatch: a typo mustn't send a number somewhere
// else), its headers, its caller ID numbers and default, and its kill switch.
func ruleSettings(id string, rule sipv1alpha1.SIPRouteRule, setOf map[string]int32, peers []string, entries map[string]string, out *routeOutcome) {
	var ds, toPeers []string
	for _, b := range rule.BackendRefs {
		if b.Kind == sipv1alpha1.SIPRouteBackendPeer {
			if !slices.Contains(peers, b.Name) {
				out.unresolved = append(out.unresolved, fmt.Sprintf("rule %s: Peer %s isn't an accepted Peer of the parent with destinations", id, b.Name))
				continue
			}
			entries[siproute.RuleKey(id, "p::"+strconv.Itoa(len(toPeers)))] = b.Name
			toPeers = append(toPeers, b.Name)
			if b.AuthSecretRef != nil {
				out.creds = append(out.creds, credRef{rule: id, peer: b.Name, secret: b.AuthSecretRef.Name})
			}
			continue
		}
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
		case f.SetCallerID != nil:
			for _, num := range f.SetCallerID.Numbers {
				entries[siproute.RuleKey(id, "cid::"+num)] = "1"
			}
			if f.SetCallerID.Default != "" {
				entries[siproute.RuleKey(id, "cidd")] = f.SetCallerID.Default
			}
			// A transfer leg's Diversion number (Caller), or the backend's own check (Rule).
			if f.SetCallerID.Transfers == sipv1alpha1.SIPRouteTransferCallerIDRule {
				entries[siproute.RuleKey(id, "cidx")] = "Rule"
			} else if f.SetCallerID.Default != "" {
				entries[siproute.RuleKey(id, "cidv")] = f.SetCallerID.Default
			} else if len(f.SetCallerID.Numbers) > 0 {
				entries[siproute.RuleKey(id, "cidv")] = f.SetCallerID.Numbers[0]
			}
		}
	}
	if rule.Suspended {
		entries[siproute.RuleKey(id, "suspended")] = "1"
	}
	switch {
	case len(ds) > 0:
		entries[siproute.RuleKey(id, "ds")] = strings.Join(ds, ";")
	case len(toPeers) > 0:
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

// routeCredentials reads the Secrets that routed rules name for their Peer backends (authSecretRef), into the cred
// htable's keys r::<rule>::<peer>::user, ::pass and ::realm. A Secret that is missing, or lacks username or password,
// gives none, and its rule's route says why (ResolvedRefs): the Peer's own credentials then answer, if it has any.
func (r *KamailioClusterReconciler) routeCredentials(ctx context.Context, namespace string, outcomes map[string]*routeOutcome) (map[string]string, error) {
	cred := map[string]string{}
	for _, out := range outcomes {
		for _, ref := range out.creds {
			// Straight from the API server: the cache only holds the operator's own Secrets (cmd/main.go).
			var s corev1.Secret
			if err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.secret}, &s); err != nil {
				if !apierrors.IsNotFound(err) {
					return nil, err
				}
				out.unresolved = append(out.unresolved, fmt.Sprintf("rule %s: Secret %s for Peer %s not found", ref.rule, ref.secret, ref.peer))
				continue
			}
			user, pass := string(s.Data["username"]), string(s.Data["password"])
			if user == "" || pass == "" {
				out.unresolved = append(out.unresolved, fmt.Sprintf("rule %s: Secret %s for Peer %s has no username or password", ref.rule, ref.secret, ref.peer))
				continue
			}
			k := siproute.RuleKey(ref.rule, ref.peer+"::")
			cred[k+"user"], cred[k+"pass"] = user, pass
			if realm := string(s.Data["realm"]); realm != "" {
				cred[k+"realm"] = realm
			}
		}
	}
	return cred, nil
}
