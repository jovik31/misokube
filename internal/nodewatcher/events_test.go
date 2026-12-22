package nodewatcher

import (
	"testing"

	"github/misokube/pkg/tenantmeta"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestRoutingChanges(t *testing.T) {
	base := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name: "worker", UID: "original", Labels: map[string]string{}, Annotations: map[string]string{},
	}}
	unrelated := base.DeepCopy()
	unrelated.ResourceVersion = "42"
	unrelated.Labels[tenantmeta.NodePolicyReadyLabel] = "true"
	unrelated.Labels["misokube.com/tenant.blue"] = "true"
	unrelated.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	if routingChanged(base, unrelated) {
		t.Fatal("condition or placement change triggered a routing pass")
	}
	for name, modify := range map[string]func(*corev1.Node){
		"replacement": func(n *corev1.Node) { n.UID = "replacement" },
		"termination": func(n *corev1.Node) { now := metav1.Now(); n.DeletionTimestamp = &now },
		"pod CIDR":    func(n *corev1.Node) { n.Spec.PodCIDR = "10.1.0.0/24" },
		"pod CIDRs":   func(n *corev1.Node) { n.Spec.PodCIDRs = []string{"10.1.0.0/24"} },
		"underlay": func(n *corev1.Node) {
			n.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "172.18.0.9"}}
		},
		"ready": func(n *corev1.Node) { n.Labels[tenantmeta.NodeVTEPReadyLabel] = "true" },
		"IP":    func(n *corev1.Node) { n.Annotations[tenantmeta.NodeVTEPIPAnnotation] = "10.1.0.1" },
		"MAC":   func(n *corev1.Node) { n.Annotations[tenantmeta.NodeVTEPMACAnnotation] = "02:00:00:00:00:01" },
	} {
		t.Run(name, func(t *testing.T) {
			node := base.DeepCopy()
			modify(node)
			if !routingChanged(base, node) || !routingChanged(node, base) {
				t.Fatal("ignored a routing input change")
			}
		})
	}
}
