package tenantcontroller

import (
	"testing"

	"github/misokube/pkg/tenantmeta"
	corev1 "k8s.io/api/core/v1"
)

func TestNodeAssignmentReconsidersVTEPAndTaintChanges(t *testing.T) {
	node := readyNode("worker")
	node.Labels = nil
	published := node.DeepCopy()
	published.Labels = map[string]string{tenantmeta.NodeVTEPReadyLabel: "true"}
	if !nodeAssignmentStateChanged(node, published) {
		t.Fatal("VTEP publication did not trigger tenant assignment")
	}
	eligible := published.DeepCopy()
	eligible.Labels[tenantmeta.NodePolicyReadyLabel] = "true"
	if !nodeAssignmentStateChanged(published, eligible) || !nodeAssignmentStateChanged(eligible, published) {
		t.Fatal("policy readiness changes did not trigger tenant assignment")
	}
	tainted := published.DeepCopy()
	tainted.Spec.Taints = []corev1.Taint{{Key: "maintenance", Effect: corev1.TaintEffectNoSchedule}}
	if !nodeAssignmentStateChanged(tainted, published) {
		t.Fatal("removal of a blocking taint did not trigger tenant assignment")
	}
}
