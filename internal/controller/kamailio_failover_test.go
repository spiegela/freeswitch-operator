package controller

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
)

func kamailioTestScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = sipv1alpha1.AddToScheme(scheme)
	return scheme
}

// An active and a standby on one address: the active's node is lost and its JSON-RPC port goes unanswered, so it is
// Failed, its node fenced (for the pool to move the address to the standby) and the pod deleted. The standby, which
// has never been ready, is neither probed nor failed over. The failover is done once the standby is ready.
func TestKamailioFailover(t *testing.T) {
	kc := &sipv1alpha1.KamailioCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "proxy", Namespace: "telephony"},
		Spec: sipv1alpha1.KamailioClusterSpec{Failover: &sipv1alpha1.KamailioFailoverSpec{
			Mode: sipv1alpha1.FailoverAutomatic, FailAfterSeconds: ptr.To[int32](0),
		}},
	}
	active := hpod("proxy-0", "a")
	standby := unready(hpod("proxy-1", "b"), t0.Add(-time.Hour))
	delete(standby.Annotations, sipv1alpha1.FirstReadyAnnotation)
	for _, p := range []*corev1.Pod{&active, &standby} {
		p.Namespace, p.Labels = "telephony", kamailioSelectorLabels(kc)
	}
	lost, healthy := hnode("a", corev1.ConditionUnknown, t0.Add(-time.Minute)), hnode("b", corev1.ConditionTrue, t0.Add(-time.Hour))
	c := fake.NewClientBuilder().WithScheme(kamailioTestScheme()).WithObjects(kc, &active, &standby, lost, healthy).
		WithStatusSubresource(kc).Build()
	ctx := context.Background()
	if err := c.Get(ctx, client.ObjectKeyFromObject(kc), kc); err != nil {
		t.Fatal(err)
	}
	r := &KamailioClusterReconciler{
		Client: c, Now: func() time.Time { return t0 },
		Probes: fakeProbes{active.UID: {Failing: true, Since: t0.Add(-10 * time.Second), Message: "JSON-RPC port probes unanswered"}},
	}
	status := kc.Status.DeepCopy()
	status.Members = []sipv1alpha1.KamailioMember{{Member: sipv1alpha1.Member{Pod: "proxy-0"}}, {Member: sipv1alpha1.Member{Pod: "proxy-1"}}}
	pods := []corev1.Pod{active, standby}
	nodes := map[string]*corev1.Node{"a": lost, "b": healthy}
	fleet := fleetRef{kind: kindKamailio, namespace: "telephony", name: "proxy"}
	if _, err := r.syncHealth(ctx, kc, fleet, resolveKamailio(kc), pods, nodes, status); err != nil {
		t.Fatal(err)
	}

	if rec := status.LastFailover; rec == nil || rec.Pod != "proxy-0" || rec.Trigger != sipv1alpha1.FailoverTriggerAutomatic ||
		rec.PodDeletedAt == nil || rec.CompletedAt != nil {
		t.Fatalf("record %+v", rec)
	}
	h := status.Members[0].Health
	if h == nil || h.State != sipv1alpha1.HealthFailed || len(h.Signals) != 2 || h.Signals[1].Type != sipv1alpha1.SignalRPCUnreachable {
		t.Errorf("active's health %+v", h)
	}
	if h := status.Members[1].Health; h == nil || h.State != sipv1alpha1.HealthHealthy {
		t.Errorf("standby's health %+v", h)
	}
	var n corev1.Node
	if err := c.Get(ctx, client.ObjectKey{Name: "a"}, &n); err != nil || !nodeFenced(&n) {
		t.Errorf("node a fenced: %v, err %v", nodeFenced(&n), err)
	}
	var p corev1.Pod
	if err := c.Get(ctx, client.ObjectKeyFromObject(&active), &p); !apierrors.IsNotFound(err) {
		t.Errorf("active pod still there: %v", err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(&standby), &p); err != nil {
		t.Errorf("standby pod: %v", err)
	}

	// The standby takes the address and becomes ready: the failover is done.
	standby.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(t0.Add(5 * time.Second))}}
	completeKamailioFailover(2, []corev1.Pod{standby}, status.LastFailover, t0.Add(6*time.Second))
	if rec := status.LastFailover; rec.CompletedAt == nil || rec.ReplacementNode != "b" {
		t.Errorf("after the standby took over: %+v", rec)
	}
}

// A pod that was ready before the failover started doesn't complete it: nothing has taken over yet.
func TestKamailioFailoverWaitsForATakeover(t *testing.T) {
	rec := &sipv1alpha1.FailoverRecord{Pod: "proxy-0", PodUID: "proxy-0-uid", StartedAt: metav1.NewTime(t0)}
	completeKamailioFailover(2, []corev1.Pod{hpod("proxy-1", "b")}, rec, t0.Add(time.Minute))
	if rec.CompletedAt != nil {
		t.Errorf("completed by a pod ready since before: %+v", rec)
	}
}

func TestSIPProberProbesKamailioRPC(t *testing.T) {
	kc := &sipv1alpha1.KamailioCluster{ObjectMeta: metav1.ObjectMeta{Name: "proxy", Namespace: "telephony"}}
	active := hpod("proxy-0", "a")
	standby := hpod("proxy-1", "b")
	delete(standby.Annotations, sipv1alpha1.FirstReadyAnnotation)
	for i, p := range []*corev1.Pod{&active, &standby} {
		p.Namespace, p.Labels, p.Status.PodIP = "telephony", kamailioSelectorLabels(kc), "10.0.0."+strconv.Itoa(i+1)
	}
	c := fake.NewClientBuilder().WithScheme(kamailioTestScheme()).WithObjects(kc, &active, &standby).Build()
	now := t0
	p := &SIPProber{
		Client: c, KamailioEvents: make(chan event.GenericEvent, 4), Now: func() time.Time { return now },
		RPCProbe: func(_ context.Context, host string, port int32, _ sipv1alpha1.DispatcherTransport, _ time.Duration) error {
			if host != "10.0.0.1" || port != 5070 {
				t.Errorf("probed %s:%d", host, port)
			}
			return errors.New("connection refused")
		},
	}
	sem := make(chan struct{}, 4)
	for range 3 { // the default failureThreshold, at the default 2 s period
		var wg sync.WaitGroup
		p.tick(context.Background(), sem, &wg)
		wg.Wait()
		now = now.Add(2 * time.Second)
	}
	if r, ok := p.Result(active.UID); !ok || !r.Failing || r.Message != "JSON-RPC port probes unanswered: connection refused" {
		t.Fatalf("active: %+v %v", r, ok)
	}
	if _, ok := p.Result(standby.UID); ok {
		t.Error("probed a standby that has never been ready")
	}
	select {
	case ev := <-p.KamailioEvents:
		if _, ok := ev.Object.(*sipv1alpha1.KamailioCluster); !ok || ev.Object.GetName() != "proxy" {
			t.Errorf("event %T %s", ev.Object, ev.Object.GetName())
		}
	default:
		t.Fatal("no event when the signal started failing")
	}
}

func TestHTTPAnswers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer srv.Close()
	host, port := hostPort(t, srv.Listener.Addr())
	if err := HTTPAnswers(context.Background(), host, port, "", time.Second); err != nil {
		t.Errorf("a 401 is an answer: %v", err)
	}
	srv.Close()
	if err := HTTPAnswers(context.Background(), host, port, "", time.Second); err == nil {
		t.Error("a closed port answered")
	}
}

func hostPort(t *testing.T, a net.Addr) (string, int32) {
	t.Helper()
	host, p, err := net.SplitHostPort(a.String())
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(p)
	if err != nil || strings.Contains(host, ":") {
		t.Fatalf("address %s", a)
	}
	return host, int32(n)
}
