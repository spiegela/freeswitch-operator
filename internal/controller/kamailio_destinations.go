package controller

import (
	"context"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
)

const (
	// peerTableKey is the htable naming each Peer's dispatcher set (set::<peer>) and each destination's Peer
	// (dst::<uri>), for route[PEER_SET] and the dispatcher's event routes.
	peerTableKey = "peer"
	// peerAvailableEvery is how often the reconciler reads the dispatcher's view of Peers' destinations while a
	// fleet has any: its probes run every 10 s (ds_ping_interval).
	peerAvailableEvery = 10 * time.Second
)

// targetLister lists the destinations a Kamailio holds, by set, with their state (dispatcher.list).
type targetLister interface {
	Targets(ctx context.Context) (map[int32][]dispatcherTarget, error)
}

// peerSet is a Peer's destinations as a dispatcher set of one KamailioCluster.
type peerSet struct {
	peer  *sipv1alpha1.Peer
	setID int32
}

// assignPeerSets gives each Peer with destinations that the fleet accepted (none in conflicts) a dispatcher set from
// PeerSetIDMin up: the one its status already records for the fleet, unless an older Peer holds it, else the lowest
// free one. Oldest first, as peerClaims, so a Peer keeps its set for as long as it has destinations.
func assignPeerSets(peers []*sipv1alpha1.Peer, kc string, conflicts map[string]string) []peerSet {
	peers = slices.Clone(peers)
	slices.SortFunc(peers, func(a, b *sipv1alpha1.Peer) int {
		if c := a.CreationTimestamp.Compare(b.CreationTimestamp.Time); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	var out []peerSet
	taken := map[int32]bool{}
	var unassigned []*sipv1alpha1.Peer
	for _, p := range peers {
		if _, conflicted := conflicts[p.Name]; conflicted || len(p.Spec.Destinations) == 0 {
			continue
		}
		if id := recordedSetID(p, kc); id >= sipv1alpha1.PeerSetIDMin && !taken[id] {
			taken[id] = true
			out = append(out, peerSet{peer: p, setID: id})
			continue
		}
		unassigned = append(unassigned, p)
	}
	next := int32(sipv1alpha1.PeerSetIDMin)
	for _, p := range unassigned {
		for taken[next] {
			next++
		}
		taken[next] = true
		out = append(out, peerSet{peer: p, setID: next})
	}
	slices.SortFunc(out, func(a, b peerSet) int { return int(a.setID - b.setID) })
	return out
}

// recordedSetID is the set the Peer's status records for the fleet, or zero.
func recordedSetID(p *sipv1alpha1.Peer, kc string) int32 {
	for _, s := range p.Status.Parents {
		if s.ParentRef.Name == kc && s.SetID != nil {
			return *s.SetID
		}
	}
	return 0
}

// setIDOf is the set sets gives the Peer, or nil.
func setIDOf(sets []peerSet, peer string) *int32 {
	for _, s := range sets {
		if s.peer.Name == peer {
			id := s.setID
			return &id
		}
	}
	return nil
}

// peerDispatcherList renders the Peers' sets as dispatcher.list lines, to follow the fleets', and the URIs in each.
// The list order is the failover order: the priority algorithm (8) takes the highest priority first. Each
// destination is probed (flag 8) unless it asked for no health checks, and is sent to from the "public" listener.
// A TLS Peer's destinations are sent to from "public-tls" when tls (the fleet has its TLS listener), and probed by
// route[TLS_PROBE] instead, with the Peer's client profile, which the dispatcher's own probes can't carry: flag 0,
// active until a probe fails. Without the listener they are inactive (flag 1): nothing could reach them.
func peerDispatcherList(sets []peerSet, tls bool) (string, map[int32][]string) {
	var b strings.Builder
	uris := map[int32][]string{}
	for _, s := range sets {
		dests := s.peer.Spec.Destinations
		uris[s.setID] = []string{}
		fmt.Fprintf(&b, "# set %d: Peer %s\n", s.setID, s.peer.Name)
		for i, d := range dests {
			uri := peerDestinationURI(s.peer, d)
			flags, sock := kamailioProbingFlag, "public"
			switch {
			case isTLSPeer(s.peer) && tls:
				flags, sock = "0", "public-tls"
			case isTLSPeer(s.peer):
				flags = "1"
			case d.HealthCheck != nil && !*d.HealthCheck:
				flags = "0"
			}
			fmt.Fprintf(&b, "%d %s %s %d duid=%s-%d;sockname=%s\n", s.setID, uri, flags, len(dests)-i, s.peer.Name, i, sock)
			uris[s.setID] = append(uris[s.setID], uri)
		}
	}
	return b.String(), uris
}

// peerDestinationURI is a destination's URI as Kamailio holds it: with the Peer's spec.transport when the URI names
// none (the API refuses one that names another).
func peerDestinationURI(p *sipv1alpha1.Peer, d sipv1alpha1.PeerDestination) string {
	if p.Spec.Transport == nil || strings.Contains(d.URI, ";transport=") {
		return d.URI
	}
	return d.URI + ";transport=" + strings.ToLower(string(*p.Spec.Transport))
}

// peerTable renders the peer htable: each Peer's set (set::<peer>) and each destination's Peer (dst::<uri>), with
// the Peers' and fleets' behaviour keys (renderPeerBehaviour). With tls, each TLS destination route[TLS_PROBE] probes
// (all but those that asked for no health checks) names its Peer under tlsp::<uri>.
//
// shortcut: a URI two Peers share names the older one, for the gauge's peer label; key dst:: by set if the
// dispatcher's event routes ever see one.
func peerTable(sets []peerSet, behaviour map[string]string, tls bool) (content string, want []string) {
	entries := maps.Clone(behaviour)
	if entries == nil {
		entries = map[string]string{}
	}
	for _, s := range sets {
		entries["set::"+s.peer.Name] = strconv.Itoa(int(s.setID))
		for _, d := range s.peer.Spec.Destinations {
			uri := peerDestinationURI(s.peer, d)
			if _, ok := entries["dst::"+uri]; !ok {
				entries["dst::"+uri] = s.peer.Name
			}
			if tls && isTLSPeer(s.peer) && (d.HealthCheck == nil || *d.HealthCheck) {
				entries["tlsp::"+uri] = s.peer.Name
			}
		}
	}
	return htableContent(entries)
}

// syncPeerAvailable reads each active Kamailio's dispatcher (dispatcher.list) and sets each Peer's Available
// condition for the fleet: how many of its destinations are up on every pod read, a destination never probed
// counting as up. It writes a Peer's status only when that changes, so a flapping destination costs no API writes.
// A Peer whose set no pod holds yet (the reload is pending) keeps its condition. It returns how long until the next
// look, or zero when the fleet has no Peer destinations.
func (r *KamailioClusterReconciler) syncPeerAvailable(ctx context.Context, kc *sipv1alpha1.KamailioCluster, fleet fleetRef, cfg kamailioSettings, token string, sets []peerSet, pods []corev1.Pod) time.Duration {
	recordPeerDestinations(fleet, sets)
	if len(sets) == 0 || r.NewNotifier == nil {
		return 0
	}
	log := logf.FromContext(ctx)
	var views []map[int32][]dispatcherTarget
	for i := range pods {
		p := &pods[i]
		if memberState(p) != sipv1alpha1.MemberActive || p.Status.PodIP == "" {
			continue
		}
		lister, ok := r.NewNotifier("http://"+net.JoinHostPort(p.Status.PodIP, strconv.Itoa(int(cfg.rpcPort)))+"/RPC", token).(targetLister)
		if !ok {
			continue
		}
		have, err := lister.Targets(ctx)
		if err != nil {
			log.Info("could not read a Kamailio's dispatcher for Peers' destinations", "pod", p.Name, "detail", err.Error())
			continue
		}
		views = append(views, have)
	}
	for _, s := range sets {
		up, total, ok := destinationsUp(s, views)
		if !ok {
			continue
		}
		if err := r.writePeerAvailable(ctx, s.peer, kc.Name, up, total); err != nil {
			log.Error(err, "could not write a Peer's Available condition", "peer", s.peer.Name)
		}
	}
	return peerAvailableEvery
}

// destinationsUp counts the set's destinations up on every view holding the set: neither inactive nor disabled. ok is
// false when no view holds it.
func destinationsUp(s peerSet, views []map[int32][]dispatcherTarget) (up, total int, ok bool) {
	total = len(s.peer.Spec.Destinations)
	for _, d := range s.peer.Spec.Destinations {
		upEverywhere := true
		for _, v := range views {
			targets, has := v[s.setID]
			if !has {
				continue
			}
			ok = true
			uri := peerDestinationURI(s.peer, d)
			i := slices.IndexFunc(targets, func(t dispatcherTarget) bool { return t.URI == uri })
			if i < 0 || targets[i].inactive() || strings.HasPrefix(targets[i].Flags, "D") {
				upEverywhere = false
			}
		}
		if upEverywhere {
			up++
		}
	}
	return up, total, ok
}

// writePeerAvailable sets the Peer's Available condition for the fleet, writing status only if it changed.
func (r *KamailioClusterReconciler) writePeerAvailable(ctx context.Context, p *sipv1alpha1.Peer, kc string, up, total int) error {
	want := p.Status.DeepCopy()
	i := slices.IndexFunc(want.Parents, func(s sipv1alpha1.PeerParentStatus) bool { return s.ParentRef.Name == kc })
	if i < 0 {
		return nil
	}
	cond := metav1.Condition{Type: sipv1alpha1.PeerAvailable, Status: metav1.ConditionTrue, Reason: sipv1alpha1.PeerReasonDestinationsUp,
		Message: fmt.Sprintf("%d/%d destinations up", up, total), ObservedGeneration: p.Generation}
	if up == 0 {
		cond.Status, cond.Reason = metav1.ConditionFalse, sipv1alpha1.PeerReasonDestinationsDown
	}
	meta.SetStatusCondition(&want.Parents[i].Conditions, cond)
	if equalJSON(&p.Status, want) {
		return nil
	}
	p.Status = *want
	if err := r.Status().Update(ctx, p); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		return err
	}
	return nil
}
