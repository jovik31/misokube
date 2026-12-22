package servicepolicy

import (
	"net/netip"
	"testing"

	"github/misokube/pkg/tenantmeta"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func TestUnenrolledNamespaceDoesNotReceiveEgressOrSourceLease(t *testing.T) {
	f := newPolicyFixture()
	for _, labels := range []map[string]string{nil, {namespaceTenantLabel: "blue"}} {
		f.namespaces[0].Labels = labels
		got := compileEgress(f.tenants, f.namespaces, f.pods, f.locals[:1], vclusterWorkloads{})
		if len(got.Sources)+len(got.LegacyEgress)+len(got.HostAPI) != 0 {
			t.Fatalf("unmanaged client received egress or a source lease: %+v", got)
		}
	}
}

func TestVClusterHostAPIRequiresVerifiedSyncer(t *testing.T) {
	f := newPolicyFixture()
	namespace := f.namespaces[0]
	namespace.Annotations = map[string]string{tenantmeta.VClusterAnnotation: "blue"}
	pod := f.pods[0]
	pod.Name = "blue-template-hash"
	pod.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "blue-template", UID: "rs", Controller: ptr.To(true),
	}}
	pod.Spec.Containers = []corev1.Container{{Name: "syncer", Env: []corev1.EnvVar{
		{Name: "KUBERNETES_SERVICE_HOST", Value: "192.0.2.10"},
		{Name: "KUBERNETES_SERVICE_PORT", Value: "6443"},
	}}}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "blue", Namespace: namespace.Name, UID: "deployment"},
		Spec:       appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: pod.Spec}},
	}
	replicaSet := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Name: "blue-template", Namespace: namespace.Name, UID: "rs",
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "Deployment", Name: "blue", UID: "deployment", Controller: ptr.To(true),
			}}},
		Spec: appsv1.ReplicaSetSpec{Template: corev1.PodTemplateSpec{Spec: pod.Spec}},
	}
	workloads := indexVClusterWorkloads(policyInputs{
		deployments: []*appsv1.Deployment{deployment},
		replicaSets: []*appsv1.ReplicaSet{replicaSet},
	})
	compile := func(candidate *corev1.Pod) Policy {
		return compileEgress(f.tenants, f.namespaces, []*corev1.Pod{candidate, f.pods[1]}, f.locals, workloads)
	}
	out := compile(pod)
	if len(out.HostAPI) != 1 || out.HostAPI[0].Destination != netip.MustParseAddrPort("192.0.2.10:6443") ||
		out.HostAPI[0].Source.IfIndex != f.locals[0].IfIndex {
		t.Fatalf("verified syncer did not receive its exact API tuple: %+v", out)
	}
	if len(out.LegacyEgress) != 1 || out.LegacyEgress[0].IfIndex != f.locals[1].IfIndex {
		t.Fatalf("legacy egress includes the vCluster source or lost the legacy Pod: %+v", out)
	}

	for _, test := range []struct {
		name string
		edit func(*corev1.Pod)
	}{
		{"synced workload", func(pod *corev1.Pod) { pod.Labels = map[string]string{"vcluster.loft.sh/managed-by": "blue"} }},
		{"invalid controller UID", func(pod *corev1.Pod) { pod.OwnerReferences[0].UID = "other" }},
		{"different endpoint", func(pod *corev1.Pod) { pod.Spec.Containers[0].Env[0].Value = "192.0.2.20" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidate := pod.DeepCopy()
			test.edit(candidate)
			if out := compile(candidate); len(out.HostAPI) != 0 {
				t.Fatalf("unverified workload received host connectivity: %+v", out)
			}
		})
	}
	delete(namespace.Labels, namespaceTenantLabel)
	if out := compile(pod); len(out.HostAPI) != 0 || len(out.LegacyEgress) != 1 {
		t.Fatalf("broken registration opened egress or kept host API access: %+v", out)
	}
}
