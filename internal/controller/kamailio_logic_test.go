package controller

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
)

func testKamailioCluster() *sipv1alpha1.KamailioCluster {
	return &sipv1alpha1.KamailioCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "proxy", Namespace: "telephony"},
		Spec: sipv1alpha1.KamailioClusterSpec{
			Image:    "kamailio:test",
			Dispatch: []sipv1alpha1.DispatchTarget{{FreeswitchCluster: "edge"}},
		},
	}
}

func TestResolveKamailioDefaults(t *testing.T) {
	cfg := resolveKamailio(testKamailioCluster())
	if cfg.replicas != 2 || cfg.sipPort != 5060 || cfg.rpcPort != 5070 || cfg.metricsPort != 5071 || cfg.maxDrainSeconds != 40 || cfg.reloadDelaySecs != 75 || !cfg.requireAddress {
		t.Fatalf("defaults %+v", cfg)
	}
	kc := testKamailioCluster()
	kc.Spec.ExternalAddress.Source = sipv1alpha1.ExternalAddressNone
	if resolveKamailio(kc).requireAddress {
		t.Fatal("source None never waits for an address")
	}
}

func TestBuildKamailioStatefulSet(t *testing.T) {
	kc := testKamailioCluster()
	sts := buildKamailioStatefulSet(kc, "proxy-kamailio-cfg-abc", "abc")
	if sts.Name != "proxy-kamailio" || sts.Spec.UpdateStrategy.Type != "OnDelete" {
		t.Fatalf("name %s, strategy %s", sts.Name, sts.Spec.UpdateStrategy.Type)
	}
	if sts.Spec.Selector.MatchLabels[sipv1alpha1.KamailioClusterLabel] != "proxy" || sts.Spec.Selector.MatchLabels[sipv1alpha1.ClusterLabel] != "" {
		t.Fatalf("selector %v: Kamailio pods carry their own label, never the FreeSWITCH one", sts.Spec.Selector.MatchLabels)
	}
	spec := sts.Spec.Template.Spec
	if !spec.HostNetwork || spec.ShareProcessNamespace == nil || !*spec.ShareProcessNamespace {
		t.Fatal("host network and a shared process namespace")
	}
	if *spec.TerminationGracePeriodSeconds != 50 {
		t.Fatalf("grace %d", *spec.TerminationGracePeriodSeconds)
	}
	c := spec.Containers[0]
	if !strings.HasSuffix(c.Command[1], kamailioStartScriptName) || !strings.HasSuffix(c.ReadinessProbe.Exec.Command[1], kamailioReadyScriptName) || !strings.HasSuffix(c.Lifecycle.PreStop.Exec.Command[1], kamailioDrainScriptName) {
		t.Fatal("start, ready and drain scripts")
	}
	if c.LivenessProbe != nil {
		t.Fatal("no liveness probe")
	}
	var token *corev1.SecretKeySelector
	for _, e := range c.Env {
		if e.Name == "KAMAILIO_RPC_TOKEN" && e.ValueFrom != nil {
			token = e.ValueFrom.SecretKeyRef
		}
	}
	if token == nil || token.Name != "proxy-jsonrpc" || token.Key != kamailioTokenKey {
		t.Fatalf("token from the Secret, got %+v", token)
	}
	env := map[string]corev1.EnvVar{}
	for _, e := range c.Env {
		env[e.Name] = e
	}
	route := buildKamailioRouteService(testKamailioCluster())
	if env["KAMAILIO_SERVICE"].Value != route.Name || route.Name == sts.Spec.ServiceName || env["POD_NAMESPACE"].ValueFrom == nil {
		t.Fatalf("the pod's route name needs the route Service (%q) and namespace: %+v %+v", route.Name, env["KAMAILIO_SERVICE"], env["POD_NAMESPACE"])
	}
	if route.Spec.Selector != nil || route.Spec.ClusterIP != corev1.ClusterIPNone {
		t.Fatalf("the route Service is headless with no selector (the operator writes its EndpointSlice): %+v", route.Spec)
	}
	if svc := buildKamailioService(testKamailioCluster()); svc.Name != sts.Spec.ServiceName || svc.Spec.PublishNotReadyAddresses {
		t.Fatalf("the governing Service %q publishes only ready pods: %+v", svc.Name, svc.Spec)
	}
}

// Each pod's route name follows its address, and keeps the last one while the pod has none: a Kamailio restarting
// in place is found where it was, not missing from DNS.
func TestKamailioRouteSlice(t *testing.T) {
	kc := testKamailioCluster()
	pod := func(name, ip string) corev1.Pod {
		return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.PodStatus{PodIP: ip}}
	}
	addrs := func(s *discoveryv1.EndpointSlice) map[string]string {
		out := map[string]string{}
		for _, ep := range s.Endpoints {
			if ep.Conditions.Ready == nil || !*ep.Conditions.Ready {
				t.Errorf("%s is not ready, and DNS would leave it out", *ep.Hostname)
			}
			out[*ep.Hostname] = strings.Join(ep.Addresses, ",")
		}
		return out
	}
	s := buildKamailioRouteSlice(kc, []corev1.Pod{pod("proxy-kamailio-0", "10.0.0.5"), pod("proxy-kamailio-1", "10.0.0.6")}, nil)
	if s.Labels[discoveryv1.LabelServiceName] != kamailioRouteName(kc) || s.Labels[discoveryv1.LabelManagedBy] != kamailioRouteManager || s.AddressType != discoveryv1.AddressTypeIPv4 {
		t.Fatalf("slice: %+v", s.ObjectMeta)
	}
	if got := addrs(s); got["proxy-kamailio-0"] != "10.0.0.5" || got["proxy-kamailio-1"] != "10.0.0.6" {
		t.Fatalf("running: %v", got)
	}
	// proxy-kamailio-0 is being replaced (gone, or not running yet); proxy-kamailio-1 moved; a stray pod past
	// the replicas gets no name.
	s = buildKamailioRouteSlice(kc, []corev1.Pod{pod("proxy-kamailio-0", ""), pod("proxy-kamailio-1", "10.0.0.7"), pod("proxy-kamailio-2", "10.0.0.8")}, s)
	if got := addrs(s); len(got) != 2 || got["proxy-kamailio-0"] != "10.0.0.5" || got["proxy-kamailio-1"] != "10.0.0.7" {
		t.Fatalf("restarting: %v", got)
	}
	if got := addrs(buildKamailioRouteSlice(kc, nil, s)); got["proxy-kamailio-0"] != "10.0.0.5" {
		t.Fatalf("no pods at all: %v", got)
	}
}

// A bind address's name follows the address from pod to pod: to the standby that takes it over, while the lost
// active's name keeps pointing where it was.
func TestKamailioRouteSliceNamesBindAddresses(t *testing.T) {
	kc := testKamailioCluster()
	pod := func(name, ip, bind string, ready bool) corev1.Pod {
		p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.PodStatus{PodIP: ip}}
		if bind != "" {
			p.Annotations = map[string]string{sipv1alpha1.BindAddressAnnotation: bind}
		}
		if ready {
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		}
		return p
	}
	addrs := func(s *discoveryv1.EndpointSlice) map[string]string {
		out := map[string]string{}
		for _, ep := range s.Endpoints {
			out[*ep.Hostname] = strings.Join(ep.Addresses, ",")
		}
		return out
	}
	// The active holds 172.18.255.204; the standby waits with none.
	s := buildKamailioRouteSlice(kc, []corev1.Pod{pod("proxy-kamailio-0", "10.0.0.5", "172.18.255.204", true), pod("proxy-kamailio-1", "10.0.0.6", "", false)}, nil)
	if got := addrs(s); got["172-18-255-204"] != "10.0.0.5" || len(got) != 3 {
		t.Fatalf("active: %v", got)
	}
	// The active's node is lost: its pod is gone and the address has no pod yet. The name keeps its last address.
	s = buildKamailioRouteSlice(kc, []corev1.Pod{pod("proxy-kamailio-1", "10.0.0.6", "", false)}, s)
	if got := addrs(s); got["172-18-255-204"] != "10.0.0.5" {
		t.Fatalf("address moving: %v", got)
	}
	// The standby takes the address; the lost pod's replacement, not ready, still claims it as well.
	s = buildKamailioRouteSlice(kc, []corev1.Pod{pod("proxy-kamailio-0", "10.0.0.7", "172.18.255.204", false), pod("proxy-kamailio-1", "10.0.0.6", "172.18.255.204", true)}, s)
	if got := addrs(s); got["172-18-255-204"] != "10.0.0.6" || got["proxy-kamailio-0"] != "10.0.0.7" {
		t.Fatalf("taken over: %v", got)
	}
	// A bind address that is the pod's own address gets no name: the start script advertises none for it.
	if got := addrs(buildKamailioRouteSlice(kc, []corev1.Pod{pod("proxy-kamailio-0", "10.0.0.5", "10.0.0.5", true)}, nil)); len(got) != 1 {
		t.Fatalf("bind address is the pod's own: %v", got)
	}
	if got := bindAddressLabel("fd00::1"); got != "fd00--1" {
		t.Fatalf("IPv6 label: %q", got)
	}
}

func TestKamailioPodMountsAndPorts(t *testing.T) {
	spec := buildKamailioStatefulSet(testKamailioCluster(), "proxy-kamailio-cfg-abc", "abc").Spec.Template.Spec
	c := spec.Containers[0]
	mounts := map[string]string{}
	for _, m := range c.VolumeMounts {
		mounts[m.Name] = m.MountPath
	}
	if mounts["config"] != kamailioConfigDir || mounts["dispatcher"] != kamailioDispatcherDir {
		t.Fatalf("mounts %v", mounts)
	}
	for _, v := range spec.Volumes {
		switch v.Name {
		case "config":
			if v.ConfigMap.Name != "proxy-kamailio-cfg-abc" {
				t.Fatalf("config snapshot %s", v.ConfigMap.Name)
			}
		case "dispatcher":
			src := v.Projected.Sources
			if len(src) != 2 || src[0].ConfigMap.Name != "proxy-kamailio-dispatcher" || src[0].ConfigMap.Items != nil ||
				src[1].Secret.Name != "proxy-kamailio-credentials" || src[1].Secret.Items != nil || !*src[1].Secret.Optional {
				t.Fatal("the tables are mounted whole, the ConfigMap's and the credentials Secret's in one directory, so they update in place")
			}
		}
	}
	ports := map[string]int32{}
	for _, p := range c.Ports {
		ports[p.Name] = p.HostPort
	}
	if ports["sip-udp"] != 5060 || ports["rpc"] != 5070 || ports["metrics"] != 5071 {
		t.Fatalf("ports %v", ports)
	}
}

func TestKamailioConfigChangeChangesTemplate(t *testing.T) {
	a, _ := templateHash(&buildKamailioStatefulSet(testKamailioCluster(), "proxy-kamailio-cfg-a", "a").Spec.Template)
	b, _ := templateHash(&buildKamailioStatefulSet(testKamailioCluster(), "proxy-kamailio-cfg-b", "b").Spec.Template)
	if a == b {
		t.Fatal("a new config must be a new template, so the fleet rolls")
	}
}

func TestCombineDispatcherLists(t *testing.T) {
	edge := renderDispatcherList(1, []destination{{URI: "sip:10.0.0.1:5060", Pod: "edge-0", Node: "n1"}, {URI: "sip:10.0.0.2:5060", Pod: "edge-1"}})
	// A list holding another set's lines too, as a hand-edited one might: only the fleet's own set is taken.
	overflow := renderDispatcherList(2, []destination{{URI: "sip:10.0.1.1:5080;transport=tcp"}}) + "1 sip:10.9.9.9:5060 0 0 0\n"
	content, uris := combineDispatcherLists([]dispatchSet{
		{cluster: "overflow", setID: 2, list: overflow},
		{cluster: "edge", setID: 1, list: edge},
		{cluster: "new", setID: 3},
	})
	want := []string{
		"2 sip:10.0.1.1:5080;transport=tcp 8 0 0",
		"1 sip:10.0.0.1:5060 8 0 duid=edge-0;node=n1",
		"1 sip:10.0.0.2:5060 8 0 duid=edge-1",
	}
	var got []string
	for line := range strings.SplitSeq(content, "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			got = append(got, line)
		}
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("combined list:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if len(uris[1]) != 2 || len(uris[2]) != 1 || uris[3] == nil || len(uris[3]) != 0 {
		t.Fatalf("uris %v: a set with no list yet is there, and empty", uris)
	}
	if !sameURIs(parseDispatcherURIs(content, 1), uris[1]) {
		t.Fatal("the combined list parses back")
	}
}
