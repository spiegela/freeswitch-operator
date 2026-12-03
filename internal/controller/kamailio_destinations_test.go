package controller

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
)

func TestAssignPeerSets(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	peer := func(name string, age int, recorded int32, dests int) *sipv1alpha1.Peer {
		p := &sipv1alpha1.Peer{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.NewTime(t0.Add(time.Duration(age) * time.Minute))}}
		for range dests {
			p.Spec.Destinations = append(p.Spec.Destinations, sipv1alpha1.PeerDestination{URI: "sip:" + name + ".example"})
		}
		if recorded != 0 {
			p.Status.Parents = []sipv1alpha1.PeerParentStatus{{ParentRef: sipv1alpha1.PeerParentRef{Name: "edge"}, SetID: ptr.To(recorded)}}
		}
		return p
	}
	got := assignPeerSets([]*sipv1alpha1.Peer{
		peer("new", 5, 0, 1),
		peer("keeps", 3, 101, 1),
		peer("clash", 4, 101, 1),    // a newer Peer whose status names a set an older one holds
		peer("none", 1, 0, 0),       // no destinations: no set
		peer("conflicted", 0, 0, 1), // not accepted: no set
		peer("old", 2, 0, 2),
		peer("too-low", 6, 7, 1), // a recorded ID below 100 is never kept
	}, "edge", map[string]string{"conflicted": "overlaps"})
	want := map[string]int32{"old": 100, "keeps": 101, "clash": 102, "new": 103, "too-low": 104}
	if len(got) != len(want) {
		t.Fatalf("got %d sets, want %d: %+v", len(got), len(want), got)
	}
	for i, s := range got {
		if want[s.peer.Name] != s.setID {
			t.Errorf("%s: set %d, want %d", s.peer.Name, s.setID, want[s.peer.Name])
		}
		if i > 0 && got[i-1].setID >= s.setID {
			t.Errorf("sets not in order: %+v", got)
		}
	}
}

func TestDestinationsUp(t *testing.T) {
	s := peerSet{setID: 100, peer: &sipv1alpha1.Peer{Spec: sipv1alpha1.PeerSpec{Destinations: []sipv1alpha1.PeerDestination{
		{URI: "sip:a"}, {URI: "sip:b"}, {URI: "sip:c"},
	}}}}
	on := func(flags ...string) map[int32][]dispatcherTarget {
		return map[int32][]dispatcherTarget{100: {{URI: "sip:a", Flags: flags[0]}, {URI: "sip:b", Flags: flags[1]}, {URI: "sip:c", Flags: flags[2]}}}
	}
	for _, tc := range []struct {
		name  string
		views []map[int32][]dispatcherTarget
		up    int
		ok    bool
	}{
		{"no pod holds the set", []map[int32][]dispatcherTarget{{1: nil}}, 3, false},
		{"all up, trying counts as up", []map[int32][]dispatcherTarget{on("AP", "TP", "AX")}, 3, true},
		{"inactive and disabled are down", []map[int32][]dispatcherTarget{on("IP", "DX", "AP")}, 1, true},
		{"down on one active pod is down", []map[int32][]dispatcherTarget{on("AP", "AP", "AP"), on("AP", "IP", "AP")}, 2, true},
		{"a pod without the set yet doesn't count", []map[int32][]dispatcherTarget{{}, on("AP", "AP", "IP")}, 2, true},
	} {
		up, total, ok := destinationsUp(s, tc.views)
		if up != tc.up || total != 3 || ok != tc.ok {
			t.Errorf("%s: got %d/%d ok=%v, want %d/3 ok=%v", tc.name, up, total, ok, tc.up, tc.ok)
		}
	}
}
