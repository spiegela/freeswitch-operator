package controller

import (
	"context"
	"slices"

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

// syncPeers decides whose sources the fleet takes (its Peers and spec.trustedPeers), writes each Peer's entry for
// this fleet in status.parents (and removes it from a Peer that no longer names the fleet), and sets the fleet's
// Deprecated condition while spec.trustedPeers is used.
func (r *KamailioClusterReconciler) syncPeers(ctx context.Context, kc *sipv1alpha1.KamailioCluster, status *sipv1alpha1.KamailioClusterStatus) ([]sourceClaim, error) {
	var list sipv1alpha1.PeerList
	if err := r.List(ctx, &list, client.InNamespace(kc.Namespace)); err != nil {
		return nil, err
	}
	var attached []sipv1alpha1.Peer
	for _, p := range list.Items {
		if p.DeletionTimestamp == nil && namesParent(&p, kc.Name) {
			attached = append(attached, p)
		}
	}
	claims, conflicts := peerClaims(kc.Spec.TrustedPeers, attached)
	for i := range list.Items {
		if err := r.writePeerParent(ctx, &list.Items[i], kc.Name, conflicts); err != nil {
			return nil, err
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
	return claims, nil
}

func namesParent(p *sipv1alpha1.Peer, kc string) bool {
	return slices.ContainsFunc(p.Spec.ParentRefs, func(r sipv1alpha1.PeerParentRef) bool { return r.Name == kc })
}

// writePeerParent brings the Peer's status.parents entry for the fleet up to date: Accepted, or not for the reason in
// conflicts, while the Peer names the fleet, and no entry once it doesn't.
func (r *KamailioClusterReconciler) writePeerParent(ctx context.Context, p *sipv1alpha1.Peer, kc string, conflicts map[string]string) error {
	parents := slices.Clone(p.Status.Parents)
	i := slices.IndexFunc(parents, func(s sipv1alpha1.PeerParentStatus) bool { return s.ParentRef.Name == kc })
	switch {
	case !namesParent(p, kc) || p.DeletionTimestamp != nil:
		if i < 0 {
			return nil
		}
		parents = slices.Delete(parents, i, i+1)
	default:
		if i < 0 {
			parents = append(parents, sipv1alpha1.PeerParentStatus{ParentRef: sipv1alpha1.PeerParentRef{Name: kc}})
			i = len(parents) - 1
		}
		parents[i].Conditions = slices.Clone(parents[i].Conditions)
		cond := metav1.Condition{Type: sipv1alpha1.PeerAccepted, Status: metav1.ConditionTrue, Reason: sipv1alpha1.PeerReasonAccepted,
			Message: "its sources are in the permissions table", ObservedGeneration: p.Generation}
		if why, ok := conflicts[p.Name]; ok {
			cond.Status, cond.Reason, cond.Message = metav1.ConditionFalse, sipv1alpha1.PeerReasonConflicted, why
		}
		meta.SetStatusCondition(&parents[i].Conditions, cond)
	}
	if equalJSON(p.Status.Parents, parents) {
		return nil
	}
	p.Status.Parents = parents
	if err := r.Status().Update(ctx, p); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		return err
	}
	// A conflict means the Peer changed meanwhile: its update event brings the fleet back here.
	return nil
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
