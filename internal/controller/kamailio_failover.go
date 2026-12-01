package controller

import (
	"context"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
)

// syncHealth decides each Kamailio pod's health from the same signals as a FreeSWITCH member's (the node, the pod's
// readiness, and the prober, here of the JSON-RPC port), records it in the status, and fails over at most one pod:
// fences its node, so its pool moves the address (to a standby, if there is one), and deletes it at once. It returns
// how soon to look again for health's sake, or zero, and a failover that failed, after filling in the status.
func (r *KamailioClusterReconciler) syncHealth(ctx context.Context, kc *sipv1alpha1.KamailioCluster, fleet fleetRef, cfg kamailioSettings, pods []corev1.Pod, nodes map[string]*corev1.Node, status *sipv1alpha1.KamailioClusterStatus) (time.Duration, error) {
	now := r.now()
	if err := markFirstReady(ctx, r.Client, pods, now); err != nil {
		return 0, err
	}
	verdicts := evaluateHealth(healthInput{
		pods: pods, nodes: nodes, sip: r.Probes, probeSignal: sipv1alpha1.SignalRPCUnreachable,
		leases: r.NodeLeases, cfg: cfg.failover, now: now,
	})
	completeKamailioFailover(cfg.replicas, pods, status.LastFailover, now)

	decision := decideFailover(verdicts, cfg.failover.mode, status.LastFailover)
	recheck := r.carryOutFailover(ctx, kc, fleet, &decision, status, now)

	byPod := map[string]*verdict{}
	for i := range verdicts {
		byPod[verdicts[i].pod.Name] = &verdicts[i]
	}
	var suspect, failed []string
	for i := range status.Members {
		m := &status.Members[i]
		v := byPod[m.Pod]
		if v == nil {
			continue
		}
		h := v.health
		if decision.target != nil && decision.target.Name == m.Pod {
			h.Message = "failing over: " + string(decision.trigger)
			if decision.err != nil {
				h.Message = "failover failed, retrying: " + truncate(decision.err.Error(), 512)
			}
		} else if why, ok := decision.held[m.Pod]; ok {
			h.Message = "Failed, not failed over: " + why
		}
		m.Health = &h
		switch h.State {
		case sipv1alpha1.HealthSuspect:
			suspect = append(suspect, m.Pod)
		case sipv1alpha1.HealthFailed:
			failed = append(failed, m.Pod)
		}
		recheck = minPositive(recheck, v.recheck)
	}
	inProgress := failoverInProgress(status.LastFailover)
	meta.SetStatusCondition(&status.Conditions, membersHealthyCondition(kc.Generation, suspect, failed, status.LastFailover))
	recordHealth(fleet, verdicts, decision.held, inProgress)
	if len(suspect) > 0 || len(failed) > 0 || inProgress || decision.target != nil {
		recheck = minPositive(recheck, healthRecheck)
	}
	return recheck, decision.err
}

// carryOutFailover records the decision's failover, then fences the pod's node and deletes the pod at once. Kamailio
// holds no calls, so nothing is kept. It returns how soon to look again, or zero; an error goes in the decision.
func (r *KamailioClusterReconciler) carryOutFailover(ctx context.Context, kc *sipv1alpha1.KamailioCluster, fleet fleetRef, d *failoverDecision, status *sipv1alpha1.KamailioClusterStatus, now time.Time) time.Duration {
	t := d.target
	if t == nil {
		return 0
	}
	if !d.resume {
		// Recorded first, and only over the copy of the fleet the decision was made from, so a failover is never
		// started twice.
		rec := &sipv1alpha1.FailoverRecord{
			Pod: t.Name, PodUID: string(t.UID), Node: t.Spec.NodeName, Trigger: d.trigger,
			Reason: truncate(d.reason, 1024), StartedAt: metav1.NewTime(now),
			SignalsSince: optionalTime(d.signalsSince), FailedAt: optionalTime(d.failedAt),
		}
		base := kc.DeepCopy()
		kc.Status.LastFailover = rec.DeepCopy()
		switch err := r.Status().Patch(ctx, kc, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); {
		case apierrors.IsConflict(err):
			kc.Status.LastFailover = base.Status.LastFailover
			d.target = nil
			return time.Second
		case err != nil:
			kc.Status.LastFailover = base.Status.LastFailover
			recordFailover(fleet, d.trigger, err)
			d.err = fmt.Errorf("recording the failover of %s: %w", t.Name, err)
			return 0
		}
		status.LastFailover = rec.DeepCopy()
	}
	if t.Spec.NodeName != "" {
		by := fmt.Sprintf("%s failover of KamailioCluster %s/%s pod %s at %s: %s",
			d.trigger, kc.Namespace, kc.Name, t.Name, now.UTC().Format(time.RFC3339), d.reason)
		if err := fenceNode(ctx, r.apiReader(), r.Client, t.Spec.NodeName, truncate(by, 1024)); err != nil {
			recordFailover(fleet, d.trigger, err)
			d.err = fmt.Errorf("fencing node %s: %w", t.Spec.NodeName, err)
			return 0
		}
	}
	deleted, err := deleteAtOnce(ctx, r.Client, t)
	if err != nil {
		recordFailover(fleet, d.trigger, err)
		d.err = fmt.Errorf("deleting pod %s: %w", t.Name, err)
		return 0
	}
	if deleted && status.LastFailover != nil && status.LastFailover.PodDeletedAt == nil {
		status.LastFailover.PodDeletedAt = ptr.To(metav1.NewTime(r.now()))
	}
	logf.FromContext(ctx).Info("failed over Kamailio pod", "pod", t.Name, "node", t.Spec.NodeName,
		"trigger", d.trigger, "reason", d.reason, "resumed", d.resume, "deleted", deleted)
	if !d.resume || deleted {
		recordFailover(fleet, d.trigger, nil)
	}
	return 0
}

// completeKamailioFailover marks the latest failover done once a pod other than the failed one has become ready
// since it started: a standby that took the address over, or the replacement on a spare node. Waiting for a new pod
// of the same name, as a FreeSWITCH fleet does, would wait forever on an active and a standby: the replacement has
// no address left to take. Also done once the fleet is scaled down past the pod.
func completeKamailioFailover(replicas int32, pods []corev1.Pod, last *sipv1alpha1.FailoverRecord, now time.Time) {
	if last == nil || last.CompletedAt != nil {
		return
	}
	if ordinal(last.Pod) >= int(replicas) && !slices.ContainsFunc(pods, func(p corev1.Pod) bool { return p.Name == last.Pod }) {
		last.CompletedAt = ptr.To(metav1.NewTime(now))
		return
	}
	for i := range pods {
		p := &pods[i]
		c := podCondition(p, corev1.PodReady)
		if string(p.UID) == last.PodUID || memberState(p) != sipv1alpha1.MemberActive || c == nil ||
			c.LastTransitionTime.Before(&last.StartedAt) {
			continue
		}
		last.CompletedAt, last.ReplacementNode = ptr.To(metav1.NewTime(now)), p.Spec.NodeName
		return
	}
}

func (r *KamailioClusterReconciler) apiReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}
