package controller

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
)

const conditionDeprecated = "Deprecated"

// +kubebuilder:rbac:groups=sip.instruments.com,resources=peers,verbs=get;list;watch
// +kubebuilder:rbac:groups=sip.instruments.com,resources=peers/status,verbs=get;update;patch

// syncPeers decides whose sources the fleet takes (its Peers and spec.trustedPeers), resolving the DNS names among
// them, writes each Peer's status (its entry for this fleet in status.parents, removed from a Peer that no longer
// names the fleet, and its resolved names), and sets the fleet's Deprecated condition while spec.trustedPeers is
// used. It returns the dispatcher sets of the accepted Peers' destinations, what the accepted Peers (and the
// fleets) add to the tables, and how long until a name is due to be resolved again, or zero.
func (r *KamailioClusterReconciler) syncPeers(ctx context.Context, kc *sipv1alpha1.KamailioCluster, fleets []dispatchSet, status *sipv1alpha1.KamailioClusterStatus) ([]sourceClaim, []peerSet, peerBehaviour, time.Duration, error) {
	var list sipv1alpha1.PeerList
	if err := r.List(ctx, &list, client.InNamespace(kc.Namespace)); err != nil {
		return nil, nil, peerBehaviour{}, 0, err
	}
	var attached []sipv1alpha1.Peer
	var attachedRefs []*sipv1alpha1.Peer
	var names []string
	last := map[string][]netip.Addr{}
	for i, p := range list.Items {
		if p.DeletionTimestamp != nil || !namesParent(&p, kc.Name) {
			continue
		}
		attached = append(attached, p)
		attachedRefs = append(attachedRefs, &list.Items[i])
		for _, src := range p.Spec.Sources {
			if isDNSName(src) && !slices.Contains(names, src) {
				names = append(names, src)
			}
		}
		for _, rn := range p.Status.Resolved {
			for _, a := range rn.Addresses {
				if addr, err := netip.ParseAddr(a); err == nil {
					last[rn.Name] = append(last[rn.Name], addr)
				}
			}
		}
	}
	resolver := r.Resolver
	if resolver == nil {
		resolver = defaultResolver
	}
	resolved, resolveErrs, next := r.names.resolve(ctx, resolver, r.now(), names, last)
	claims, conflicts := peerClaims(kc.Spec.TrustedPeers, attached, resolved)
	sets := assignPeerSets(attachedRefs, kc.Name, conflicts)
	accepted := slices.DeleteFunc(slices.Clone(attachedRefs), func(p *sipv1alpha1.Peer) bool { _, c := conflicts[p.Name]; return c })
	slices.SortFunc(accepted, func(a, b *sipv1alpha1.Peer) int { return strings.Compare(a.Name, b.Name) })
	creds, authUnresolved, err := r.peerCredentialsOf(ctx, accepted)
	if err != nil {
		return nil, nil, peerBehaviour{}, 0, err
	}
	cas, caUnresolved, err := r.peerCAsOf(ctx, accepted)
	if err != nil {
		return nil, nil, peerBehaviour{}, 0, err
	}
	unresolved := map[string][]string{}
	for name, why := range authUnresolved {
		unresolved[name] = append(unresolved[name], why+": the peer's challenges are passed back")
	}
	for name, why := range caUnresolved {
		unresolved[name] = append(unresolved[name], why+": TLS connections to the peer fail")
	}
	if slices.ContainsFunc(accepted, func(p *sipv1alpha1.Peer) bool { return len(peerSecretRefs(p)) > 0 }) {
		next = minPositive(next, credentialsEvery)
	}
	shared := tlsSharedDestinations(sets)
	for i := range list.Items {
		p := &list.Items[i]
		if err := r.writePeerStatus(ctx, p, kc.Name, conflicts, setIDOf(sets, p.Name), resolved, resolveErrs, unresolved, shared); err != nil {
			return nil, nil, peerBehaviour{}, 0, err
		}
	}

	if len(kc.Spec.TrustedPeers) > 0 {
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{
			Type: conditionDeprecated, Status: metav1.ConditionTrue, Reason: "TrustedPeers", ObservedGeneration: kc.Generation,
			Message: "spec.trustedPeers is deprecated: write a Peer for each entry (its name stays the tag), then remove it",
		})
	} else {
		meta.RemoveStatusCondition(&status.Conditions, conditionDeprecated)
	}
	behaviour := renderPeerBehaviour(accepted, fleets, creds)
	behaviour.cas = cas
	return claims, sets, behaviour, next, nil
}

// defaultResolver resolves Peers' DNS names when the reconciler has no Resolver.
var defaultResolver NameResolver = &dnsResolver{}

func namesParent(p *sipv1alpha1.Peer, kc string) bool {
	return slices.ContainsFunc(p.Spec.ParentRefs, func(r sipv1alpha1.PeerParentRef) bool { return r.Name == kc })
}

// writePeerStatus brings the Peer's status up to date: its status.parents entry for the fleet (Accepted, or not for
// the reason in conflicts, while the Peer names the fleet, and no entry once it doesn't), and, while it names the
// fleet, its resolved names and Resolved condition. setID is its destinations' dispatcher set, if it has one: without
// one it has no Available condition either. unresolved says why a Peer's authSecretRef gives no credentials, and
// shared which TLS Peers' destinations share an address (TLSConnectionShared).
func (r *KamailioClusterReconciler) writePeerStatus(ctx context.Context, p *sipv1alpha1.Peer, kc string, conflicts map[string]string, setID *int32, resolved map[string][]netip.Addr, errs map[string]error, unresolved map[string][]string, shared map[string]string) error {
	want := p.Status.DeepCopy()
	i := slices.IndexFunc(want.Parents, func(s sipv1alpha1.PeerParentStatus) bool { return s.ParentRef.Name == kc })
	switch {
	case !namesParent(p, kc) || p.DeletionTimestamp != nil:
		if i < 0 {
			return nil
		}
		want.Parents = slices.Delete(want.Parents, i, i+1)
	default:
		if i < 0 {
			want.Parents = append(want.Parents, sipv1alpha1.PeerParentStatus{ParentRef: sipv1alpha1.PeerParentRef{Name: kc}})
			i = len(want.Parents) - 1
		}
		cond := metav1.Condition{Type: sipv1alpha1.PeerAccepted, Status: metav1.ConditionTrue, Reason: sipv1alpha1.PeerReasonAccepted,
			Message: "its sources are in the permissions table", ObservedGeneration: p.Generation}
		if why, ok := conflicts[p.Name]; ok {
			cond.Status, cond.Reason, cond.Message = metav1.ConditionFalse, sipv1alpha1.PeerReasonConflicted, why
		}
		meta.SetStatusCondition(&want.Parents[i].Conditions, cond)
		want.Parents[i].SetID = setID
		if setID == nil {
			meta.RemoveStatusCondition(&want.Parents[i].Conditions, sipv1alpha1.PeerAvailable)
		}
		setRefsResolved(&want.Parents[i], p, unresolved)
		if why, ok := shared[p.Name]; ok {
			meta.SetStatusCondition(&want.Parents[i].Conditions, metav1.Condition{Type: sipv1alpha1.PeerTLSConnectionShared, Status: metav1.ConditionTrue,
				Reason: sipv1alpha1.PeerReasonSharedDestination, Message: why, ObservedGeneration: p.Generation})
		} else {
			meta.RemoveStatusCondition(&want.Parents[i].Conditions, sipv1alpha1.PeerTLSConnectionShared)
		}
		setResolved(want, p, resolved, errs)
		setTLSVerification(want, p)
	}
	if equalJSON(&p.Status, want) {
		return nil
	}
	p.Status = *want
	if err := r.Status().Update(ctx, p); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		return err
	}
	// A conflict means the Peer changed meanwhile: its update event brings the fleet back here.
	return nil
}

// peerSecretRefs names the Secrets a Peer reads: its authSecretRef's and its caSecretRef's.
func peerSecretRefs(p *sipv1alpha1.Peer) []string {
	var refs []string
	if p.Spec.AuthSecretRef != nil {
		refs = append(refs, p.Spec.AuthSecretRef.Name)
	}
	if p.Spec.TLS != nil && p.Spec.TLS.CASecretRef != nil {
		refs = append(refs, p.Spec.TLS.CASecretRef.Name)
	}
	return refs
}

// setRefsResolved sets the parent entry's ResolvedRefs condition for a Peer with an authSecretRef or a caSecretRef,
// and removes it from one with neither.
func setRefsResolved(parent *sipv1alpha1.PeerParentStatus, p *sipv1alpha1.Peer, unresolved map[string][]string) {
	refs := peerSecretRefs(p)
	if len(refs) == 0 {
		meta.RemoveStatusCondition(&parent.Conditions, sipv1alpha1.PeerResolvedRefs)
		return
	}
	cond := metav1.Condition{Type: sipv1alpha1.PeerResolvedRefs, Status: metav1.ConditionTrue, Reason: sipv1alpha1.PeerReasonResolvedRefs,
		Message: "Secrets " + strings.Join(refs, ", ") + " hold what the Peer needs", ObservedGeneration: p.Generation}
	if len(refs) == 1 {
		cond.Message = "Secret " + refs[0] + " holds what the Peer needs"
	}
	if why, ok := unresolved[p.Name]; ok {
		slices.Sort(why)
		cond.Status, cond.Reason, cond.Message = metav1.ConditionFalse, sipv1alpha1.PeerReasonRefNotResolved, strings.Join(why, "; ")
	}
	meta.SetStatusCondition(&parent.Conditions, cond)
}

// setTLSVerification warns, in the Peer's conditions, that the certificate a TLS Peer presents isn't checked.
func setTLSVerification(status *sipv1alpha1.PeerStatus, p *sipv1alpha1.Peer) {
	if p.Spec.TLS == nil || p.Spec.TLS.Verify != sipv1alpha1.PeerTLSVerifyNone {
		meta.RemoveStatusCondition(&status.Conditions, sipv1alpha1.PeerTLSVerification)
		return
	}
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: sipv1alpha1.PeerTLSVerification,
		Status: metav1.ConditionFalse, Reason: sipv1alpha1.PeerReasonVerificationOff, ObservedGeneration: p.Generation,
		Message: "spec.tls.verify is None: the certificate the peer presents isn't checked, so anyone on the path can pose as it"})
}

// setResolved writes the addresses of the Peer's DNS names, and whether each resolved, into status.
func setResolved(status *sipv1alpha1.PeerStatus, p *sipv1alpha1.Peer, resolved map[string][]netip.Addr, errs map[string]error) {
	status.Resolved = nil
	var failed []string
	for _, src := range p.Spec.Sources {
		if !isDNSName(src) {
			continue
		}
		rn := sipv1alpha1.PeerResolvedName{Name: src}
		for _, a := range resolved[src] {
			rn.Addresses = append(rn.Addresses, a.String())
		}
		status.Resolved = append(status.Resolved, rn)
		if err := errs[src]; err != nil {
			failed = append(failed, err.Error())
		}
	}
	if status.Resolved == nil {
		meta.RemoveStatusCondition(&status.Conditions, sipv1alpha1.PeerResolved)
		return
	}
	cond := metav1.Condition{Type: sipv1alpha1.PeerResolved, Status: metav1.ConditionTrue, Reason: sipv1alpha1.PeerReasonResolved,
		Message: "every name in sources resolved", ObservedGeneration: p.Generation}
	if len(failed) > 0 {
		cond.Status, cond.Reason = metav1.ConditionFalse, sipv1alpha1.PeerReasonResolveFailed
		cond.Message = strings.Join(failed, "; ") + " (the last addresses stay in use)"
	}
	meta.SetStatusCondition(&status.Conditions, cond)
}

// peerToParents maps a Peer to the KamailioClusters it names. Controller-runtime calls it with both the old and the
// new object on an update, so a fleet a Peer stops naming hears of it too.
func peerToParents(_ context.Context, o client.Object) []reconcile.Request {
	p, ok := o.(*sipv1alpha1.Peer)
	if !ok {
		return nil
	}
	out := make([]reconcile.Request, 0, len(p.Spec.ParentRefs))
	for _, ref := range p.Spec.ParentRefs {
		out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: p.Namespace, Name: ref.Name}})
	}
	return out
}
