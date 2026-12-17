package controller

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
)

// backendSourcesEvery is how often a fleet's spec.backends.sources names are resolved again.
const backendSourcesEvery = time.Minute

// none is what an address annotation holds when there is nothing to list.
const none = "none"

// backendSources are the addresses and CIDRs that may place calls through the fleet (spec.backends), sorted: each
// ready endpoint of serviceRefs' Services with its node's InternalIP (kind's masquerade, and any network like it,
// shows a pod's traffic to another node as its node's), and sources' CIDRs and the addresses of their names. When a
// name fails to resolve, the list already in status stands, and the error says so. It also returns when to look
// again, for names.
func (r *FreeswitchClusterReconciler) backendSources(ctx context.Context, fsc *sipv1alpha1.FreeswitchCluster) ([]string, time.Duration, error) {
	b := fsc.Spec.Backends
	if b == nil {
		return nil, 0, nil
	}
	var out []string
	nodeIP := map[string][]string{}
	for _, ref := range b.ServiceRefs {
		var eps discoveryv1.EndpointSliceList
		if err := r.List(ctx, &eps, client.InNamespace(fsc.Namespace), client.MatchingLabels{discoveryv1.LabelServiceName: ref.Name}); err != nil {
			return nil, 0, err
		}
		for _, s := range eps.Items {
			for _, ep := range s.Endpoints {
				if ep.Conditions.Ready != nil && !*ep.Conditions.Ready {
					continue
				}
				out = append(out, ep.Addresses...)
				if ep.NodeName == nil {
					continue
				}
				ips, ok := nodeIP[*ep.NodeName]
				if !ok {
					var n corev1.Node
					if err := r.Get(ctx, types.NamespacedName{Name: *ep.NodeName}, &n); client.IgnoreNotFound(err) != nil {
						return nil, 0, err
					}
					for _, a := range n.Status.Addresses {
						if a.Type == corev1.NodeInternalIP {
							ips = append(ips, a.Address)
						}
					}
					nodeIP[*ep.NodeName] = ips
				}
				out = append(out, ips...)
			}
		}
	}
	var next time.Duration
	resolver := r.Resolver
	if resolver == nil {
		resolver = defaultResolver
	}
	for _, src := range b.Sources {
		if p, err := netip.ParsePrefix(src); err == nil {
			out = append(out, p.Masked().String())
			continue
		}
		next = backendSourcesEvery
		addrs, _, err := resolver.Resolve(ctx, src)
		if err != nil {
			return fsc.Status.BackendSources, next, fmt.Errorf("resolving spec.backends source %s: %w", src, err)
		}
		for _, a := range addrs {
			out = append(out, a.String())
		}
	}
	slices.Sort(out)
	return slices.Compact(out), next, nil
}

// kamailioAddress is the KamailioAddressAnnotation value for a fleet: the signaling address of the KamailioCluster
// that dispatches to it (by name, the first, should several), which the active proxy holds; or none.
func kamailioAddress(ctx context.Context, c client.Reader, namespace, fleet string) (string, error) {
	var kcs sipv1alpha1.KamailioClusterList
	if err := c.List(ctx, &kcs, client.InNamespace(namespace)); err != nil {
		return "", err
	}
	slices.SortFunc(kcs.Items, func(a, b sipv1alpha1.KamailioCluster) int { return strings.Compare(a.Name, b.Name) })
	for _, kc := range kcs.Items {
		if slices.ContainsFunc(kc.Spec.Dispatch, func(d sipv1alpha1.DispatchTarget) bool { return d.FreeswitchCluster == fleet }) &&
			len(kc.Status.SignalingAddresses) > 0 {
			return kc.Status.SignalingAddresses[0], nil
		}
	}
	return none, nil
}

// transferTimes are spec.transfers' ringSeconds and notifySeconds, with the API's defaults when unset.
func transferTimes(t *sipv1alpha1.FleetTransfers) (ring, notify int32) {
	ring, notify = 30, 10
	if t != nil && t.RingSeconds > 0 {
		ring = t.RingSeconds
	}
	if t != nil && t.NotifySeconds > 0 {
		notify = t.NotifySeconds
	}
	return ring, notify
}

// transfersInfo is the TransfersAnnotation value for spec.transfers: ring, notify and hosts, as bin/transfers.sh in
// the FreeSWITCH config reads them, and nodes, the fleet's own addresses, for bin/kamailio-acl.sh: one node finishes
// an attended transfer whose other call is on another by sending it an INVITE with Replaces.
func transfersInfo(t *sipv1alpha1.FleetTransfers, pods []corev1.Pod) string {
	ring, notify := transferTimes(t)
	hosts := ""
	if t != nil {
		hosts = strings.Join(t.Hosts, " ")
	}
	return fmt.Sprintf("ring=%d\nnotify=%d\nhosts=%s\nnodes=%s", ring, notify, hosts, strings.Join(nodeAddresses(pods), " "))
}

// nodeAddresses are the fleet's pods' addresses and their nodes' (which a network that masquerades shows instead),
// sorted.
func nodeAddresses(pods []corev1.Pod) []string {
	var out []string
	for _, p := range pods {
		for _, ip := range p.Status.PodIPs {
			out = append(out, ip.IP)
		}
		if p.Status.HostIP != "" {
			out = append(out, p.Status.HostIP)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// syncPodAnnotation writes an annotation's value on each of the fleet's pods that doesn't have it.
func syncPodAnnotation(ctx context.Context, c client.Client, pods []corev1.Pod, key, want string) error {
	for i := range pods {
		p := &pods[i]
		if p.DeletionTimestamp != nil || p.Annotations[key] == want {
			continue
		}
		patch := client.MergeFrom(p.DeepCopy())
		if p.Annotations == nil {
			p.Annotations = map[string]string{}
		}
		p.Annotations[key] = want
		if err := c.Patch(ctx, p, patch); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// syncOutboundAnnotations writes on each pod where its backends' calls go (the Kamailio address) and who may place
// them (the backend sources), and the sources in status. It returns when to look again.
func (r *FreeswitchClusterReconciler) syncOutboundAnnotations(ctx context.Context, fsc *sipv1alpha1.FreeswitchCluster, pods []corev1.Pod, status *sipv1alpha1.FreeswitchClusterStatus) (time.Duration, error) {
	addr, err := kamailioAddress(ctx, r.Client, fsc.Namespace, fsc.Name)
	if err != nil {
		return 0, err
	}
	if err := syncPodAnnotation(ctx, r.Client, pods, sipv1alpha1.KamailioAddressAnnotation, addr); err != nil {
		return 0, err
	}
	if err := syncPodAnnotation(ctx, r.Client, pods, sipv1alpha1.TransfersAnnotation, transfersInfo(fsc.Spec.Transfers, pods)); err != nil {
		return 0, err
	}
	sources, next, resolveErr := r.backendSources(ctx, fsc)
	if resolveErr != nil && sources == nil {
		return next, resolveErr
	}
	status.BackendSources = sources
	want := none
	if len(sources) > 0 {
		want = strings.Join(sources, "\n")
	}
	if err := syncPodAnnotation(ctx, r.Client, pods, sipv1alpha1.BackendSourcesAnnotation, want); err != nil {
		return 0, err
	}
	if resolveErr != nil {
		r.event(fsc, corev1.EventTypeWarning, "BackendSourceUnresolved", "Resolve", "%s; the last addresses stay in use", resolveErr)
	}
	return next, nil
}
