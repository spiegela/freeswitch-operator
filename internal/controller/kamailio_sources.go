package controller

import (
	"context"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
)

// kamailioSources is the KamailioSourcesAnnotation value for a fleet: every InternalIP of each node that a
// KamailioCluster dispatching to it may run on (its nodeSelector). Kamailio runs on the host network and sends to
// FreeSWITCH from its pod's own address, so these are its sources; listing every eligible node, not only where
// Kamailio runs now, admits a standby's node before it takes over.
func kamailioSources(ctx context.Context, c client.Reader, namespace, fleet string) (string, error) {
	var kcs sipv1alpha1.KamailioClusterList
	if err := c.List(ctx, &kcs, client.InNamespace(namespace)); err != nil {
		return "", err
	}
	var nodes *corev1.NodeList
	var out []string
	for _, kc := range kcs.Items {
		if !slices.ContainsFunc(kc.Spec.Dispatch, func(d sipv1alpha1.DispatchTarget) bool { return d.FreeswitchCluster == fleet }) {
			continue
		}
		if nodes == nil {
			nodes = &corev1.NodeList{}
			if err := c.List(ctx, nodes); err != nil {
				return "", err
			}
		}
		sel := labels.SelectorFromSet(kc.Spec.NodeSelector)
		for _, n := range nodes.Items {
			if !sel.Matches(labels.Set(n.Labels)) {
				continue
			}
			for _, a := range n.Status.Addresses {
				if a.Type == corev1.NodeInternalIP {
					out = append(out, a.Address)
				}
			}
		}
	}
	if len(out) == 0 {
		return "none", nil
	}
	slices.Sort(out)
	return strings.Join(slices.Compact(out), "\n"), nil
}

// syncKamailioSources writes the fleet's Kamailio sources on each of its pods.
func syncKamailioSources(ctx context.Context, c client.Client, namespace, fleet string, pods []corev1.Pod) error {
	want, err := kamailioSources(ctx, c, namespace, fleet)
	if err != nil {
		return err
	}
	for i := range pods {
		p := &pods[i]
		if p.DeletionTimestamp != nil || p.Annotations[sipv1alpha1.KamailioSourcesAnnotation] == want {
			continue
		}
		patch := client.MergeFrom(p.DeepCopy())
		if p.Annotations == nil {
			p.Annotations = map[string]string{}
		}
		p.Annotations[sipv1alpha1.KamailioSourcesAnnotation] = want
		if err := c.Patch(ctx, p, patch); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// dispatchedFleets maps a KamailioCluster to the fleets it dispatches to.
func dispatchedFleets(kc *sipv1alpha1.KamailioCluster) []reconcile.Request {
	out := make([]reconcile.Request, 0, len(kc.Spec.Dispatch))
	for _, d := range kc.Spec.Dispatch {
		out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: kc.Namespace, Name: d.FreeswitchCluster}})
	}
	return out
}

// nodeToDispatchedFleets maps a node to the fleets dispatched to by a KamailioCluster that may run on it, whose
// Kamailio sources include its addresses.
func nodeToDispatchedFleets(ctx context.Context, c client.Reader, node *corev1.Node) []reconcile.Request {
	var kcs sipv1alpha1.KamailioClusterList
	if err := c.List(ctx, &kcs); err != nil {
		return nil
	}
	var out []reconcile.Request
	for i := range kcs.Items {
		if labels.SelectorFromSet(kcs.Items[i].Spec.NodeSelector).Matches(labels.Set(node.Labels)) {
			out = append(out, dispatchedFleets(&kcs.Items[i])...)
		}
	}
	return out
}
