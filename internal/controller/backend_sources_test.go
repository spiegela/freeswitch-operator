package controller

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
)

// A fleet's backends: a Service's ready endpoints with their nodes' addresses (an unready one left out), a CIDR
// masked, and a name's addresses; the list sorted and without repeats. A name that stops resolving keeps the last
// list, with the error; on the pods, the list and the Kamailio address that dispatches to the fleet.
func TestBackendSources(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = sipv1alpha1.AddToScheme(scheme)
	fsc := &sipv1alpha1.FreeswitchCluster{ObjectMeta: metav1.ObjectMeta{Name: "edge", Namespace: "telephony"},
		Spec: sipv1alpha1.FreeswitchClusterSpec{Backends: &sipv1alpha1.FleetBackends{
			ServiceRefs: []sipv1alpha1.FleetServiceRef{{Name: "agents"}},
			Sources:     []string{"10.9.8.7/16", "backend.example.com"},
		}}}
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Name: "agents-x", Namespace: "telephony", Labels: map[string]string{discoveryv1.LabelServiceName: "agents"}},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints: []discoveryv1.Endpoint{
			{Addresses: []string{"10.244.1.5"}, NodeName: ptr.To("w1"), Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)}},
			{Addresses: []string{"10.244.1.6"}, NodeName: ptr.To("w1")},
			{Addresses: []string{"10.244.2.9"}, NodeName: ptr.To("w2"), Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(false)}},
		},
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "w1"}, Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
		{Type: corev1.NodeInternalIP, Address: "172.18.0.4"}, {Type: corev1.NodeHostName, Address: "w1"}}}}
	kc := &sipv1alpha1.KamailioCluster{ObjectMeta: metav1.ObjectMeta{Name: "proxy", Namespace: "telephony"},
		Spec:   sipv1alpha1.KamailioClusterSpec{Dispatch: []sipv1alpha1.DispatchTarget{{FreeswitchCluster: "edge"}}},
		Status: sipv1alpha1.KamailioClusterStatus{SignalingAddresses: []string{"172.18.0.200"}}}
	pod := hpod("edge-0", "w3")
	pod.Namespace = "telephony"
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(fsc, slice, node, kc, &pod).Build()
	res := &stubResolver{addrs: map[string][]netip.Addr{"backend.example.com": {netip.MustParseAddr("192.0.2.7")}}}
	r := &FreeswitchClusterReconciler{Client: c, Resolver: res}

	got, next, err := r.backendSources(ctx, fsc)
	want := []string{"10.244.1.5", "10.244.1.6", "10.9.0.0/16", "172.18.0.4", "192.0.2.7"}
	if err != nil || !slices.Equal(got, want) || next != backendSourcesEvery {
		t.Fatalf("got %v %s %v, want %v", got, next, err, want)
	}

	var st sipv1alpha1.FreeswitchClusterStatus
	if _, err := r.syncOutboundAnnotations(ctx, fsc, []corev1.Pod{pod}, &st); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(st.BackendSources, want) {
		t.Errorf("status %v", st.BackendSources)
	}
	var p corev1.Pod
	if err := c.Get(ctx, client.ObjectKeyFromObject(&pod), &p); err != nil {
		t.Fatal(err)
	}
	if a := p.Annotations[sipv1alpha1.BackendSourcesAnnotation]; a != "10.244.1.5\n10.244.1.6\n10.9.0.0/16\n172.18.0.4\n192.0.2.7" {
		t.Errorf("backend sources annotation %q", a)
	}
	if a := p.Annotations[sipv1alpha1.KamailioAddressAnnotation]; a != "172.18.0.200" {
		t.Errorf("kamailio address annotation %q", a)
	}

	// The name stops resolving: the last list stands, and the error says so.
	res.err = errors.New("SERVFAIL")
	fsc.Status.BackendSources = want
	if got, _, err := r.backendSources(ctx, fsc); err == nil || !slices.Equal(got, want) {
		t.Errorf("unresolved: got %v %v", got, err)
	}

	// No spec.backends and no Kamailio dispatching to the fleet: none.
	fsc.Spec.Backends = nil
	if got, _, err := r.backendSources(ctx, fsc); got != nil || err != nil {
		t.Errorf("no backends: %v %v", got, err)
	}
	if a, _, err := kamailioAddress(ctx, c, "telephony", "other"); a != none || err != nil {
		t.Errorf("no Kamailio: %q %v", a, err)
	}
}

// Where a fleet's calls out go: the signaling address, when the node has it (MetalLB) or it is translated to the
// node's own address; the address of the pod holding it, when it is translated to a bind address of its own, following
// that address to another pod. The signaling address stays among the edge's own Refer-To hosts.
func TestKamailioAddressBehindNAT(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = sipv1alpha1.AddToScheme(scheme)
	const public, bind = "198.51.100.5", "10.0.0.77"
	kc := &sipv1alpha1.KamailioCluster{ObjectMeta: metav1.ObjectMeta{Name: "proxy", Namespace: "telephony"},
		Spec: sipv1alpha1.KamailioClusterSpec{
			Dispatch: []sipv1alpha1.DispatchTarget{{FreeswitchCluster: "edge"}},
			ExternalAddress: sipv1alpha1.ExternalAddressSpec{Source: sipv1alpha1.ExternalAddressAddressPool,
				AddressPoolRef: &sipv1alpha1.AddressPoolReference{Name: "edge-ips"}}},
		Status: sipv1alpha1.KamailioClusterStatus{SignalingAddresses: []string{public}}}
	holder := func(name, ip string) []corev1.Pod {
		return []corev1.Pod{{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{sipv1alpha1.BindAddressAnnotation: bind}},
			Status: corev1.PodStatus{PodIP: ip}}}
	}
	first := buildKamailioRouteSlice(kc, holder("proxy-kamailio-0", "10.0.0.5"), nil)
	for _, tc := range []struct {
		name, bind string
		slice      *discoveryv1.EndpointSlice
		want       string
	}{
		{"on the node", public, first, public},
		{"translated to the node's own", "", first, public},
		{"translated to its own", bind, first, "10.0.0.5"},
		{"moved to another pod", bind, buildKamailioRouteSlice(kc, holder("proxy-kamailio-1", "10.0.0.6"), first), "10.0.0.6"},
		{"no pod for now", bind, buildKamailioRouteSlice(kc, nil, first), "10.0.0.5"},
		{"no pod yet", bind, buildKamailioRouteSlice(kc, nil, nil), public},
	} {
		pool := &sipv1alpha1.SIPAddressPool{ObjectMeta: metav1.ObjectMeta{Name: "edge-ips"}, Status: sipv1alpha1.SIPAddressPoolStatus{
			Addresses: []sipv1alpha1.PoolAddress{{ID: "eipalloc-1", Address: public, BindAddress: tc.bind}}}}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(kc, pool, tc.slice).Build()
		got, signaling, err := kamailioAddress(ctx, c, "telephony", "edge")
		if got != tc.want || !slices.Equal(signaling, []string{public}) || err != nil {
			t.Errorf("%s: %q %v %v, want %q", tc.name, got, signaling, err, tc.want)
		}
	}
}

func TestTransfersInfo(t *testing.T) {
	pods := []corev1.Pod{
		{Status: corev1.PodStatus{HostIP: "10.0.0.5", PodIPs: []corev1.PodIP{{IP: "10.1.0.8"}}}},
		{Status: corev1.PodStatus{HostIP: "10.0.0.5", PodIPs: []corev1.PodIP{{IP: "10.1.0.7"}}}},
		{}, // not scheduled yet
	}
	for _, tc := range []struct {
		t    *sipv1alpha1.FleetTransfers
		want string
	}{
		{nil, "ring=30\nnotify=10\nhosts=198.51.100.5\nnodes=10.0.0.5 10.1.0.7 10.1.0.8"},
		{&sipv1alpha1.FleetTransfers{Headers: []string{"X-A"}}, "ring=30\nnotify=10\nhosts=198.51.100.5\nnodes=10.0.0.5 10.1.0.7 10.1.0.8"},
		{&sipv1alpha1.FleetTransfers{RingSeconds: 45, NotifySeconds: 5, Hosts: []string{"sip.edge.example", "10.0.0.9"}},
			"ring=45\nnotify=5\nhosts=sip.edge.example 10.0.0.9 198.51.100.5\nnodes=10.0.0.5 10.1.0.7 10.1.0.8"},
	} {
		if got := transfersInfo(tc.t, []string{"198.51.100.5"}, pods); got != tc.want {
			t.Errorf("transfersInfo(%+v) = %q, want %q", tc.t, got, tc.want)
		}
	}
}
