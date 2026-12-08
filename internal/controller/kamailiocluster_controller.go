/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
	"github.com/spiegela/freeswitch-operator/internal/addresspool"
	"github.com/spiegela/freeswitch-operator/internal/siproute"
)

const (
	dispatchClusterField = "spec.dispatch.freeswitchCluster"
	conditionSetConflict = "SetConflict"
	// kamailioTokenHashAnnotation on the pod template is a hash of the JSON-RPC token.
	kamailioTokenHashAnnotation = "sip.instruments.com/jsonrpc-token-hash"
)

// KamailioClusterReconciler reconciles a KamailioCluster object.
type KamailioClusterReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// NewNotifier builds the JSON-RPC notifier for one Kamailio pod. Nil disables notification.
	NewNotifier NotifierFactory
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// APIReader reads straight from the API server, for fencing a node; nil means the Client.
	APIReader client.Reader
	// Probes reads the prober's results for Kamailio's JSON-RPC port; nil means no probe signal.
	Probes SIPProbeResults
	// ProbeEvents, when set, delivers fleets whose probe or node lease signal changed (the prober's and
	// NodeLeases' KamailioEvents).
	ProbeEvents <-chan event.GenericEvent
	// NodeLeases reads when each node's lease was last seen renewed; nil means a node is lost only by its Ready
	// condition.
	NodeLeases NodeLeaseResults
	// Resolver looks up the DNS names in Peers' sources; nil means the cluster's DNS server.
	Resolver NameResolver
	// Recorder records events on the cluster; nil records none.
	Recorder events.EventRecorder

	names nameCache
}

// +kubebuilder:rbac:groups=sip.instruments.com,resources=kamailioclusters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=sip.instruments.com,resources=kamailioclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=sip.instruments.com,resources=kamailioclusters/finalizers,verbs=update
// +kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile moves a proxy fleet toward its spec: the JSON-RPC token, the rendered config and the objects around
// the pods, one planned replacement at a time, its tables (the combined dispatcher list, its Peers' sources) and
// their live reload, and the status, its Peers' included.
func (r *KamailioClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	fleet := fleetRef{kind: kindKamailio, namespace: req.Namespace, name: req.Name}
	var kc sipv1alpha1.KamailioCluster
	if err := r.Get(ctx, req.NamespacedName, &kc); err != nil {
		if apierrors.IsNotFound(err) {
			forgetFleet(fleet)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if kc.DeletionTimestamp != nil {
		forgetFleet(fleet)
		return ctrl.Result{}, nil
	}
	cfg := resolveKamailio(&kc)
	status := kc.Status.DeepCopy()
	status.ObservedGeneration = kc.Generation

	token, err := r.ensureToken(ctx, &kc)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.ensureScripts(ctx, &kc); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.ensureService(ctx, &kc); err != nil {
		return ctrl.Result{}, err
	}
	if err := ensurePDB(ctx, r.Client, r.Scheme, &kc, newPDB(kamailioName(&kc), kc.Namespace, kamailioLabels(&kc), kamailioSelectorLabels(&kc))); err != nil {
		return ctrl.Result{}, err
	}

	sets, problems, err := r.loadSets(ctx, &kc)
	if err != nil {
		return ctrl.Result{}, err
	}
	if status.SignalingAddresses, err = r.poolAddresses(ctx, cfg.addressPool); err != nil {
		return ctrl.Result{}, err
	}
	status.Media = make([]sipv1alpha1.FleetMediaAddresses, len(sets))
	for i, s := range sets {
		status.Media[i].FreeswitchCluster = s.cluster
		if status.Media[i].Addresses, err = r.poolAddresses(ctx, s.pool); err != nil {
			return ctrl.Result{}, err
		}
	}
	claims, peerSets, behaviour, resolveAgain, err := r.syncPeers(ctx, &kc, sets, status)
	if err != nil {
		return ctrl.Result{}, err
	}
	routes, err := r.syncRoutes(ctx, &kc, sets, claims, peerSets)
	if err != nil {
		return ctrl.Result{}, err
	}
	served, tlsAgain, err := r.syncTLS(ctx, &kc, status)
	if err != nil {
		return ctrl.Result{}, err
	}
	rendered, err := renderKamailioConfig(kamailioConfigData{
		Name:           kc.Name,
		SIPPort:        cfg.sipPort,
		RPCPort:        cfg.rpcPort,
		MetricsPort:    cfg.metricsPort,
		DispatcherList: kamailioDispatcher,
		TablesDir:      kamailioDispatcherDir,
		Sets:           dispatchSetIDs(sets),
		Capture:        kc.Spec.Capture,
		TLS:            tlsConfigOf(&kc, cfg, served),
	})
	if err != nil {
		return ctrl.Result{}, err
	}
	configHash := contentHash(rendered)
	configName := kamailioConfigName(&kc, configHash)
	if err := r.ensureConfigSnapshot(ctx, &kc, configName, rendered); err != nil {
		return ctrl.Result{}, err
	}
	sts, err := r.ensureStatefulSet(ctx, &kc, configName, configHash, token)
	if err != nil {
		return ctrl.Result{}, err
	}

	pods, nodes, err := r.syncPods(ctx, &kc, cfg, sts, configName)
	if err != nil {
		return ctrl.Result{}, err
	}

	var standby map[string]bool
	if cfg.addressSource == sipv1alpha1.ExternalAddressAddressPool && cfg.requireAddress {
		var pool sipv1alpha1.SIPAddressPool
		if err := r.Get(ctx, types.NamespacedName{Name: cfg.addressPool}, &pool); client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
		standby = settledStandbys(&pool.Status, fleet, pods, sts.Status.UpdateRevision)
	}
	decision := nextPodToReplace(pods, sts.Status.UpdateRevision, cfg.replicas, standby)
	if err := replacePod(ctx, r.Client, fleet, decision, sts.Status.UpdateRevision); err != nil {
		return ctrl.Result{}, err
	}

	members, ready, updated := fleetMembers(pods, sts.Status.UpdateRevision)
	status.Members = make([]sipv1alpha1.KamailioMember, len(members))
	for i, m := range members {
		status.Members[i] = sipv1alpha1.KamailioMember{Member: m}
	}
	// Health first: syncTables' JSON-RPC calls to a pod on a lost node each wait out their timeout, which would
	// hold back the failover that moves its address.
	healthAgain, healthErr := r.syncHealth(ctx, &kc, fleet, cfg, pods, nodes, status)

	requeue, err := r.syncTables(ctx, &kc, fleet, cfg, token, sets, claims, peerSets, routes, behaviour, served, pods, status)
	if err != nil {
		return ctrl.Result{}, err
	}
	availableAgain := r.syncPeerAvailable(ctx, &kc, fleet, cfg, token, peerSets, pods)
	requeue = minPositive(minPositive(minPositive(minPositive(minPositive(requeue, healthAgain), resolveAgain), availableAgain), routes.recheck), tlsAgain)
	status.Replicas = int32(len(pods))
	status.ReadyReplicas = ready
	status.UpdatedReplicas = updated
	status.CurrentRevision = sts.Status.CurrentRevision
	status.UpdateRevision = sts.Status.UpdateRevision
	setFleetConditions(&status.Conditions, kc.Generation, ready, cfg.replicas-int32(len(standby)), decision)
	if len(problems) > 0 {
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: conditionSetConflict, Status: metav1.ConditionTrue, Reason: "FleetLeftOut", Message: strings.Join(problems, "; "), ObservedGeneration: kc.Generation})
	} else {
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: conditionSetConflict, Status: metav1.ConditionFalse, Reason: "AllFleetsDispatched", Message: "every fleet in spec.dispatch is in the dispatcher list", ObservedGeneration: kc.Generation})
	}
	recordFleet(fleet, fleetObservation{
		desired: cfg.replicas, pods: pods, outdated: decision.Outdated, conditions: status.Conditions,
		maxDrainSeconds: cfg.maxDrainSeconds, now: r.now(),
	})
	recordCertificate(fleet, kc.Spec.TLS != nil, status.TLS)

	if !equalJSON(&kc.Status, status) {
		kc.Status = *status
		if err := r.Status().Update(ctx, &kc); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			return ctrl.Result{}, err
		}
	}
	if healthErr != nil {
		return ctrl.Result{}, healthErr
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// syncPods lists the fleet's pods, sorted by name, and brings what surrounds them up to date: pods on fenced nodes
// deleted, external addresses and route names synced, and config snapshots no pod uses pruned.
func (r *KamailioClusterReconciler) syncPods(ctx context.Context, kc *sipv1alpha1.KamailioCluster, cfg kamailioSettings, sts *appsv1.StatefulSet, configName string) ([]corev1.Pod, map[string]*corev1.Node, error) {
	var podList corev1.PodList
	if err := r.List(ctx, &podList, client.InNamespace(kc.Namespace), client.MatchingLabels(kamailioSelectorLabels(kc))); err != nil {
		return nil, nil, err
	}
	pods := podList.Items
	slices.SortFunc(pods, func(a, b corev1.Pod) int { return strings.Compare(a.Name, b.Name) })

	nodes, err := podNodes(ctx, r.Client, pods)
	if err != nil {
		return nil, nil, err
	}
	if err := r.deletePodsOnFencedNodes(ctx, pods, nodes); err != nil {
		return nil, nil, err
	}
	if err := syncExternalAddresses(ctx, r.Client, cfg.addressSource, cfg.addressPool, pods, nodes); err != nil {
		return nil, nil, err
	}
	if err := r.ensureRouteNames(ctx, kc, pods); err != nil {
		return nil, nil, err
	}
	keep := map[string]bool{configName: true}
	for i := range pods {
		for _, v := range pods[i].Spec.Volumes {
			if v.ConfigMap != nil {
				keep[v.ConfigMap.Name] = true
			}
		}
	}
	if err := pruneConfigSnapshots(ctx, r.Client, kc, sts, client.MatchingLabels{sipv1alpha1.KamailioClusterLabel: kc.Name}, keep); err != nil {
		return nil, nil, err
	}
	return pods, nodes, nil
}

// deletePodsOnFencedNodes deletes at once, with no drain, each pod on a fenced node. A fence is a failover's (or a
// person's) verdict that the node has failed: pools take their addresses off it, so a Kamailio there serves nothing,
// and the StatefulSet starts its replacement on another node only once the pod is gone. A lost node may never run a
// drain, so none is waited for.
func (r *KamailioClusterReconciler) deletePodsOnFencedNodes(ctx context.Context, pods []corev1.Pod, nodes map[string]*corev1.Node) error {
	for i := range pods {
		p := &pods[i]
		if n := nodes[p.Spec.NodeName]; n == nil || !nodeFenced(n) {
			continue
		}
		deleted, err := deleteAtOnce(ctx, r.Client, p)
		if err != nil {
			return fmt.Errorf("deleting pod %s on fenced node %s: %w", p.Name, p.Spec.NodeName, err)
		}
		if deleted {
			logf.FromContext(ctx).Info("deleted a pod on a fenced node, to start it on another", "pod", p.Name, "node", p.Spec.NodeName)
		}
	}
	return nil
}

// settledStandbys returns the fleet's standbys: pods on the update revision, placed on a node, that wait unready for
// an external address the pool has none left to give (more replicas than addresses, with one required). A roll
// doesn't wait for them to become ready, and they don't count against the fleet being ready. Only once the pool is
// settled: every address is Bound for pods that are on its node (or Fenced, or in a Conflict, so out of reach). An
// address free, idle, in error or still binding, or claimed for a pod no longer on its node (deleted and recreated
// elsewhere), may yet go to one of these pods, so meanwhile none counts, and a roll can't replace a second active
// while the address the first held is on its way to the standby. A pool with no addresses settles nothing.
func settledStandbys(pool *sipv1alpha1.SIPAddressPoolStatus, fleet fleetRef, pods []corev1.Pod, updateRevision string) map[string]bool {
	if len(pool.Addresses) == 0 {
		return nil
	}
	nodeOf := map[string]string{}
	for i := range pods {
		nodeOf[pods[i].Name] = pods[i].Spec.NodeName
	}
	held := map[string]bool{}
	for i := range pool.Addresses {
		a := &pool.Addresses[i]
		switch {
		case a.State == sipv1alpha1.PoolAddressFenced || a.State == sipv1alpha1.PoolAddressConflict:
			continue
		case a.State != sipv1alpha1.PoolAddressBound || len(a.ClaimedBy) == 0 ||
			addresspool.AwaitingProvider(a) || addresspool.AwaitingAgent(a):
			return nil
		}
		for _, c := range a.ClaimedBy {
			if c.Kind == fleet.kind && c.Namespace == fleet.namespace && c.Name == fleet.name && nodeOf[c.Pod] != a.Node {
				return nil
			}
		}
		held[a.Node] = true
	}
	standby := map[string]bool{}
	for i := range pods {
		p := &pods[i]
		if p.DeletionTimestamp == nil && p.Spec.NodeName != "" && !held[p.Spec.NodeName] && !podReady(p) &&
			podRevision(p) == updateRevision {
			standby[p.Name] = true
		}
	}
	return standby
}

// deleteAtOnce deletes the pod with no grace period. deleted is false when it was already gone, or already replaced
// by a new pod of the same name (the UID precondition conflicts).
func deleteAtOnce(ctx context.Context, c client.Client, p *corev1.Pod) (deleted bool, err error) {
	uid := p.UID
	switch err := c.Delete(ctx, p, client.Preconditions{UID: &uid}, client.GracePeriodSeconds(0)); {
	case apierrors.IsNotFound(err), apierrors.IsConflict(err):
		return false, nil
	case err != nil:
		return false, err
	}
	return true, nil
}

// dispatchSetIDs is the set IDs of the dispatch sets, in order.
func dispatchSetIDs(sets []dispatchSet) []int32 {
	ids := make([]int32, len(sets))
	for i, s := range sets {
		ids[i] = s.setID
	}
	return ids
}

func (r *KamailioClusterReconciler) event(kc *sipv1alpha1.KamailioCluster, typ, reason, action, note string, args ...any) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(kc, nil, typ, reason, action, note, args...)
}

func (r *KamailioClusterReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// ensureToken creates the JSON-RPC token Secret once and returns the token. An existing token is kept, so pods
// and operator agree across operator restarts. Pods read it only at start, so the pod template carries the token's
// hash: a replaced token rolls the fleet, and until a pod is replaced the operator's calls to it are refused and
// the reload retried.
func (r *KamailioClusterReconciler) ensureToken(ctx context.Context, kc *sipv1alpha1.KamailioCluster) (string, error) {
	key := types.NamespacedName{Namespace: kc.Namespace, Name: kamailioTokenName(kc)}
	var secret corev1.Secret
	err := r.Get(ctx, key, &secret)
	switch {
	case err == nil:
		if !metav1.IsControlledBy(&secret, kc) {
			return "", fmt.Errorf("secret %s exists and is not this KamailioCluster's", key)
		}
		if t := string(secret.Data[kamailioTokenKey]); t != "" {
			return t, nil
		}
	case !apierrors.IsNotFound(err):
		return "", err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw)
	if apierrors.IsNotFound(err) {
		secret = corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Labels: kamailioLabels(kc)},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{kamailioTokenKey: []byte(token)},
		}
		if err := controllerutil.SetControllerReference(kc, &secret, r.Scheme); err != nil {
			return "", err
		}
		return token, r.Create(ctx, &secret)
	}
	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	secret.Data[kamailioTokenKey] = []byte(token)
	return token, r.Update(ctx, &secret)
}

func (r *KamailioClusterReconciler) ensureScripts(ctx context.Context, kc *sipv1alpha1.KamailioCluster) error {
	want := buildKamailioScriptsConfigMap(kc)
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: want.Name, Namespace: want.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, cm, func() error {
		cm.Labels = want.Labels
		cm.Data = want.Data
		return controllerutil.SetControllerReference(kc, cm, r.Scheme)
	})
	return err
}

func (r *KamailioClusterReconciler) ensureService(ctx context.Context, kc *sipv1alpha1.KamailioCluster) error {
	want := buildKamailioService(kc)
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: want.Name, Namespace: want.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		svc.Labels = want.Labels
		if svc.CreationTimestamp.IsZero() {
			svc.Spec.ClusterIP = corev1.ClusterIPNone
		}
		svc.Spec.Selector = want.Spec.Selector
		svc.Spec.Ports = want.Spec.Ports
		// An earlier build published not-ready pods here, for their names; those are the route Service's now.
		svc.Spec.PublishNotReadyAddresses = false
		return controllerutil.SetControllerReference(kc, svc, r.Scheme)
	})
	return err
}

// ensureRouteNames keeps the route Service and the EndpointSlice that names each pod in it.
func (r *KamailioClusterReconciler) ensureRouteNames(ctx context.Context, kc *sipv1alpha1.KamailioCluster, pods []corev1.Pod) error {
	want := buildKamailioRouteService(kc)
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: want.Name, Namespace: want.Namespace}}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		svc.Labels = want.Labels
		if svc.CreationTimestamp.IsZero() {
			svc.Spec.ClusterIP = corev1.ClusterIPNone
		}
		svc.Spec.Selector = nil
		svc.Spec.Ports = want.Spec.Ports
		return controllerutil.SetControllerReference(kc, svc, r.Scheme)
	}); err != nil {
		return err
	}

	slice := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Name: kamailioRouteName(kc), Namespace: kc.Namespace}}
	var prev *discoveryv1.EndpointSlice
	if err := r.Get(ctx, client.ObjectKeyFromObject(slice), slice); err == nil {
		prev = slice.DeepCopy()
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	wantSlice := buildKamailioRouteSlice(kc, pods, prev)
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, slice, func() error {
		slice.Labels = wantSlice.Labels
		if slice.CreationTimestamp.IsZero() {
			slice.AddressType = wantSlice.AddressType
		}
		slice.Ports = wantSlice.Ports
		slice.Endpoints = wantSlice.Endpoints
		return controllerutil.SetControllerReference(kc, slice, r.Scheme)
	})
	return err
}

// ensureConfigSnapshot creates the immutable ConfigMap holding a rendered kamailio.cfg. Its name is the content's
// hash, so one that exists already holds the right file.
func (r *KamailioClusterReconciler) ensureConfigSnapshot(ctx context.Context, kc *sipv1alpha1.KamailioCluster, name, rendered string) error {
	var existing corev1.ConfigMap
	err := r.Get(ctx, types.NamespacedName{Namespace: kc.Namespace, Name: name}, &existing)
	if err == nil {
		if existing.DeletionTimestamp != nil {
			return fmt.Errorf("config snapshot %s is being deleted; will recreate it", name)
		}
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	labels := kamailioLabels(kc)
	labels[configSnapshotLabel] = configSnapshotValue
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: kc.Namespace, Labels: labels},
		Immutable:  ptr.To(true),
		Data:       map[string]string{"kamailio.cfg": rendered},
	}
	if err := controllerutil.SetControllerReference(kc, cm, r.Scheme); err != nil {
		return err
	}
	if err := r.Create(ctx, cm); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
}

// ensureStatefulSet writes the StatefulSet, replacing the pod template only when the operator's rendering of it
// changes (as for a FreeswitchCluster). The pods read the JSON-RPC token only at start, so the template carries its
// hash (never the token): a new token is a new template, and the fleet rolls onto it.
func (r *KamailioClusterReconciler) ensureStatefulSet(ctx context.Context, kc *sipv1alpha1.KamailioCluster, configName, configHash, token string) (*appsv1.StatefulSet, error) {
	want := buildKamailioStatefulSet(kc, configName, configHash)
	want.Spec.Template.Annotations[kamailioTokenHashAnnotation] = contentHash(token)
	hash, err := templateHash(&want.Spec.Template)
	if err != nil {
		return nil, err
	}
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: want.Name, Namespace: want.Namespace}}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, sts, func() error {
		sts.Labels = want.Labels
		if sts.CreationTimestamp.IsZero() {
			sts.Spec.Selector = want.Spec.Selector
			sts.Spec.ServiceName = want.Spec.ServiceName
			sts.Spec.PodManagementPolicy = want.Spec.PodManagementPolicy
		}
		sts.Spec.Replicas = want.Spec.Replicas
		sts.Spec.UpdateStrategy = want.Spec.UpdateStrategy
		if sts.Annotations[templateHashAnnotation] != hash {
			sts.Spec.Template = want.Spec.Template
			if sts.Annotations == nil {
				sts.Annotations = map[string]string{}
			}
			sts.Annotations[templateHashAnnotation] = hash
		}
		return controllerutil.SetControllerReference(kc, sts, r.Scheme)
	})
	return sts, err
}

// dispatchSet is one fleet's set, as its FreeswitchCluster publishes it.
type dispatchSet struct {
	cluster  string
	setID    int32
	list     string   // the fleet's own dispatcher.list
	starting []string // its pods starting with spec.recovery (StartingAddressesAnnotation), to admit
	pool     string   // the fleet's SIPAddressPool, if it draws from one
	numbers  *sipv1alpha1.FleetNumbers
	maxOut   *int32 // spec.dispatcher.maxOutboundCalls
	xfer     *sipv1alpha1.FleetTransfers
}

// loadSets reads each fleet in spec.dispatch, in order. A fleet that can't be used is left out and described in
// problems: missing, without spec.dispatcher, or with a setID an earlier fleet already has. One whose list isn't
// published yet is kept, with no destinations, so the config doesn't change when the list appears.
func (r *KamailioClusterReconciler) loadSets(ctx context.Context, kc *sipv1alpha1.KamailioCluster) (sets []dispatchSet, problems []string, err error) {
	byID := map[int32]string{}
	for _, d := range kc.Spec.Dispatch {
		var fsc sipv1alpha1.FreeswitchCluster
		if err := r.Get(ctx, types.NamespacedName{Namespace: kc.Namespace, Name: d.FreeswitchCluster}, &fsc); err != nil {
			if apierrors.IsNotFound(err) {
				problems = append(problems, fmt.Sprintf("FreeswitchCluster %s not found", d.FreeswitchCluster))
				continue
			}
			return nil, nil, err
		}
		if fsc.Spec.Dispatcher == nil {
			problems = append(problems, fmt.Sprintf("FreeswitchCluster %s has no spec.dispatcher", d.FreeswitchCluster))
			continue
		}
		id := resolve(&fsc).dispatcherSetID
		if other, taken := byID[id]; taken {
			problems = append(problems, fmt.Sprintf("FreeswitchCluster %s uses setID %d, as %s does; left out", d.FreeswitchCluster, id, other))
			continue
		}
		byID[id] = d.FreeswitchCluster
		s := dispatchSet{cluster: d.FreeswitchCluster, setID: id, pool: addressPoolName(fsc.Spec.ExternalAddress), numbers: fsc.Spec.Dispatcher.Numbers, maxOut: fsc.Spec.Dispatcher.MaxOutboundCalls, xfer: fsc.Spec.Transfers}
		var cm corev1.ConfigMap
		if err := r.Get(ctx, types.NamespacedName{Namespace: kc.Namespace, Name: fsc.Spec.Dispatcher.ConfigMapName}, &cm); err == nil {
			// Only the FreeswitchCluster's own list: a ConfigMap of that name it doesn't control isn't its.
			if metav1.IsControlledBy(&cm, &fsc) {
				s.list = cm.Data[dispatcherListKey]
				if a := cm.Annotations[sipv1alpha1.StartingAddressesAnnotation]; a != "" {
					s.starting = strings.Split(a, ",")
				}
			}
		} else if !apierrors.IsNotFound(err) {
			return nil, nil, err
		}
		sets = append(sets, s)
	}
	return sets, problems, nil
}

// poolAddresses are every address a SIPAddressPool has, sorted: what a peer allow-lists, whichever node holds each.
// None for no pool, or one not found.
func (r *KamailioClusterReconciler) poolAddresses(ctx context.Context, name string) ([]string, error) {
	if name == "" {
		return nil, nil
	}
	var pool sipv1alpha1.SIPAddressPool
	if err := r.Get(ctx, types.NamespacedName{Name: name}, &pool); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	var out []string
	for _, a := range pool.Status.Addresses {
		if a.Address != "" {
			out = append(out, a.Address)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// combineDispatcherLists renders the proxy fleet's dispatcher.list: each set's lines from its fleet's own list, in
// priority order, with every destination flagged for probing. It also returns the destinations in each set.
func combineDispatcherLists(sets []dispatchSet) (string, map[int32][]string) {
	var b strings.Builder
	b.WriteString("# Generated by freeswitch-operator from the FreeswitchClusters in spec.dispatch. Do not edit.\n")
	b.WriteString("# setid destination flags priority attributes\n")
	uris := map[int32][]string{}
	for _, s := range sets {
		uris[s.setID] = []string{}
		fmt.Fprintf(&b, "# set %d: FreeswitchCluster %s\n", s.setID, s.cluster)
		for line := range strings.SplitSeq(s.list, "\n") {
			f := strings.Fields(line)
			if len(f) < 2 || f[0] != strconv.Itoa(int(s.setID)) {
				continue
			}
			for len(f) < 5 {
				f = append(f, "0")
			}
			f[2] = kamailioProbingFlag
			b.WriteString(strings.Join(f, " ") + "\n")
			uris[s.setID] = append(uris[s.setID], f[1])
		}
	}
	return b.String(), uris
}

// kamailioTable is one db_text table in the fleet's ConfigMap, and how a pod reloads it and shows it holds it.
type kamailioTable struct {
	name    string // in status.tables
	key     string // its file in the ConfigMap
	content string
	secret  bool   // in the fleet's Secret (credentials), not its ConfigMap
	hashKey string // mixed into a secret table's hash
	after   string // a table that must be reloaded first
	reload  func(context.Context, DispatcherNotifier) error
}

// syncTables writes the fleet's tables (the combined dispatcher list, the permissions address table and db_text's
// version table) to its ConfigMap when one changes, takes destinations that left the dispatcher list out of every
// Kamailio pod at once, and, once the kubelet has had time to update the mounted files, has the pods reload each
// table that changed, checking that each did. It returns how long to wait before a reload is due or retried, or zero.
func (r *KamailioClusterReconciler) syncTables(ctx context.Context, kc *sipv1alpha1.KamailioCluster, fleet fleetRef, cfg kamailioSettings, token string, sets []dispatchSet, claims []sourceClaim, peerSets []peerSet, routes routeTables, behaviour peerBehaviour, served *servedCertificate, pods []corev1.Pod, status *sipv1alpha1.KamailioClusterStatus) (time.Duration, error) {
	log := logf.FromContext(ctx)
	dispatcher, want := combineDispatcherLists(sets)
	// The TLS listener is in the config once a certificate is served (Kamailio won't start without one).
	tlsOn := tlsConfigOf(kc, cfg, served) != nil
	peerList, peerWant := peerDispatcherList(peerSets, tlsOn)
	dispatcher += peerList
	maps.Copy(want, peerWant)
	peers, wantPeers := peerTable(peerSets, behaviour.entries, tlsOn)
	dialplan, wantDialplan := dialplanTable(behaviour, routes)
	if len(routes.cred) > 0 {
		behaviour.cred = maps.Clone(behaviour.cred)
		if behaviour.cred == nil {
			behaviour.cred = map[string]string{}
		}
		maps.Copy(behaviour.cred, routes.cred)
	}
	cred, wantCred := behaviour.credTable()
	addresses, wantAddresses := addressTable(claims)
	matches, wantMatches := peerMatchTable(claims)
	// peermatch before permissions: a shared source's new row then finds its rules already there.
	tables := []kamailioTable{
		// The dialplan and the cred htable before the peer htable, and the dialplan before the route htable: a Peer's
		// or a route's new key then finds its number rule, rewrite or credentials already there.
		{name: dialplanTableKey, key: dialplanTableKey, content: dialplan, reload: func(ctx context.Context, n DispatcherNotifier) error {
			return n.ReloadDialplan(ctx, wantDialplan)
		}},
		// In the fleet's Secret, not its ConfigMap. Its hash (in status and on the ConfigMap) is keyed with the
		// fleet's token, so it says nothing about a password.
		{name: credTableKey, key: credTableKey, content: cred, secret: true, hashKey: token, reload: func(ctx context.Context, n DispatcherNotifier) error {
			return n.ReloadHTable(ctx, credTableKey, wantCred)
		}},
		// The peer htable before the dispatcher list: a new destination's first probe result then finds its Peer's
		// name for the gauge, and route[PEER_SET] a set that is loaded or about to be.
		{name: peerTableKey, key: peerTableKey, content: peers, reload: func(ctx context.Context, n DispatcherNotifier) error {
			return n.ReloadHTable(ctx, peerTableKey, wantPeers)
		}},
		{name: "dispatcher", key: dispatcherListKey, content: dispatcher, reload: func(ctx context.Context, n DispatcherNotifier) error { return n.Reload(ctx, want) }},
		{name: peerMatchTableKey, key: peerMatchTableKey, content: matches, reload: func(ctx context.Context, n DispatcherNotifier) error {
			return n.ReloadHTable(ctx, peerMatchTableKey, wantMatches)
		}},
		{name: "permissions", key: addressTableKey, content: addresses, reload: func(ctx context.Context, n DispatcherNotifier) error { return n.ReloadAddresses(ctx, wantAddresses) }},
		{name: routeTableKey, key: routeTableKey, content: routes.route, after: dialplanTableKey, reload: func(ctx context.Context, n DispatcherNotifier) error {
			return n.ReloadHTable(ctx, routeTableKey, routes.wantRoute)
		}},
	}
	data := map[string]string{versionTableKey: versionTable()}
	tlsTable, tlsClose := r.tlsTable(ctx, kc, tlsOn, served, peerSets, behaviour.cas, data, status)
	tables = slices.Concat(tables, tlsTable)
	secretData := map[string]string{}
	if served != nil {
		// The edge's certificate, checked (syncTLS), beside the credentials: never in the ConfigMap.
		secretData[tlsCertKey] = string(served.cert)
		secretData[tlsKeyKey] = string(served.key)
	}
	for _, t := range tables {
		if t.secret {
			secretData[t.key] = t.content
			continue
		}
		data[t.key] = t.content
	}

	status.Sets = make([]sipv1alpha1.DispatchSet, 0, len(sets))
	bySet := map[int32]int{}
	for _, s := range sets {
		status.Sets = append(status.Sets, sipv1alpha1.DispatchSet{FreeswitchCluster: s.cluster, SetID: s.setID, Destinations: int32(len(want[s.setID]))})
		bySet[s.setID] = len(want[s.setID])
	}
	recordDestinations(fleet, bySet)

	notifier := r.podNotifier(kc, cfg, token, pods)
	if err := r.writeCredentials(ctx, kc, secretData); err != nil {
		return 0, err
	}
	credHash := tableHash(tables[slices.IndexFunc(tables, func(t kamailioTable) bool { return t.secret })])
	wasSuspended, err := r.suspendedRules(ctx, kc)
	if err != nil {
		return 0, err
	}
	cm, err := r.writeTables(ctx, kc, fleet, sets, want, data, credHash, tlsClose, notifier)
	if err != nil {
		return 0, err
	}
	if changed := suspensionChanges(wasSuspended, routes.suspended); len(changed) > 0 && notifier != nil {
		// Best effort: the route table brings the pods there too, once the kubelet has updated it.
		if err := notifier.Suspend(ctx, changed); err != nil {
			log.Error(err, "could not set routes' kill switches at once; the route table will", "rules", changed)
		}
	}
	if notifier != nil {
		// The fleets' pods recovering calls as they start re-invite them before the list names them; admitted again on
		// each look while they start, and the entries outlive the start (kamailioAdmittedTable).
		var starting []string
		for _, s := range sets {
			starting = append(starting, s.starting...)
		}
		if len(starting) > 0 {
			if err := notifier.Admit(ctx, starting); err != nil {
				log.Error(err, "could not admit the fleets' starting pods to Kamailio", "addresses", starting)
			}
		}
	}
	status.TablesUpdatedAt = nil
	if t, err := time.Parse(time.RFC3339Nano, cm.Annotations[sipv1alpha1.DispatcherUpdatedAtAnnotation]); err == nil {
		at := metav1.NewTime(t)
		status.TablesUpdatedAt = &at
	}

	// Kamailio reads the mounted tables when it starts, and the kubelet may not have caught those files up yet: a pod
	// that has become ready since the last reconcile gets the reloads and their checks too, or it could keep a stale
	// table while the status says every pod holds the current one. (kc.Status holds the last reconcile's members;
	// status.Members is already this one's.)
	reset := newlyActive(kc.Status.Members, pods)
	byName := map[string]sipv1alpha1.KamailioTable{}
	for _, t := range kc.Status.Tables {
		byName[t.Name] = t
	}
	status.Tables = make([]sipv1alpha1.KamailioTable, len(tables))
	pending := false
	for i, t := range tables {
		status.Tables[i] = sipv1alpha1.KamailioTable{Name: t.name, Hash: tableHash(t)}
		if !reset {
			status.Tables[i].ReloadedHash = byName[t.name].ReloadedHash
		}
		pending = pending || status.Tables[i].ReloadedHash != status.Tables[i].Hash
	}
	recordPendingReload(fleet, notifier != nil && pending)
	if notifier == nil || !pending {
		return 0, nil
	}
	if d := status.Tables[slices.IndexFunc(status.Tables, func(t sipv1alpha1.KamailioTable) bool { return t.Name == "dispatcher" })]; d.ReloadedHash != d.Hash {
		// The fleets' nodes only: a Peer's destination admitted would skip the source check, untagged, and keep its
		// X-Edge-* headers.
		var uris []string
		for _, s := range sets {
			uris = append(uris, want[s.setID]...)
		}
		// Best effort: the reload below covers these too, only later.
		if err := notifier.Admit(ctx, dispatcherHosts(uris)); err != nil {
			log.Error(err, "could not admit the fleets' addresses to Kamailio ahead of the reload")
		}
	}
	delay := time.Duration(cfg.reloadDelaySecs) * time.Second
	if status.TablesUpdatedAt != nil {
		if wait := delay - r.now().Sub(status.TablesUpdatedAt.Time); wait > 0 {
			return wait, nil
		}
	}
	return reloadTables(ctx, fleet, tables, status, notifier), nil
}

// tlsTable renders tls.cfg into data, with the CA bundles, and gives the table that reloads it (none with tlsOn
// false), and the addresses whose connections the reload closes (the tls-close annotation): those of the Peers whose
// profile differs from the ConfigMap's, worked out when tls.cfg changes and kept until the next change.
func (r *KamailioClusterReconciler) tlsTable(ctx context.Context, kc *sipv1alpha1.KamailioCluster, tlsOn bool, served *servedCertificate, peerSets []peerSet, cas map[string][]byte, data map[string]string, status *sipv1alpha1.KamailioClusterStatus) ([]kamailioTable, string) {
	prev := &corev1.ConfigMap{}
	// An error leaves prev empty, so nothing is closed; writeTables then fails on the same Get.
	_ = r.Get(ctx, types.NamespacedName{Namespace: kc.Namespace, Name: kamailioDispatcherName(kc)}, prev)
	tlsClose := prev.Annotations[tlsCloseAnnotation]
	if !tlsOn {
		meta.RemoveStatusCondition(&status.Conditions, conditionTLSLegacyCiphers)
		return nil, tlsClose
	}
	tt := renderTLSTables(kamailioDispatcherDir, served, peerSetPeers(peerSets), cas)
	if _, same := prev.Data[tt.reloadKey]; !same {
		changed := changedTLSPeers(tlsProfilesOf(prev.Data[tlsConfigKey], prev.Data), tt.profiles)
		tlsClose = strings.Join(tlsDestinations(peerSets, changed), ",")
	}
	closeNow := tlsClose
	for k, v := range tt.files {
		if k != tt.reloadKey {
			data[k] = v
		}
	}
	setLegacyCiphers(status, kc.Generation, tt.legacy, served)
	// After the peer htable, whose tlsp:: keys name the Peers the probes connect to with these profiles.
	return []kamailioTable{{name: tlsTableName, key: tt.reloadKey, content: tt.files[tt.reloadKey], after: peerTableKey,
		reload: func(ctx context.Context, n DispatcherNotifier) error {
			if err := n.ReloadTLS(ctx, kamailioDispatcherDir+"/"+tt.reloadKey); err != nil || closeNow == "" {
				return err
			}
			return n.CloseTLS(ctx, resolveHostPorts(ctx, strings.Split(closeNow, ",")))
		}}}, tlsClose
}

// tableHash is a table's hash in status.tables: its content's, keyed for a secret table. tls.cfg's is its reload
// copy's name, which is named for its content and every file it names.
func tableHash(t kamailioTable) string {
	if t.name == tlsTableName {
		return contentHash(t.key)
	}
	if t.secret {
		return contentHash(t.hashKey + "\n" + t.content)
	}
	return contentHash(t.content)
}

// credentialsHashAnnotation, on the fleet's ConfigMap, is the credentials' keyed hash: a change to them alone dates
// the tables too.
const credentialsHashAnnotation = "sip.instruments.com/credentials-hash"

// writeCredentials writes the fleet's credential tables to its Secret, which the pods mount beside the ConfigMap.
// It always exists once the fleet has a ConfigMap: Kamailio loads the cred htable as it starts.
func (r *KamailioClusterReconciler) writeCredentials(ctx context.Context, kc *sipv1alpha1.KamailioCluster, data map[string]string) error {
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: kamailioCredentialsName(kc), Namespace: kc.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, s, func() error {
		if s.Labels == nil {
			s.Labels = map[string]string{}
		}
		maps.Copy(s.Labels, kamailioLabels(kc))
		s.Data = map[string][]byte{}
		for k, v := range data {
			s.Data[k] = []byte(v)
		}
		return controllerutil.SetControllerReference(kc, s, r.Scheme)
	})
	return err
}

// suspendedRules are the rules whose kill switch is on in the route table the fleet's ConfigMap holds now.
func (r *KamailioClusterReconciler) suspendedRules(ctx context.Context, kc *sipv1alpha1.KamailioCluster) ([]string, error) {
	var cm corev1.ConfigMap
	if err := r.Get(ctx, types.NamespacedName{Namespace: kc.Namespace, Name: kamailioDispatcherName(kc)}, &cm); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	var out []string
	for k := range siproute.ParseHTable(cm.Data[routeTableKey]) {
		if id, ok := strings.CutSuffix(k, "::suspended"); ok && strings.HasPrefix(id, "r::") {
			out = append(out, strings.TrimPrefix(id, "r::"))
		}
	}
	return out, nil
}

// suspensionChanges are the kill switches that differ between two lists of suspended rules: on for a rule only in
// now, off for one only in was.
func suspensionChanges(was, now []string) map[string]bool {
	out := map[string]bool{}
	for _, id := range now {
		if !slices.Contains(was, id) {
			out[id] = true
		}
	}
	for _, id := range was {
		if !slices.Contains(now, id) {
			out[id] = false
		}
	}
	return out
}

// writeTables writes the fleet's tables to its ConfigMap when one changed (or the credentials, whose keyed hash it
// carries, so the reload waits for the kubelet either way), and takes destinations that left the dispatcher list out
// of every Kamailio pod at once. It returns the ConfigMap as it now is.
func (r *KamailioClusterReconciler) writeTables(ctx context.Context, kc *sipv1alpha1.KamailioCluster, fleet fleetRef, sets []dispatchSet, want map[int32][]string, data map[string]string, credHash, tlsClose string, notifier DispatcherNotifier) (*corev1.ConfigMap, error) {
	log := logf.FromContext(ctx)
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: kamailioDispatcherName(kc), Namespace: kc.Namespace}}
	if err := r.Get(ctx, client.ObjectKeyFromObject(cm), cm); err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}
	previous := cm.Data[dispatcherListKey]

	// As for a FreeswitchCluster, the ConfigMap records what changed when; the status only mirrors it.
	if !maps.Equal(cm.Data, data) || cm.Annotations[sipv1alpha1.DispatcherUpdatedAtAnnotation] == "" || cm.Annotations[credentialsHashAnnotation] != credHash || cm.Annotations[tlsCloseAnnotation] != tlsClose {
		changedAt := r.now().UTC().Format(time.RFC3339Nano)
		_, err := controllerutil.CreateOrUpdate(ctx, r.Client, cm, func() error {
			if cm.Labels == nil {
				cm.Labels = map[string]string{}
			}
			maps.Copy(cm.Labels, kamailioLabels(kc))
			if cm.Annotations == nil {
				cm.Annotations = map[string]string{}
			}
			cm.Annotations[sipv1alpha1.DispatcherHashAnnotation] = contentHash(data[dispatcherListKey])
			cm.Annotations[sipv1alpha1.DispatcherUpdatedAtAnnotation] = changedAt
			cm.Annotations[credentialsHashAnnotation] = credHash
			if tlsClose != "" {
				cm.Annotations[tlsCloseAnnotation] = tlsClose
			} else {
				delete(cm.Annotations, tlsCloseAnnotation)
			}
			cm.Data = data
			return controllerutil.SetControllerReference(kc, cm, r.Scheme)
		})
		if err != nil {
			return nil, err
		}
		log.Info("Kamailio tables updated", "sets", len(sets), "sources", strings.Count(data[addressTableKey], "\n")-1)
		if previous != data[dispatcherListKey] {
			dispatcherListUpdates.WithLabelValues(fleet.labels()...).Inc()
		}
		if notifier != nil {
			for _, s := range sets {
				for _, uri := range removedURIs(parseDispatcherURIs(previous, s.setID), want[s.setID]) {
					err := notifier.SetInactive(ctx, s.setID, uri)
					recordSetInactive(fleet, err)
					if err != nil {
						// Kamailio's probing and the paused node's 503s still protect calls; keep going.
						log.Error(err, "could not mark destination inactive", "set", s.setID, "uri", uri)
					}
				}
			}
		}
	}
	return cm, nil
}

// reloadTables has every pod reload each table whose reloaded hash is behind, recording those that did, and returns
// how long to wait before retrying the rest, or zero.
func reloadTables(ctx context.Context, fleet fleetRef, tables []kamailioTable, status *sipv1alpha1.KamailioClusterStatus, notifier DispatcherNotifier) time.Duration {
	log := logf.FromContext(ctx)
	var again time.Duration
	for i, t := range tables {
		st := &status.Tables[i]
		if st.ReloadedHash == st.Hash {
			continue
		}
		if j := slices.IndexFunc(status.Tables, func(o sipv1alpha1.KamailioTable) bool { return o.Name == t.after }); j >= 0 && status.Tables[j].ReloadedHash != status.Tables[j].Hash {
			again = minPositive(again, 10*time.Second)
			continue
		}
		err := t.reload(ctx, notifier)
		recordReload(fleet, err)
		switch {
		case err == nil:
			st.ReloadedHash = st.Hash
		case onlyListNotLoaded(err):
			log.Info("a Kamailio pod has not loaded a new table yet; will reload again", "table", t.name, "detail", err.Error())
			again = minPositive(again, 10*time.Second)
		default:
			log.Error(err, "could not reload a Kamailio table; will retry", "table", t.name)
			again = minPositive(again, 30*time.Second)
		}
	}
	recordPendingReload(fleet, slices.ContainsFunc(status.Tables, func(t sipv1alpha1.KamailioTable) bool { return t.ReloadedHash != t.Hash }))
	return again
}

// newlyActive reports whether a pod is active now that wasn't in the members the status last recorded.
func newlyActive(before []sipv1alpha1.KamailioMember, pods []corev1.Pod) bool {
	was := map[string]bool{}
	for _, m := range before {
		if m.State == sipv1alpha1.MemberActive {
			was[m.Pod] = true
		}
	}
	for i := range pods {
		if memberState(&pods[i]) == sipv1alpha1.MemberActive && !was[pods[i].Name] {
			return true
		}
	}
	return false
}

// podNotifier makes each JSON-RPC call on every ready Kamailio pod, at its own address, with the token. A pod
// that isn't ready yet is left out; syncTables reloads it once it is.
func (r *KamailioClusterReconciler) podNotifier(kc *sipv1alpha1.KamailioCluster, cfg kamailioSettings, token string, pods []corev1.Pod) DispatcherNotifier {
	if r.NewNotifier == nil {
		return nil
	}
	f := &fanoutNotifier{service: "KamailioCluster " + kc.Name}
	for i := range pods {
		p := &pods[i]
		if p.DeletionTimestamp != nil || !podReady(p) || p.Status.PodIP == "" {
			continue
		}
		url := "http://" + net.JoinHostPort(p.Status.PodIP, strconv.Itoa(int(cfg.rpcPort))) + "/RPC"
		f.targets = append(f.targets, url)
		f.notifiers = append(f.notifiers, r.NewNotifier(url, token))
	}
	return f
}

// SetupWithManager sets up the controller with the Manager.
func (r *KamailioClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	ctx := context.Background()
	if err := indexFleetPodsByNode(ctx, mgr); err != nil {
		return err
	}
	if err := mgr.GetFieldIndexer().IndexField(ctx, &sipv1alpha1.KamailioCluster{}, dispatchClusterField, func(o client.Object) []string {
		kc := o.(*sipv1alpha1.KamailioCluster)
		names := make([]string, 0, len(kc.Spec.Dispatch))
		for _, d := range kc.Spec.Dispatch {
			names = append(names, d.FreeswitchCluster)
		}
		return names
	}); err != nil {
		return err
	}

	// The proxy fleets that dispatch to a FreeswitchCluster.
	dispatchers := func(ctx context.Context, namespace, fleet string) []reconcile.Request {
		var list sipv1alpha1.KamailioClusterList
		if err := r.List(ctx, &list, client.InNamespace(namespace), client.MatchingFields{dispatchClusterField: fleet}); err != nil {
			return nil
		}
		out := make([]reconcile.Request, 0, len(list.Items))
		for _, kc := range list.Items {
			out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: kc.Namespace, Name: kc.Name}})
		}
		return out
	}
	fleetToProxies := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
		return dispatchers(ctx, o.GetNamespace(), o.GetName())
	})
	// A FreeswitchCluster's dispatcher list is a ConfigMap it controls, carrying the list's hash.
	fleetListToProxies := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
		owner := metav1.GetControllerOf(o)
		if owner == nil || owner.Kind != "FreeswitchCluster" || o.GetAnnotations()[sipv1alpha1.DispatcherHashAnnotation] == "" {
			return nil
		}
		return dispatchers(ctx, o.GetNamespace(), owner.Name)
	})
	// The proxy fleets dispatching to a FreeswitchCluster that draws from the pool, for status.media.
	mediaPoolToProxies := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
		var fleets sipv1alpha1.FreeswitchClusterList
		if err := r.List(ctx, &fleets); err != nil {
			return nil
		}
		var out []reconcile.Request
		for _, f := range fleets.Items {
			if addressPoolName(f.Spec.ExternalAddress) == o.GetName() {
				out = append(out, dispatchers(ctx, f.Namespace, f.Name)...)
			}
		}
		return out
	})
	podToProxy := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
		name := o.GetLabels()[sipv1alpha1.KamailioClusterLabel]
		if name == "" {
			return nil
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: o.GetNamespace(), Name: name}}}
	})
	nodeToProxies := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
		var pods corev1.PodList
		if err := r.List(ctx, &pods, client.MatchingFields{podNodeNameField: o.GetName()}); err != nil {
			return nil
		}
		var out []reconcile.Request
		for _, p := range pods.Items {
			if name := p.Labels[sipv1alpha1.KamailioClusterLabel]; name != "" {
				out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: p.Namespace, Name: name}})
			}
		}
		return out
	})

	b := ctrl.NewControllerManagedBy(mgr)
	if r.ProbeEvents != nil {
		b = b.WatchesRawSource(source.Channel(r.ProbeEvents, &handler.EnqueueRequestForObject{}))
	}
	return b.
		For(&sipv1alpha1.KamailioCluster{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&corev1.Service{}).
		Owns(&discoveryv1.EndpointSlice{}).
		Owns(&corev1.ConfigMap{}).
		Owns(&corev1.Secret{}).
		Owns(&policyv1.PodDisruptionBudget{}).
		// cert-manager's Secret for the edge's certificate carries the cluster's label (its Certificate's
		// secretTemplate), so a renewal is seen at once; the operator doesn't own it.
		Watches(&corev1.Secret{}, podToProxy).
		Watches(&sipv1alpha1.FreeswitchCluster{}, fleetToProxies).
		Watches(&sipv1alpha1.Peer{}, handler.EnqueueRequestsFromMapFunc(peerToParents)).
		Watches(&sipv1alpha1.SIPRoute{}, handler.EnqueueRequestsFromMapFunc(routeToParents)).
		Watches(&corev1.ConfigMap{}, fleetListToProxies).
		Watches(&corev1.Pod{}, podToProxy).
		Watches(&corev1.Node{}, nodeToProxies).
		Watches(&sipv1alpha1.SIPAddressPool{}, fleetsUsingPool(mgr.GetClient(), func() client.ObjectList { return &sipv1alpha1.KamailioClusterList{} })).
		Watches(&sipv1alpha1.SIPAddressPool{}, mediaPoolToProxies).
		Named("kamailiocluster").
		Complete(r)
}
