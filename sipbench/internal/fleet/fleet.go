// Package fleet lets scenarios act on the FreeSWITCH fleet under test, a FreeswitchCluster on Kubernetes: drain
// the node a call is on or take it off the network, roll the fleet, break and restore its config, and watch its
// status. It talks to the API server with client-go and doesn't import the operator, so the bench stays its own
// module.
package fleet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/client-go/util/retry"
	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/utils/ptr"
)

// RollEnv is the environment variable Roll sets on the fleet's pods.
const RollEnv = "SIPBENCH_ROLL"

// fieldManager is who sipbench's server-side writes are recorded as.
const fieldManager = "sipbench"

// ClusterLabel names the FreeswitchCluster a pod belongs to. The operator's own label; the bench doesn't import it.
const ClusterLabel = "sip.instruments.com/cluster"

// FreeswitchContainer is the FreeSWITCH container's name in a fleet pod. The operator's own; the bench doesn't
// import it.
const FreeswitchContainer = "freeswitch"

// waitForAddressContainer is the init container that holds a fleet pod until its external address is bound. The
// operator's own name; the bench doesn't import it.
const waitForAddressContainer = "wait-for-address"

// ExternalAddressAnnotation is where the operator records the address a FreeSWITCH pod advertises to far ends
// (its SIPAddressPool's binding, or the node's address). The operator's own constant; the bench doesn't import it.
const ExternalAddressAnnotation = "sip.instruments.com/external-address"

// Member is one FreeSWITCH pod, as the FreeswitchCluster's status lists it.
type Member struct {
	Pod      string `json:"pod"`
	Node     string `json:"node,omitempty"`
	Address  string `json:"address,omitempty"`
	State    string `json:"state"`
	Revision string `json:"revision,omitempty"`
}

// MemberActive is the State of a member that is ready and taking calls.
const MemberActive = "Active"

// Status is what the scenarios need of a FreeswitchCluster.
type Status struct {
	Generation         int64
	ObservedGeneration int64
	// Want is spec.replicas.
	Want            int32
	Ready           int32
	Updated         int32
	CurrentRevision string
	UpdateRevision  string
	Members         []Member
	// Proxies are the KamailioClusters that dispatch to the fleet.
	Proxies []Proxy
	// LastFailover is the operator's record of the fleet's latest failover, if any.
	LastFailover *Failover
}

// Failover is the operator's record of a failover (its status.lastFailover), to the second. A time it didn't record
// is zero.
type Failover struct {
	Pod          string    `json:"pod"`
	PodUID       string    `json:"podUID"`
	Node         string    `json:"node"`
	SignalsSince time.Time `json:"signalsSince"`
	FailedAt     time.Time `json:"failedAt"`
	StartedAt    time.Time `json:"startedAt"`
	PodDeletedAt time.Time `json:"podDeletedAt"`
	CompletedAt  time.Time `json:"completedAt"`
}

// PodTimes is when a pod reached each step of its start, to the second, as Kubernetes records it. A step it hasn't
// reached is zero.
type PodTimes struct {
	UID     string
	Created time.Time
	// Scheduled is when it was bound to a node.
	Scheduled time.Time
	// AddressReady is when its wait-for-address init container finished: the pod's external address was bound.
	AddressReady time.Time
	// Started is when its FreeSWITCH container last started running.
	Started time.Time
	// Ready is when it last turned ready.
	Ready time.Time
}

// Proxy is a KamailioCluster that dispatches to the fleet, as its status shows it.
type Proxy struct {
	Name string
	// Destinations is the number of the fleet's nodes in the dispatcher list it last wrote.
	Destinations int32
	// Loaded reports whether every ready Kamailio pod holds that list.
	Loaded bool
	// SignalingAddresses are what it publishes for peers to allow-list for signaling (status.signalingAddresses).
	SignalingAddresses []string
	// MediaAddresses are what it publishes for the fleet's media (its status.media entry for the fleet).
	MediaAddresses []string
	// tables is its status.tables.
	tables []table
}

// Current reports whether every pod runs the latest template and takes calls, and every Kamailio that dispatches
// to the fleet holds a list of all of them. Until it does, the operator keeps asking Kamailio to reload, and a
// reload starts Kamailio's probing of each destination over: a node lost meanwhile stays in rotation longer.
func (s Status) Current() bool {
	if s.ObservedGeneration != s.Generation || int32(len(s.Members)) != s.Want {
		return false
	}
	for _, m := range s.Members {
		if m.State != MemberActive || m.Revision != s.UpdateRevision {
			return false
		}
	}
	for _, p := range s.Proxies {
		if !p.Loaded || p.Destinations != s.Want {
			return false
		}
	}
	return s.Ready == s.Want && s.Updated == s.Want
}

// MemberAt returns the member whose address is host.
func (s Status) MemberAt(host string) (Member, bool) {
	for _, m := range s.Members {
		if m.Address == host {
			return m, true
		}
	}
	return Member{}, false
}

// Member returns the member named pod.
func (s Status) Member(pod string) (Member, bool) {
	for _, m := range s.Members {
		if m.Pod == pod {
			return m, true
		}
	}
	return Member{}, false
}

// Fleet is the FreeSWITCH fleet a scenario acts on.
type Fleet interface {
	// Name is namespace/name.
	Name() string
	Status(ctx context.Context) (Status, error)
	// Cordon marks a node unschedulable, or schedulable again.
	Cordon(ctx context.Context, node string, unschedulable bool) error
	// Evict evicts a pod through the eviction API, so its PodDisruptionBudget applies, retrying while the
	// budget refuses.
	Evict(ctx context.Context, pod string) error
	// Roll sets RollEnv to value on the fleet's pod template.
	Roll(ctx context.Context, value string) error
	ConfigMapKey(ctx context.Context, name, key string) (string, error)
	SetConfigMapKey(ctx context.Context, name, key, value string) error
	// ExternalAddresses returns, by pod, each member's ExternalAddressAnnotation ("" for a pod without one). A
	// member whose pod is already gone is left out.
	ExternalAddresses(ctx context.Context) (map[string]string, error)
	// NodeReady reports whether a node's Ready condition is True.
	NodeReady(ctx context.Context, node string) (bool, error)
	// Unfence removes the operator's FencedTaint and FencedLabel (and its record, FencedByAnnotation) from a node
	// a failover fenced, and reports whether it had either.
	Unfence(ctx context.Context, node string) (bool, error)
	// StartBlackout starts a pod on node that takes the node off the network for d, BlackoutDelay after it
	// starts (sipbench blackout, from image), and returns the pod's name.
	StartBlackout(ctx context.Context, node string, d time.Duration, image string) (string, error)
	// StartSender starts a pod on node, on the pod network, that sends message (a raw scenario's template) to to
	// once (sipbench send, from image) and prints the start line of each answer; and returns the pod's name. Blackout
	// reports on it, PodLog gives what it printed, and DeletePod removes it.
	StartSender(ctx context.Context, node, image, to, message, bench string) (string, error)
	// Blackout reports on a pod StartBlackout started.
	Blackout(ctx context.Context, pod string) (BlackoutState, error)
	// ReadyPods names the pods in the fleet's namespace that match a label selector and are ready, those being
	// deleted left out.
	ReadyPods(ctx context.Context, selector string) ([]string, error)
	// PodLog returns a pod's log.
	PodLog(ctx context.Context, pod string) (string, error)
	// DeletePod deletes a pod; one already gone is no error.
	DeletePod(ctx context.Context, pod string) error
	// RequestFailover asks the operator to fail a member over now, as a person would: it annotates the pod
	// FailOverAnnotation=true.
	RequestFailover(ctx context.Context, pod string) error
	// DeletePodNow deletes a pod with no grace period, as for a lost node: the API server forgets it at once, so
	// its StatefulSet replaces it without waiting for the kubelet. One already gone is no error.
	DeletePodNow(ctx context.Context, pod string) error
	// Exec runs a command in one of a pod's containers and returns what it printed (stdout, then stderr). A
	// command that exits non-zero, or whose container dies under it, is an error, with the output so far.
	Exec(ctx context.Context, pod, container string, cmd ...string) (string, error)
	// PodTimes reports when a pod was created, scheduled, started and turned ready.
	PodTimes(ctx context.Context, pod string) (PodTimes, error)
	// Container reports on one of a pod's containers. A pod that is gone reads as a stopped container.
	Container(ctx context.Context, pod, container string) (ContainerState, error)
	// ProxyHolding returns the Kamailio pod in the fleet's namespace whose external address is addr (a ready one,
	// if two claim it), and whether there is one.
	ProxyHolding(ctx context.Context, addr string) (ProxyPod, bool, error)
	// ApplyPeer creates a Peer naming every KamailioCluster that dispatches to the fleet, or replaces its spec. match
	// and destinations, when not nil, are its spec.match and spec.destinations (anything that marshals to them as
	// JSON); behaviour's keys are further spec fields (numbers, hosts, refer, authSecretRef), as the API takes them.
	ApplyPeer(ctx context.Context, name string, sources []string, match, destinations any, behaviour map[string]any) error
	// ApplySecret creates or replaces a Secret in the fleet's namespace (a Peer's credentials).
	ApplySecret(ctx context.Context, name string, data map[string]string) error
	// DeleteSecret deletes a Secret; one already gone is no error.
	DeleteSecret(ctx context.Context, name string) error
	// RenewCertificate has cert-manager renew the certificate of every KamailioCluster that dispatches to the fleet now,
	// as cmctl renew does.
	RenewCertificate(ctx context.Context) error
	// PeerAvailable is the message of a Peer's Available condition on each KamailioCluster it names, by cluster ("" for
	// none yet).
	PeerAvailable(ctx context.Context, name string) (map[string]string, error)
	// DeletePeer deletes a Peer; one already gone is no error.
	DeletePeer(ctx context.Context, name string) error
	// PeersLoaded reports whether every KamailioCluster that dispatches to the fleet has written, and every ready
	// Kamailio pod loaded, permissions, peermatch, peer and dispatcher tables naming each of present and none of
	// absent (and loaded every other table it has, the number rules and credentials among them), and if not, what is still to come. Each is a tag (a Peer's name, in either table), or "<tag> <address>/<bits>": the Peer's
	// row for that source.
	PeersLoaded(ctx context.Context, present, absent []string) (bool, string, error)
	// ApplyRoute creates a SIPRoute naming every KamailioCluster that dispatches to the fleet, with these rules (as
	// the API takes them), or replaces its rules.
	ApplyRoute(ctx context.Context, name string, rules []map[string]any) error
	// DeleteRoute deletes a SIPRoute; one already gone is no error.
	DeleteRoute(ctx context.Context, name string) error
	// RoutesLoaded reports whether every KamailioCluster that dispatches to the fleet has written, and every ready
	// Kamailio pod loaded, its route and dialplan tables, and has reported on each route in present at its current
	// generation (status.parents), with each one Accepted in the written route table and none of absent left in it,
	// and if not, what is still to come.
	RoutesLoaded(ctx context.Context, present, absent []string) (bool, string, error)
	// RouteConditions are a route's conditions on each KamailioCluster that dispatches to the fleet: cluster, then
	// type, to status.
	RouteConditions(ctx context.Context, name string) (map[string]map[string]string, error)
	// SetName serves a DNS name in the fleet's namespace with these IPv4 addresses (a Service with no selector,
	// headless, and an EndpointSlice the runner writes), creating it or replacing its addresses, and returns the
	// fully qualified name.
	SetName(ctx context.Context, name string, addrs []string) (string, error)
	// DeleteName removes what SetName made; a name already gone is no error.
	DeleteName(ctx context.Context, name string) error
	// ProxyPods describes each Kamailio pod of those clusters (UID, revision, container restarts), by name: a pod
	// replaced, rolled or restarted reads differently.
	ProxyPods(ctx context.Context) (map[string]string, error)
	// RecoversCalls reports whether the fleet keeps its calls in a shared recovery table and recovers them when
	// FreeSWITCH starts: its spec.env sets TRACK_CALLS to "true" and CORE_DB_DSN (sipbench's FreeSWITCH config reads
	// both), and spec.recovery is set.
	RecoversCalls(ctx context.Context) (bool, error)
}

// KamailioClusterLabel marks a KamailioCluster's pods with the cluster's name.
const KamailioClusterLabel = "sip.instruments.com/kamailio-cluster"

// ProxyPod is a Kamailio pod as the runner sees it.
type ProxyPod struct {
	Pod, Node string
	Ready     bool
}

// ContainerState is what the runner sees of a container.
type ContainerState struct {
	Restarts int32
	Ready    bool
	// Running is false while the container is stopped: it has died and the kubelet hasn't restarted it yet.
	Running bool
}

// BlackoutDelay is how long a blackout pod waits after starting before it takes its node dark, so the kubelet
// can report it running while the node can still reach the API server.
const BlackoutDelay = 3 * time.Second

// BlackoutState is what the runner sees of a blackout pod.
type BlackoutState struct {
	// Phase is the pod's: Pending, Running, Succeeded or Failed.
	Phase string
	// StartedAt is when its container started (to the second); zero before then.
	StartedAt time.Time
	// Reason explains a pod that is pending or failed, when Kubernetes gives one.
	Reason string
}

// Finished reports whether the pod has stopped: a blackout that has ended, and been seen to end, which needs the
// node back on the network.
func (b BlackoutState) Finished() bool {
	return b.Phase == string(corev1.PodSucceeded) || b.Phase == string(corev1.PodFailed)
}

var (
	fscResource = sipGV.WithResource("freeswitchclusters")
	kcResource  = sipGV.WithResource("kamailioclusters")
)

type kube struct {
	ns, name string
	cfg      *rest.Config
	core     kubernetes.Interface
	dyn      dynamic.Interface
}

// Connect returns the fleet ref names (namespace/name). It uses the pod's service account inside a cluster, and
// the kubeconfig (KUBECONFIG, ~/.kube/config) outside one.
func Connect(ref string) (Fleet, error) {
	ns, name, ok := strings.Cut(ref, "/")
	if !ok || ns == "" || name == "" {
		return nil, fmt.Errorf("fleet %q: want namespace/name", ref)
	}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		cfg, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{}).ClientConfig()
		if err != nil {
			return nil, fmt.Errorf("fleet %s: no cluster to talk to: %w", ref, err)
		}
	}
	core, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &kube{ns: ns, name: name, cfg: cfg, core: core, dyn: dyn}, nil
}

func (k *kube) Name() string { return k.ns + "/" + k.name }

func (k *kube) Status(ctx context.Context) (Status, error) {
	u, err := k.dyn.Resource(fscResource).Namespace(k.ns).Get(ctx, k.name, metav1.GetOptions{})
	if err != nil {
		return Status{}, err
	}
	b, err := json.Marshal(u.Object)
	if err != nil {
		return Status{}, err
	}
	var obj struct {
		Metadata struct {
			Generation int64 `json:"generation"`
		} `json:"metadata"`
		Spec struct {
			Replicas *int32 `json:"replicas"`
		} `json:"spec"`
		Status struct {
			ObservedGeneration int64     `json:"observedGeneration"`
			ReadyReplicas      int32     `json:"readyReplicas"`
			UpdatedReplicas    int32     `json:"updatedReplicas"`
			CurrentRevision    string    `json:"currentRevision"`
			UpdateRevision     string    `json:"updateRevision"`
			Members            []Member  `json:"members"`
			LastFailover       *Failover `json:"lastFailover"`
		} `json:"status"`
	}
	if err := json.Unmarshal(b, &obj); err != nil {
		return Status{}, err
	}
	s := Status{
		Generation:         obj.Metadata.Generation,
		ObservedGeneration: obj.Status.ObservedGeneration,
		Want:               1,
		Ready:              obj.Status.ReadyReplicas,
		Updated:            obj.Status.UpdatedReplicas,
		CurrentRevision:    obj.Status.CurrentRevision,
		UpdateRevision:     obj.Status.UpdateRevision,
		Members:            obj.Status.Members,
		LastFailover:       obj.Status.LastFailover,
	}
	if obj.Spec.Replicas != nil {
		s.Want = *obj.Spec.Replicas
	}
	if s.Proxies, err = k.proxies(ctx); err != nil {
		return Status{}, err
	}
	return s, nil
}

// proxies returns the KamailioClusters in the fleet's namespace that dispatch to it. A cluster without the
// KamailioCluster resource has none.
func (k *kube) proxies(ctx context.Context) ([]Proxy, error) {
	l, err := k.dyn.Resource(kcResource).Namespace(k.ns).List(ctx, metav1.ListOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the KamailioClusters that dispatch to %s: %w", k.Name(), err)
	}
	var out []Proxy
	for _, u := range l.Items {
		b, err := json.Marshal(u.Object)
		if err != nil {
			return nil, err
		}
		var obj struct {
			Spec struct {
				Dispatch []struct {
					FreeswitchCluster string `json:"freeswitchCluster"`
				} `json:"dispatch"`
			} `json:"spec"`
			Status struct {
				Sets []struct {
					FreeswitchCluster string `json:"freeswitchCluster"`
					Destinations      int32  `json:"destinations"`
				} `json:"sets"`
				Tables             []table  `json:"tables"`
				SignalingAddresses []string `json:"signalingAddresses"`
				Media              []struct {
					FreeswitchCluster string   `json:"freeswitchCluster"`
					Addresses         []string `json:"addresses"`
				} `json:"media"`
			} `json:"status"`
		}
		if err := json.Unmarshal(b, &obj); err != nil {
			return nil, err
		}
		dispatches := false
		for _, d := range obj.Spec.Dispatch {
			dispatches = dispatches || d.FreeswitchCluster == k.name
		}
		if !dispatches {
			continue
		}
		p := Proxy{Name: u.GetName(), tables: obj.Status.Tables}
		for _, t := range obj.Status.Tables {
			if t.Name == "dispatcher" {
				p.Loaded = t.Hash != "" && t.ReloadedHash == t.Hash
			}
		}
		for _, set := range obj.Status.Sets {
			if set.FreeswitchCluster == k.name {
				p.Destinations = set.Destinations
			}
		}
		p.SignalingAddresses = obj.Status.SignalingAddresses
		for _, m := range obj.Status.Media {
			if m.FreeswitchCluster == k.name {
				p.MediaAddresses = m.Addresses
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// table is a KamailioCluster's status.tables entry.
type table struct {
	Name         string `json:"name"`
	Hash         string `json:"hash"`
	ReloadedHash string `json:"reloadedHash"`
}

// sipGV is the operator's API group and version.
var sipGV = schema.GroupVersion{Group: "sip.instruments.com", Version: "v1alpha1"}

var peerResource = sipGV.WithResource("peers")

// peerSpec is the part of a Peer's spec the runner writes.
type peerSpec struct {
	ParentRefs   []peerParentRef `json:"parentRefs"`
	Sources      []string        `json:"sources"`
	Match        any             `json:"match,omitempty"`
	Destinations any             `json:"destinations,omitempty"`
}

type peerParentRef struct {
	Name string `json:"name"`
}

func (k *kube) ApplyPeer(ctx context.Context, name string, sources []string, match, destinations any, behaviour map[string]any) error {
	proxies, err := k.proxies(ctx)
	if err != nil {
		return err
	}
	ps := peerSpec{Sources: sources, Match: match, Destinations: destinations}
	for _, p := range proxies {
		ps.ParentRefs = append(ps.ParentRefs, peerParentRef{Name: p.Name})
	}
	// As JSON values: an unstructured object holds nothing else.
	b, err := json.Marshal(ps)
	if err != nil {
		return err
	}
	var spec map[string]any
	if err := json.Unmarshal(b, &spec); err != nil {
		return err
	}
	maps.Copy(spec, behaviour)
	res := k.dyn.Resource(peerResource).Namespace(k.ns)
	cur, err := res.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": sipGV.String(), "kind": "Peer", "spec": spec}}
		u.SetName(name)
		u.SetNamespace(k.ns)
		_, err = res.Create(ctx, u, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	cur.Object["spec"] = spec
	_, err = res.Update(ctx, cur, metav1.UpdateOptions{})
	return err
}

func (k *kube) PeerAvailable(ctx context.Context, name string) (map[string]string, error) {
	u, err := k.dyn.Resource(peerResource).Namespace(k.ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(u.Object)
	if err != nil {
		return nil, err
	}
	var ps struct {
		Status struct {
			Parents []struct {
				ParentRef  peerParentRef `json:"parentRef"`
				Conditions []struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"conditions"`
			} `json:"parents"`
		} `json:"status"`
	}
	if err := json.Unmarshal(b, &ps); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, p := range ps.Status.Parents {
		out[p.ParentRef.Name] = ""
		for _, c := range p.Conditions {
			if c.Type == "Available" {
				out[p.ParentRef.Name] = c.Message
			}
		}
	}
	return out, nil
}

func (k *kube) ApplySecret(ctx context.Context, name string, data map[string]string) error {
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: k.ns, Labels: map[string]string{partOfLabel: sipbenchName}},
		StringData: data}
	secrets := k.core.CoreV1().Secrets(k.ns)
	if _, err := secrets.Create(ctx, s, metav1.CreateOptions{}); !apierrors.IsAlreadyExists(err) {
		return err
	}
	_, err := secrets.Update(ctx, s, metav1.UpdateOptions{})
	return err
}

func (k *kube) DeleteSecret(ctx context.Context, name string) error {
	err := k.core.CoreV1().Secrets(k.ns).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

var certificateResource = schema.GroupVersionResource{Group: "cert-manager.io", Version: "v1", Resource: "certificates"}

func (k *kube) RenewCertificate(ctx context.Context) error {
	proxies, err := k.proxies(ctx)
	if err != nil {
		return err
	}
	res := k.dyn.Resource(certificateResource).Namespace(k.ns)
	for _, p := range proxies {
		name := p.Name + "-kamailio-tls" // as the operator names it (kamailioCertificateName)
		u, err := res.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("the certificate of KamailioCluster %s: %w", p.Name, err)
		}
		conds, _, err := unstructured.NestedSlice(u.Object, "status", "conditions")
		if err != nil {
			return err
		}
		conds = slices.DeleteFunc(conds, func(c any) bool { m, _ := c.(map[string]any); return m["type"] == "Issuing" })
		conds = append(conds, map[string]any{
			"type": "Issuing", "status": "True", "reason": "ManuallyTriggered", "message": "Renewed by sipbench",
			"lastTransitionTime": time.Now().UTC().Format(time.RFC3339), "observedGeneration": u.GetGeneration(),
		})
		if err := unstructured.SetNestedSlice(u.Object, conds, "status", "conditions"); err != nil {
			return err
		}
		if _, err := res.UpdateStatus(ctx, u, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("renewing certificate %s: %w", name, err)
		}
	}
	return nil
}

func (k *kube) DeletePeer(ctx context.Context, name string) error {
	err := k.dyn.Resource(peerResource).Namespace(k.ns).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

var routeResource = sipGV.WithResource("siproutes")

// routeSpec is a SIPRoute's spec as the runner writes it: the rules as the scenario gives them.
type routeSpec struct {
	ParentRefs []peerParentRef  `json:"parentRefs"`
	Rules      []map[string]any `json:"rules"`
}

func (k *kube) ApplyRoute(ctx context.Context, name string, rules []map[string]any) error {
	proxies, err := k.proxies(ctx)
	if err != nil {
		return err
	}
	rs := routeSpec{Rules: rules}
	for _, p := range proxies {
		rs.ParentRefs = append(rs.ParentRefs, peerParentRef{Name: p.Name})
	}
	// As JSON values: an unstructured object holds nothing else.
	b, err := json.Marshal(rs)
	if err != nil {
		return err
	}
	var spec map[string]any
	if err := json.Unmarshal(b, &spec); err != nil {
		return err
	}
	res := k.dyn.Resource(routeResource).Namespace(k.ns)
	cur, err := res.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": sipGV.String(), "kind": "SIPRoute", "spec": spec}}
		u.SetName(name)
		u.SetNamespace(k.ns)
		_, err = res.Create(ctx, u, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	cur.Object["spec"] = spec
	_, err = res.Update(ctx, cur, metav1.UpdateOptions{})
	return err
}

func (k *kube) DeleteRoute(ctx context.Context, name string) error {
	err := k.dyn.Resource(routeResource).Namespace(k.ns).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// routeStatus is a SIPRoute's generation and its conditions on each parent.
type routeCondition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	ObservedGeneration int64  `json:"observedGeneration"`
}

// routeRows is whether the route htable's db_text has a row for one of the route's rules: each rule ID,
// "<route>/<rule>", follows a ':' (a key's escaped "\:" or a value's field separator).
func routeRows(table, route string) bool { return strings.Contains(table, ":"+route+"/") }

type routeStatus struct {
	Metadata struct {
		Generation int64 `json:"generation"`
	} `json:"metadata"`
	Status struct {
		Parents []struct {
			ParentRef struct {
				Name string `json:"name"`
			} `json:"parentRef"`
			Conditions []routeCondition `json:"conditions"`
		} `json:"parents"`
	} `json:"status"`
}

func (k *kube) routeStatus(ctx context.Context, name string) (*routeStatus, error) {
	u, err := k.dyn.Resource(routeResource).Namespace(k.ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(u.Object)
	if err != nil {
		return nil, err
	}
	var rs routeStatus
	return &rs, json.Unmarshal(b, &rs)
}

func (k *kube) RouteConditions(ctx context.Context, name string) (map[string]map[string]string, error) {
	rs, err := k.routeStatus(ctx, name)
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]string{}
	for _, p := range rs.Status.Parents {
		out[p.ParentRef.Name] = map[string]string{}
		for _, c := range p.Conditions {
			out[p.ParentRef.Name][c.Type] = c.Status
		}
	}
	return out, nil
}

// RoutesLoaded reports, for each KamailioCluster that dispatches to the fleet, whether its status shows the route
// and dialplan tables its ConfigMap holds, every ready pod has loaded them, and each route in present has its
// conditions for the cluster at its current generation.
func (k *kube) RoutesLoaded(ctx context.Context, present, absent []string) (bool, string, error) {
	proxies, err := k.proxies(ctx)
	if err != nil {
		return false, "", err
	}
	var waiting []string
	for _, p := range proxies {
		var routeTable string
		for _, name := range []string{"route", "dialplan"} {
			content, err := k.ConfigMapKey(ctx, p.Name+"-kamailio-dispatcher", name)
			if err != nil {
				return false, "", err
			}
			if name == "route" {
				routeTable = content
			}
			t := table{}
			for _, st := range p.tables {
				if st.Name == name {
					t = st
				}
			}
			switch {
			case t.Hash != contentHash(content):
				waiting = append(waiting, fmt.Sprintf("%s: status doesn't show the written %s table yet", p.Name, name))
			case t.ReloadedHash != t.Hash:
				waiting = append(waiting, fmt.Sprintf("%s: not every pod has loaded its %s table", p.Name, name))
			}
		}
		for _, r := range present {
			rs, err := k.routeStatus(ctx, r)
			if err != nil {
				return false, "", err
			}
			reported, accepted := false, false
			for _, ps := range rs.Status.Parents {
				if ps.ParentRef.Name == p.Name && len(ps.Conditions) > 0 && ps.Conditions[0].ObservedGeneration == rs.Metadata.Generation {
					reported = true
					accepted = slices.ContainsFunc(ps.Conditions, func(c routeCondition) bool { return c.Type == "Accepted" && c.Status == "True" })
				}
			}
			// The operator reports on a route before it writes the tables: an Accepted route not yet in them means the
			// hashes compared above are still the old tables'.
			switch {
			case !reported:
				waiting = append(waiting, fmt.Sprintf("%s: no status for route %s yet", p.Name, r))
			case accepted && !routeRows(routeTable, r):
				waiting = append(waiting, fmt.Sprintf("%s: route %s not in the written route table yet", p.Name, r))
			}
		}
		for _, r := range absent {
			if routeRows(routeTable, r) {
				waiting = append(waiting, fmt.Sprintf("%s: route %s still in the written route table", p.Name, r))
			}
		}
	}
	if len(proxies) == 0 {
		return false, "no KamailioCluster dispatches to the fleet", nil
	}
	return len(waiting) == 0, strings.Join(waiting, "; "), nil
}

// PeersLoaded reports, for each KamailioCluster that dispatches to the fleet, whether the permissions, peermatch, peer
// and dispatcher tables in its ConfigMap name every entry in present and none in absent, its status shows those
// tables (by hash), and every ready pod has loaded them.
func (k *kube) PeersLoaded(ctx context.Context, present, absent []string) (bool, string, error) {
	l, err := k.dyn.Resource(kcResource).Namespace(k.ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, "", err
	}
	proxies, err := k.proxies(ctx)
	if err != nil {
		return false, "", err
	}
	var waiting []string
	for _, p := range proxies {
		var tables []table
		for _, u := range l.Items {
			if u.GetName() == p.Name {
				b, _ := json.Marshal(u.Object["status"])
				var st struct {
					Tables []table `json:"tables"`
				}
				_ = json.Unmarshal(b, &st)
				tables = st.Tables
			}
		}
		var written strings.Builder
		for key, name := range map[string]string{"address": "permissions", "peermatch": "peermatch", "peer": "peer", "dispatcher.list": "dispatcher"} {
			content, err := k.ConfigMapKey(ctx, p.Name+"-kamailio-dispatcher", key)
			if err != nil {
				return false, "", err
			}
			written.WriteString(content)
			t := table{}
			for _, st := range tables {
				if st.Name == name {
					t = st
				}
			}
			switch {
			case t.Hash != contentHash(content):
				waiting = append(waiting, fmt.Sprintf("%s: status doesn't show the written %s table yet", p.Name, name))
			case t.ReloadedHash != t.Hash:
				waiting = append(waiting, fmt.Sprintf("%s: not every pod has loaded its %s table", p.Name, name))
			}
		}
		// The tables the Peers' behaviour lives in (dialplan, cred) aren't compared by content (cred can't be: its hash
		// is keyed), but written with the ones above: once those are current, so is every table's status.
		for _, st := range tables {
			if st.ReloadedHash != st.Hash {
				waiting = append(waiting, fmt.Sprintf("%s: not every pod has loaded its %s table", p.Name, st.Name))
			}
		}
		for _, e := range present {
			if !names(written.String(), e) {
				waiting = append(waiting, fmt.Sprintf("%s: no rows for %s", p.Name, e))
			}
		}
		for _, e := range absent {
			if names(written.String(), e) {
				waiting = append(waiting, fmt.Sprintf("%s: still has rows for %s", p.Name, e))
			}
		}
	}
	if len(proxies) == 0 {
		return false, "no KamailioCluster dispatches to the fleet", nil
	}
	return len(waiting) == 0, strings.Join(waiting, "; "), nil
}

// names is whether the operator's db_text tables name e: a tag ends a permissions row (":<tag>" before the
// newline) or is a peermatch value (":<tag>:0"); "<tag> <address>/<bits>" is that permissions row. (IPv4 only:
// an IPv6 address is escaped in the table.)
func names(tables, e string) bool {
	if tag, src, ok := strings.Cut(e, " "); ok {
		addr, bits, _ := strings.Cut(src, "/")
		return strings.Contains(tables, ":"+addr+":"+bits+":0:"+tag+"\n")
	}
	return strings.Contains(tables, ":"+e+"\n") || strings.Contains(tables, ":"+e+":0\n")
}

// contentHash is the operator's hash of a table (its contentHash): the first 8 bytes of its SHA-256, in hex.
func contentHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

// partOfLabel marks what sipbench creates in the fleet's namespace.
const (
	partOfLabel  = "app.kubernetes.io/part-of"
	sipbenchName = "sipbench"
)

func (k *kube) SetName(ctx context.Context, name string, addrs []string) (string, error) {
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: k.ns, Labels: map[string]string{partOfLabel: sipbenchName}},
		Spec:       corev1.ServiceSpec{ClusterIP: corev1.ClusterIPNone},
	}
	if _, err := k.core.CoreV1().Services(k.ns).Create(ctx, svc, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return "", err
	}
	eps := make([]discoveryv1.Endpoint, 0, len(addrs))
	for _, a := range addrs {
		eps = append(eps, discoveryv1.Endpoint{Addresses: []string{a}})
	}
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: k.ns, Labels: map[string]string{
			discoveryv1.LabelServiceName: name, discoveryv1.LabelManagedBy: sipbenchName, partOfLabel: sipbenchName,
		}},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints:   eps,
	}
	sliceClient := k.core.DiscoveryV1().EndpointSlices(k.ns)
	cur, err := sliceClient.Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		_, err = sliceClient.Create(ctx, slice, metav1.CreateOptions{})
	case err == nil:
		cur.Endpoints = eps
		_, err = sliceClient.Update(ctx, cur, metav1.UpdateOptions{})
	}
	if err != nil {
		return "", err
	}
	// shortcut: assumes the cluster domain is cluster.local, as kind's is.
	return fmt.Sprintf("%s.%s.svc.cluster.local", name, k.ns), nil
}

func (k *kube) DeleteName(ctx context.Context, name string) error {
	err := k.core.DiscoveryV1().EndpointSlices(k.ns).Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	err = k.core.CoreV1().Services(k.ns).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func (k *kube) ProxyPods(ctx context.Context) (map[string]string, error) {
	proxies, err := k.proxies(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, p := range proxies {
		pods, err := k.core.CoreV1().Pods(k.ns).List(ctx, metav1.ListOptions{LabelSelector: KamailioClusterLabel + "=" + p.Name})
		if err != nil {
			return nil, err
		}
		for _, pod := range pods.Items {
			var restarts int32
			for _, c := range pod.Status.ContainerStatuses {
				restarts += c.RestartCount
			}
			rev := pod.Labels["controller-revision-hash"]
			out[pod.Name] = fmt.Sprintf("uid %s, revision %s, %d restarts", pod.UID, rev, restarts)
		}
	}
	return out, nil
}

func (k *kube) Cordon(ctx context.Context, node string, unschedulable bool) error {
	patch := fmt.Sprintf(`{"spec":{"unschedulable":%t}}`, unschedulable)
	_, err := k.core.CoreV1().Nodes().Patch(ctx, node, types.MergePatchType, []byte(patch), metav1.PatchOptions{})
	return err
}

// FencedTaint and FencedLabel are what the operator puts on a node when it fails over a member there;
// FencedByAnnotation is its record of why.
const (
	FencedTaint        = "sip.instruments.com/fenced"
	FencedLabel        = "sip.instruments.com/fenced"
	FencedByAnnotation = "sip.instruments.com/fenced-by"
	// FailOverAnnotation, set to "true" on a FreeSWITCH pod, has the operator fail the member over now.
	FailOverAnnotation = "sip.instruments.com/fail-over"
)

func (k *kube) Unfence(ctx context.Context, node string) (bool, error) {
	n, err := k.core.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	keep := slices.DeleteFunc(slices.Clone(n.Spec.Taints), func(t corev1.Taint) bool { return t.Key == FencedTaint })
	_, labeled := n.Labels[FencedLabel]
	if len(keep) == len(n.Spec.Taints) && !labeled {
		return false, nil
	}
	n.Spec.Taints = keep
	delete(n.Labels, FencedLabel)
	delete(n.Annotations, FencedByAnnotation)
	// An update, not a patch: the resourceVersion makes it fail rather than drop a taint the node lifecycle
	// controller changed meanwhile.
	if _, err := k.core.CoreV1().Nodes().Update(ctx, n, metav1.UpdateOptions{}); err != nil {
		return false, err
	}
	return true, nil
}

func (k *kube) Evict(ctx context.Context, pod string) error {
	ev := &policyv1.Eviction{ObjectMeta: metav1.ObjectMeta{Name: pod, Namespace: k.ns}}
	for {
		err := k.core.CoreV1().Pods(k.ns).EvictV1(ctx, ev)
		if err == nil || apierrors.IsNotFound(err) {
			return nil
		}
		if !apierrors.IsTooManyRequests(err) {
			return err
		}
		// The disruption budget refuses for now; kubectl drain retries the same way.
		select {
		case <-ctx.Done():
			return fmt.Errorf("evicting %s: %w (last: %v)", pod, ctx.Err(), err)
		case <-time.After(2 * time.Second):
		}
	}
}

func (k *kube) Roll(ctx context.Context, value string) error {
	res := k.dyn.Resource(fscResource).Namespace(k.ns)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		u, err := res.Get(ctx, k.name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		spec, _ := u.Object["spec"].(map[string]any)
		if spec == nil {
			return fmt.Errorf("%s has no spec", k.Name())
		}
		env, _ := spec["env"].([]any)
		set := false
		for _, e := range env {
			if m, ok := e.(map[string]any); ok && m["name"] == RollEnv {
				m["value"] = value
				delete(m, "valueFrom")
				set = true
			}
		}
		if !set {
			env = append(env, map[string]any{"name": RollEnv, "value": value})
		}
		spec["env"] = env
		_, err = res.Update(ctx, u, metav1.UpdateOptions{FieldManager: fieldManager})
		return err
	})
}

func (k *kube) ConfigMapKey(ctx context.Context, name, key string) (string, error) {
	cm, err := k.core.CoreV1().ConfigMaps(k.ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	v, ok := cm.Data[key]
	if !ok {
		return "", fmt.Errorf("ConfigMap %s has no key %q", name, key)
	}
	return v, nil
}

func (k *kube) ExternalAddresses(ctx context.Context) (map[string]string, error) {
	st, err := k.Status(ctx)
	if err != nil {
		return nil, err
	}
	pods, err := k.core.CoreV1().Pods(k.ns).List(ctx, metav1.ListOptions{LabelSelector: ClusterLabel + "=" + k.name})
	if err != nil {
		return nil, err
	}
	byName := map[string]string{}
	for _, p := range pods.Items {
		byName[p.Name] = p.Annotations[ExternalAddressAnnotation]
	}
	out := map[string]string{}
	for _, m := range st.Members {
		if addr, ok := byName[m.Pod]; ok { // a member missing has been replaced since the status was written
			out[m.Pod] = addr
		}
	}
	return out, nil
}

func (k *kube) ProxyHolding(ctx context.Context, addr string) (ProxyPod, bool, error) {
	pods, err := k.core.CoreV1().Pods(k.ns).List(ctx, metav1.ListOptions{LabelSelector: KamailioClusterLabel})
	if err != nil {
		return ProxyPod{}, false, err
	}
	var out ProxyPod
	found := false
	for _, p := range pods.Items {
		if p.Annotations[ExternalAddressAnnotation] != addr || p.DeletionTimestamp != nil {
			continue
		}
		ready := podReady(&p)
		if !found || ready && !out.Ready {
			out, found = ProxyPod{Pod: p.Name, Node: p.Spec.NodeName, Ready: ready}, true
		}
	}
	return out, found, nil
}

func (k *kube) SetConfigMapKey(ctx context.Context, name, key, value string) error {
	cms := k.core.CoreV1().ConfigMaps(k.ns)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cm, err := cms.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if cm.Data == nil {
			cm.Data = map[string]string{}
		}
		cm.Data[key] = value
		_, err = cms.Update(ctx, cm, metav1.UpdateOptions{FieldManager: fieldManager})
		return err
	})
}

func (k *kube) NodeReady(ctx context.Context, node string) (bool, error) {
	n, err := k.core.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue, nil
		}
	}
	return false, nil
}

// StartBlackout runs sipbench blackout on node: on the host network, as root with NET_ADMIN (tc on the node's
// own interface), placed by nodeName and tolerating every taint, so neither the scheduler nor a NotReady or
// unreachable taint keeps it off the node or evicts it while the node is dark.
func (k *kube) StartBlackout(ctx context.Context, node string, d time.Duration, image string) (string, error) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "sipbench-blackout-",
			Namespace:    k.ns,
			Labels: map[string]string{
				"app.kubernetes.io/name": "sipbench-blackout",
				partOfLabel:              sipbenchName,
			},
		},
		Spec: corev1.PodSpec{
			NodeName:                      node,
			HostNetwork:                   true,
			RestartPolicy:                 corev1.RestartPolicyNever,
			Tolerations:                   []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			TerminationGracePeriodSeconds: ptr.To[int64](30),
			AutomountServiceAccountToken:  ptr.To(false),
			Containers: []corev1.Container{{
				Name:            "blackout",
				Image:           image,
				ImagePullPolicy: corev1.PullIfNotPresent,
				Args:            []string{"blackout", "-for", d.String(), "-delay", BlackoutDelay.String()},
				Env: []corev1.EnvVar{{
					Name:      "SIPBENCH_BLACKOUT_ADDRESS",
					ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "status.hostIP"}},
				}},
				SecurityContext: &corev1.SecurityContext{
					RunAsUser:    ptr.To[int64](0),
					RunAsNonRoot: ptr.To(false),
					Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"NET_ADMIN"}},
				},
			}},
		},
	}
	created, err := k.core.CoreV1().Pods(k.ns).Create(ctx, pod, metav1.CreateOptions{FieldManager: fieldManager})
	if err != nil {
		return "", err
	}
	return created.Name, nil
}

func (k *kube) StartSender(ctx context.Context, node, image, to, message, bench string) (string, error) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "sipbench-send-",
			Namespace:    k.ns,
			Labels:       map[string]string{"app.kubernetes.io/name": "sipbench-send", partOfLabel: sipbenchName},
		},
		Spec: corev1.PodSpec{
			NodeName:                     node,
			RestartPolicy:                corev1.RestartPolicyNever,
			Tolerations:                  []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			AutomountServiceAccountToken: ptr.To(false),
			Containers: []corev1.Container{{
				Name:            "send",
				Image:           image,
				ImagePullPolicy: corev1.PullIfNotPresent,
				Args:            []string{"send", "-to", to, "-bench", bench},
				Env:             []corev1.EnvVar{{Name: "SIPBENCH_SEND_MESSAGE", Value: message}},
			}},
		},
	}
	created, err := k.core.CoreV1().Pods(k.ns).Create(ctx, pod, metav1.CreateOptions{FieldManager: fieldManager})
	if err != nil {
		return "", err
	}
	return created.Name, nil
}

func (k *kube) Blackout(ctx context.Context, pod string) (BlackoutState, error) {
	p, err := k.core.CoreV1().Pods(k.ns).Get(ctx, pod, metav1.GetOptions{})
	if err != nil {
		return BlackoutState{}, err
	}
	st := BlackoutState{Phase: string(p.Status.Phase), Reason: p.Status.Reason}
	for _, cs := range p.Status.ContainerStatuses {
		switch {
		case cs.State.Running != nil:
			st.StartedAt = cs.State.Running.StartedAt.Time
		case cs.State.Terminated != nil:
			st.StartedAt = cs.State.Terminated.StartedAt.Time
			if st.Reason == "" && cs.State.Terminated.ExitCode != 0 {
				st.Reason = fmt.Sprintf("%s (exit %d): %s", cs.State.Terminated.Reason, cs.State.Terminated.ExitCode,
					strings.TrimSpace(cs.State.Terminated.Message))
			}
		case cs.State.Waiting != nil && st.Reason == "":
			st.Reason = cs.State.Waiting.Reason
		}
	}
	return st, nil
}

// podReady reports whether a pod's Ready condition is True.
func podReady(p *corev1.Pod) bool {
	return slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}

func (k *kube) ReadyPods(ctx context.Context, selector string) ([]string, error) {
	pods, err := k.core.CoreV1().Pods(k.ns).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, p := range pods.Items {
		if p.DeletionTimestamp == nil && podReady(&p) {
			out = append(out, p.Name)
		}
	}
	return out, nil
}

func (k *kube) PodLog(ctx context.Context, pod string) (string, error) {
	b, err := k.core.CoreV1().Pods(k.ns).GetLogs(pod, &corev1.PodLogOptions{}).DoRaw(ctx)
	return string(b), err
}

func (k *kube) DeletePod(ctx context.Context, pod string) error {
	err := k.core.CoreV1().Pods(k.ns).Delete(ctx, pod, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func (k *kube) RequestFailover(ctx context.Context, pod string) error {
	patch := fmt.Sprintf(`{"metadata":{"annotations":{%q:"true"}}}`, FailOverAnnotation)
	_, err := k.core.CoreV1().Pods(k.ns).Patch(ctx, pod, types.MergePatchType, []byte(patch), metav1.PatchOptions{})
	return err
}

func (k *kube) DeletePodNow(ctx context.Context, pod string) error {
	now := int64(0)
	err := k.core.CoreV1().Pods(k.ns).Delete(ctx, pod, metav1.DeleteOptions{GracePeriodSeconds: &now})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func (k *kube) Exec(ctx context.Context, pod, container string, cmd ...string) (string, error) {
	req := k.core.CoreV1().RESTClient().Post().Resource("pods").Namespace(k.ns).Name(pod).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{Container: container, Command: cmd, Stdout: true, Stderr: true},
			scheme.ParameterCodec)
	// WebSockets first, as kubectl does, and SPDY from API servers that don't take them.
	ws, err := remotecommand.NewWebSocketExecutor(k.cfg, "GET", req.URL().String())
	if err != nil {
		return "", err
	}
	spdy, err := remotecommand.NewSPDYExecutor(k.cfg, "POST", req.URL())
	if err != nil {
		return "", err
	}
	ex, err := remotecommand.NewFallbackExecutor(ws, spdy, httpstream.IsUpgradeFailure)
	if err != nil {
		return "", err
	}
	var out, stderr syncBuffer
	err = ex.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: &out, Stderr: &stderr})
	got := out.String() + stderr.String()
	if err != nil {
		return got, fmt.Errorf("%s in %s/%s: %w", strings.Join(cmd, " "), pod, container, err)
	}
	return got, nil
}

// syncBuffer is a buffer safe to read while something still writes to it: once ctx is done, StreamWithContext
// returns without waiting for the goroutines copying the command's output.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (k *kube) RecoversCalls(ctx context.Context) (bool, error) {
	u, err := k.dyn.Resource(fscResource).Namespace(k.ns).Get(ctx, k.name, metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	if _, on, err := unstructured.NestedMap(u.Object, "spec", "recovery"); err != nil || !on {
		return false, err
	}
	env, _, err := unstructured.NestedSlice(u.Object, "spec", "env")
	if err != nil {
		return false, err
	}
	track, dsn := false, false
	for _, e := range env {
		m, _ := e.(map[string]any)
		switch m["name"] {
		case "TRACK_CALLS":
			track = m["value"] == "true"
		case "CORE_DB_DSN":
			dsn = m["value"] != nil && m["value"] != "" || m["valueFrom"] != nil
		}
	}
	return track && dsn, nil
}

func (k *kube) PodTimes(ctx context.Context, pod string) (PodTimes, error) {
	p, err := k.core.CoreV1().Pods(k.ns).Get(ctx, pod, metav1.GetOptions{})
	if err != nil {
		return PodTimes{}, err
	}
	pt := PodTimes{UID: string(p.UID), Created: p.CreationTimestamp.Time}
	for _, c := range p.Status.Conditions {
		switch {
		case c.Status != corev1.ConditionTrue:
		case c.Type == corev1.PodScheduled:
			pt.Scheduled = c.LastTransitionTime.Time
		case c.Type == corev1.PodReady:
			pt.Ready = c.LastTransitionTime.Time
		}
	}
	for _, c := range p.Status.InitContainerStatuses {
		if c.Name == waitForAddressContainer && c.State.Terminated != nil {
			pt.AddressReady = c.State.Terminated.FinishedAt.Time
		}
	}
	for _, c := range p.Status.ContainerStatuses {
		if c.Name == FreeswitchContainer && c.State.Running != nil {
			pt.Started = c.State.Running.StartedAt.Time
		}
	}
	return pt, nil
}

func (k *kube) Container(ctx context.Context, pod, container string) (ContainerState, error) {
	p, err := k.core.CoreV1().Pods(k.ns).Get(ctx, pod, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return ContainerState{}, nil
	}
	if err != nil {
		return ContainerState{}, err
	}
	for _, c := range p.Status.ContainerStatuses {
		if c.Name == container {
			return ContainerState{Restarts: c.RestartCount, Ready: c.Ready, Running: c.State.Running != nil}, nil
		}
	}
	return ContainerState{}, fmt.Errorf("pod %s has no container %s yet", pod, container)
}
