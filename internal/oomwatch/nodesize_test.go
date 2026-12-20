package oomwatch

import (
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	promclient "github.com/noony/k8s-sustain/internal/prometheus"
)

// sizedNode is a node of 8 cores and 32 GiB.
func sizedNode(name string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{Capacity: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("8"),
			corev1.ResourceMemory: resource.MustParse("32Gi"),
		}},
	}
}

// A DaemonSet's kill is recorded twice: under the size of the node it
// happened on, for that size's variant, and for the identity on every node,
// which alone notifies the handler. A node that cannot be read, or a pod not
// bound to one, leaves the second record only.
func TestReconcile_DaemonSetKillIsAlsoRecordedUnderItsNodesSize(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	id := promclient.WorkloadIdentity{Namespace: "default", OwnerKind: "DaemonSet", OwnerName: "agent"}
	allNodes := Key{WorkloadIdentity: id, Container: "main"}
	cases := []struct {
		name     string
		nodeName string
		want     []Key
	}{
		{"on a node of a known size", "node-a", []Key{{WorkloadIdentity: id, Container: "main", NodeSize: "8c-32Gi"}, allNodes}},
		{"on a node the cluster no longer has", "node-gone", []Key{allNodes}},
		{"not bound to a node", "", []Key{allNodes}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pod := newPod("agent-xyz").owner("DaemonSet", "agent").container("main", "256Mi").
				statusOOM("main", now.Add(-30*time.Second), 1).build()
			pod.Spec.NodeName = tc.nodeName
			sink, handler := &stubSink{}, &stubHandler{}

			reconcile(t, clientWith(newScheme(t), pod, sizedNode("node-a")).Build(), sink, handler, pod, now)

			var got []Key
			for _, call := range sink.snapshot() {
				got = append(got, call.Key)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("recorded under %+v, want %+v", got, tc.want)
			}
			if notified := handler.snapshot(); len(notified) != 1 || notified[0].Key != allNodes {
				t.Errorf("handler notified of %+v, want the all-nodes record once", notified)
			}
		})
	}
}

// A kill of any other kind is recorded once, whatever its node.
func TestReconcile_OtherKindsAreNotRecordedPerNodeSize(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	pod := newPod("app-0").owner("StatefulSet", "app").container("main", "256Mi").
		statusOOM("main", now.Add(-30*time.Second), 1).build()
	pod.Spec.NodeName = "node-a"
	sink := &stubSink{}

	reconcile(t, clientWith(newScheme(t), pod, sizedNode("node-a")).Build(), sink, nil, pod, now)

	if calls := sink.snapshot(); len(calls) != 1 || calls[0].Key.NodeSize != "" {
		t.Errorf("sink calls = %+v, want one record with no node size", calls)
	}
}

// A record under a node size is read by BySize alone, and one without by
// ByWorkload alone: a DaemonSet's kills on each size, and its kills on every
// node, are kept apart.
func TestCache_KeepsEachNodeSizesKillsApart(t *testing.T) {
	c := NewCache(10 * time.Minute)
	now := time.Now()
	id := promclient.WorkloadIdentity{Namespace: "ns", OwnerKind: "DaemonSet", OwnerName: "agent"}
	record := func(container, size string, limit int64) {
		c.Record(Key{WorkloadIdentity: id, Container: container, NodeSize: size},
			OOMRecord{Container: container, ObservedAt: now, RestartCount: 1, TerminatedAt: now, OOMLimitBytes: limit})
	}
	record("main", "", 512)
	record("main", "8c-32Gi", 256)
	record("main", "64c-256Gi", 512)
	record("sidecar", "64c-256Gi", 64)

	all := c.ByWorkload(id)
	if len(all) != 1 || all["main"].OOMLimitBytes != 512 {
		t.Errorf("ByWorkload = %+v, want the all-nodes record of main alone", all)
	}
	got := c.BySize(id)
	if len(got) != 2 || len(got["8c-32Gi"]) != 1 || len(got["64c-256Gi"]) != 2 {
		t.Fatalf("BySize = %+v, want main under 8c-32Gi, main and sidecar under 64c-256Gi", got)
	}
	if small, large := got["8c-32Gi"]["main"].OOMLimitBytes, got["64c-256Gi"]["main"].OOMLimitBytes; small != 256 || large != 512 {
		t.Errorf("main's limit = %d on 8c-32Gi and %d on 64c-256Gi, want each size's own (256, 512)", small, large)
	}
	other := promclient.WorkloadIdentity{Namespace: "ns", OwnerKind: "DaemonSet", OwnerName: "other"}
	if empty := c.BySize(other); empty == nil || len(empty) != 0 {
		t.Errorf("BySize of an identity without kills = %v, want an empty map", empty)
	}
}
