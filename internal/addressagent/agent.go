// Package addressagent is the per-node half of a SIPAddressPool whose addresses reach a node at an address the node
// doesn't already have: an AWS Elastic IP associated with a secondary private address, or an address MetalLB
// announces (a Local datapath). The network sends the traffic to the node, but the kernel drops it, and a pod can't
// bind the address, until the address is on an interface. The agent runs on each node, puts the bind addresses the
// pools give its node on the interface that holds the node's own address, and reports what its node has on its own
// pod; the pool marks each address ready from that report before the fleets' pods are given it.
package addressagent

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
	"github.com/spiegela/freeswitch-operator/internal/addresspool"
)

// labelSuffix marks the addresses the agent adds (the IPv4 address label <interface>:sip), so it only ever removes
// its own.
const labelSuffix = ":sip"

// liveTimeout bounds the read of the pools past the cache, which a node cut off from the cluster waits out each pass.
const liveTimeout = 2 * time.Second

// Addr is an IPv4 address on an interface.
type Addr struct {
	IP    netip.Addr
	Label string
}

// Link is a network interface.
type Link struct {
	Name  string
	Index int
}

// Links is the node's network configuration, as far as the agent touches it.
type Links interface {
	// Interface returns the interface that holds hostIP, and every IPv4 address on any interface.
	Interface(hostIP netip.Addr) (Link, []Addr, error)
	// Add puts ip/32 on the interface with a label.
	Add(link Link, ip netip.Addr, label string) error
	// Del takes ip off the interface.
	Del(link Link, ip netip.Addr) error
	// Announce broadcasts that this node holds ip (a gratuitous ARP), so its neighbours send to it.
	Announce(link Link, ip netip.Addr) error
}

// Agent keeps one node's bind addresses on its interface.
type Agent struct {
	Client client.Client
	// Live reads the pools from the API server, past Client's cache.
	Live  client.Reader
	Links Links
	// Node is the node's name; HostIP its own address.
	Node   string
	HostIP netip.Addr
	// Pod is the agent's own pod, which it annotates.
	Pod types.NamespacedName
}

// Sync is one pass: add what the pools give this node, remove what the agent added that no pool gives it, and
// report the result on the agent's pod.
//
// It never removes an address a pool that can't read its provider names anywhere in its status, so a provider
// outage never takes an address off a node with calls on it, while other pools' moved addresses still leave. Deleting
// a pool does take its addresses off the nodes' interfaces: delete one only when no fleet uses it.
//
// It says whether the node holds a MetalLB pool's address, which wants another pass soon. A node that was cut off
// while its address moved comes back claiming it: MetalLB there broadcasts so from its stale cache, the neighbours
// believe it, and nothing corrects them once it lets go. So a holder reads the pools from the API server, not from a
// cache that may take a while to reconnect, and announces its address as long as they say it is this node's.
func (a *Agent) Sync(ctx context.Context) (bool, error) {
	log := logf.FromContext(ctx)
	var pools sipv1alpha1.SIPAddressPoolList
	if err := a.Client.List(ctx, &pools); err != nil {
		return false, err
	}
	holds, live := len(a.announced(pools.Items)) > 0, false
	if holds {
		lctx, cancel := context.WithTimeout(ctx, liveTimeout)
		var now sipv1alpha1.SIPAddressPoolList
		err := a.Live.List(lctx, &now)
		cancel()
		if err != nil {
			// Cut off, or the API server is down: keep the address, but don't claim it.
			log.V(1).Info("could not read the pools from the API server", "error", err.Error())
		} else {
			pools, live = now, true
		}
	}
	want := map[netip.Addr]bool{}
	keep := map[netip.Addr]bool{} // named by a pool whose status may be stale
	for _, p := range pools.Items {
		if !addresspool.ProviderRead(&p.Status) {
			for _, pa := range p.Status.Addresses {
				if ip, err := netip.ParseAddr(pa.BindAddress); err == nil {
					keep[ip] = true
				}
			}
		}
		for _, s := range addresspool.NodeBindAddresses(&p.Status, a.Node) {
			ip, err := netip.ParseAddr(s)
			if err != nil || !ip.Is4() {
				log.Info("ignoring a bind address that isn't IPv4", "pool", p.Name, "address", s)
				continue
			}
			want[ip] = true
		}
	}

	link, all, err := a.Links.Interface(a.HostIP)
	if err != nil {
		return holds, err
	}
	iface := link.Name
	label := iface + labelSuffix
	if len(label) > 15 {
		return holds, fmt.Errorf("interface name %q is too long for the address label %q (15 characters at most)", iface, label)
	}
	have := map[netip.Addr]Addr{}
	for _, ad := range all {
		have[ad.IP] = ad
	}
	for _, ip := range slices.SortedFunc(maps.Keys(want), netip.Addr.Compare) {
		if _, ok := have[ip]; ok {
			continue // already there, ours or not (the node's own address, for a pool switched from Primary)
		}
		log.Info("adding bind address", "address", ip, "interface", iface)
		if err := a.Links.Add(link, ip, label); err != nil {
			return holds, fmt.Errorf("adding %s to %s: %w", ip, iface, err)
		}
		have[ip] = Addr{IP: ip, Label: label}
	}
	for ip, ad := range have {
		if want[ip] || keep[ip] || ad.Label != label {
			continue
		}
		log.Info("removing bind address no pool gives this node", "address", ip, "interface", iface)
		if err := a.Links.Del(link, ip); err != nil {
			return holds, fmt.Errorf("removing %s from %s: %w", ip, iface, err)
		}
		delete(have, ip)
	}

	if live {
		for _, ip := range a.announced(pools.Items) {
			if err := a.Links.Announce(link, ip); err != nil {
				log.Error(err, "announcing a bind address", "address", ip, "interface", iface)
			}
		}
	}

	var present []string
	for ip := range want {
		if _, ok := have[ip]; ok {
			present = append(present, ip.String())
		}
	}
	slices.Sort(present)
	return holds, a.report(ctx, strings.Join(present, ","))
}

// announced is the addresses MetalLB pools give this node.
func (a *Agent) announced(pools []sipv1alpha1.SIPAddressPool) []netip.Addr {
	var out []netip.Addr
	for i := range pools {
		if pools[i].Spec.MetalLB == nil {
			continue
		}
		for _, s := range addresspool.NodeBindAddresses(&pools[i].Status, a.Node) {
			if ip, err := netip.ParseAddr(s); err == nil && ip.Is4() {
				out = append(out, ip)
			}
		}
	}
	return out
}

func (a *Agent) report(ctx context.Context, value string) error {
	var pod corev1.Pod
	if err := a.Client.Get(ctx, a.Pod, &pod); err != nil {
		return err
	}
	if cur, ok := pod.Annotations[sipv1alpha1.AgentBindAddressesAnnotation]; ok && cur == value {
		return nil
	}
	patch := client.MergeFrom(pod.DeepCopy())
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[sipv1alpha1.AgentBindAddressesAnnotation] = value
	return a.Client.Patch(ctx, &pod, patch)
}

// HostIPv4 is the node's IPv4 address, the one whose interface the agent uses: the first IPv4 address in hostIPs
// (status.hostIPs, comma-separated; on a dual-stack node the primary may be IPv6), else hostIP (status.hostIP).
func HostIPv4(hostIPs, hostIP string) (netip.Addr, error) {
	for s := range strings.SplitSeq(hostIPs+","+hostIP, ",") {
		if ip, err := netip.ParseAddr(strings.TrimSpace(s)); err == nil && ip.Is4() {
			return ip, nil
		}
	}
	return netip.Addr{}, fmt.Errorf("no IPv4 address in HOST_IPS %q or HOST_IP %q", hostIPs, hostIP)
}
