package k8s

import (
	"context"
	"errors"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
)

func TestCheckVClusterReleaseVersion(t *testing.T) {
	cases := []struct {
		name, releases, next string
		conflict             bool
	}{
		{"fresh install", `[]`, "0.37.8", false},
		{"same revision", `[{"name":"blue","chart":"vcluster-0.37.8"}]`, "0.37.8", false},
		{"patch upgrade", `[{"name":"blue","chart":"vcluster-0.37.2"}]`, "0.37.8", false},
		{"minor upgrade", `[{"name":"blue","chart":"vcluster-0.36.0"}]`, "0.37.8", false},
		{"patch downgrade", `[{"name":"blue","chart":"vcluster-0.37.10"}]`, "0.37.8", true},
		{"downgrade after failed upgrade", `[{"name":"blue","chart":"vcluster-0.38.0","status":"failed"}]`, "0.37.8", true},
		{"skipped minor", `[{"name":"blue","chart":"vcluster-0.35.0"}]`, "0.37.8", true},
		{"fresh-only upgrade", `[{"name":"blue","chart":"vcluster-0.37.8"}]`, "0.38.0", true},
		{"fresh-only fresh install", `[]`, "0.38.0", false},
		{"unknown installed chart", `[{"name":"blue","chart":"app-0.37.8"}]`, "0.37.8", true},
		{"unknown installed version", `[{"name":"blue","chart":"vcluster-latest"}]`, "0.37.8", true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			err := checkVClusterReleaseVersion([]byte(test.releases), "blue", test.next+"\n")
			if test.conflict && !errors.Is(err, ErrVClusterUpgrade) || !test.conflict && err != nil {
				t.Fatalf("version check error = %v, want conflict = %t", err, test.conflict)
			}
		})
	}
	if err := checkVClusterReleaseVersion([]byte(`{"chart":"vcluster-0.38.0"}`), "blue", "0.37.8\n"); err == nil {
		t.Fatal("accepted an invalid Helm release list")
	}
}

func TestVClusterReadinessRequiresHTTPSBackend(t *testing.T) {
	const name, namespace = "blue", "misokube-blue"
	selector := map[string]string{"app": "vcluster", "release": name}
	statefulSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: "controller-uid", Generation: 1},
		Status: appsv1.StatefulSetStatus{
			ObservedGeneration: 1, ReadyReplicas: 1, CurrentRevision: "current", UpdateRevision: "current",
		},
	}
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: "service-uid"},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeNodePort, Selector: selector,
			Ports: []corev1.ServicePort{{
				Name: "https", Port: 443, Protocol: corev1.ProtocolTCP,
				TargetPort: intstr.FromInt32(8443), NodePort: 31202,
			}},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "blue-0", Namespace: namespace, UID: "pod-uid", Labels: selector,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "apps/v1", Kind: "StatefulSet", Name: name, UID: statefulSet.UID, Controller: ptr.To(true),
			}},
		},
		Spec: corev1.PodSpec{ServiceAccountName: "vc-blue"},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning, PodIP: "10.244.0.2",
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
	slice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name: "blue-api", Namespace: namespace,
			Labels: map[string]string{
				discoveryv1.LabelServiceName: name, discoveryv1.LabelManagedBy: "endpointslice-controller.k8s.io",
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1", Kind: "Service", Name: name, UID: service.UID, Controller: ptr.To(true),
			}},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports: []discoveryv1.EndpointPort{{
			Name: ptr.To("https"), Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(int32(8443)),
		}},
		Endpoints: []discoveryv1.Endpoint{{
			Addresses:  []string{pod.Status.PodIP},
			Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)},
			TargetRef:  &corev1.ObjectReference{Kind: "Pod", Namespace: namespace, Name: pod.Name, UID: pod.UID},
		}},
	}
	client := fake.NewSimpleClientset(statefulSet, service, pod, slice)
	target := testProvisioning(t, client)
	port, err := target.WaitVClusterReady(context.Background(), time.Second)
	if err != nil || port != 31202 {
		t.Fatalf("verified backend: port=%d, error=%v", port, err)
	}

	for _, test := range []struct {
		name   string
		change func(*discoveryv1.EndpointSlice, *corev1.Pod)
	}{
		{"wrong slice owner UID", func(s *discoveryv1.EndpointSlice, _ *corev1.Pod) { s.OwnerReferences[0].UID = "old" }},
		{"wrong slice manager", func(s *discoveryv1.EndpointSlice, _ *corev1.Pod) { delete(s.Labels, discoveryv1.LabelManagedBy) }},
		{"wrong address type", func(s *discoveryv1.EndpointSlice, _ *corev1.Pod) { s.AddressType = discoveryv1.AddressTypeIPv6 }},
		{"kubelet port name", func(s *discoveryv1.EndpointSlice, _ *corev1.Pod) { *s.Ports[0].Name = "kubelet" }},
		{"wrong HTTPS port", func(s *discoveryv1.EndpointSlice, _ *corev1.Pod) { *s.Ports[0].Port = 443 }},
		{"wrong HTTPS protocol", func(s *discoveryv1.EndpointSlice, _ *corev1.Pod) { *s.Ports[0].Protocol = corev1.ProtocolUDP }},
		{"unready endpoint", func(s *discoveryv1.EndpointSlice, _ *corev1.Pod) { *s.Endpoints[0].Conditions.Ready = false }},
		{"terminating endpoint", func(s *discoveryv1.EndpointSlice, _ *corev1.Pod) {
			s.Endpoints[0].Conditions.Terminating = ptr.To(true)
		}},
		{"wrong target address", func(s *discoveryv1.EndpointSlice, _ *corev1.Pod) { s.Endpoints[0].Addresses[0] = "10.244.0.3" }},
		{"stale Pod UID", func(s *discoveryv1.EndpointSlice, _ *corev1.Pod) { s.Endpoints[0].TargetRef.UID = "old" }},
		{"stale StatefulSet UID", func(_ *discoveryv1.EndpointSlice, p *corev1.Pod) { p.OwnerReferences[0].UID = "old" }},
		{"wrong ServiceAccount", func(_ *discoveryv1.EndpointSlice, p *corev1.Pod) { p.Spec.ServiceAccountName = "default" }},
		{"unready Pod", func(_ *discoveryv1.EndpointSlice, p *corev1.Pod) {
			p.Status.Conditions[0].Status = corev1.ConditionFalse
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			badSlice, badPod := slice.DeepCopy(), pod.DeepCopy()
			test.change(badSlice, badPod)
			client := fake.NewSimpleClientset(statefulSet, service, badPod, badSlice)
			if port, _, err := vclusterReadiness(context.Background(), client, name, namespace); err != nil || port != 0 {
				t.Fatalf("unverified backend: port=%d, error=%v", port, err)
			}
		})
	}

	badSibling := slice.DeepCopy()
	badSibling.Endpoints[0].TargetRef.UID = "old"
	if hasReadyVClusterEndpoint(service, statefulSet, []discoveryv1.EndpointSlice{*slice, *badSibling}, []corev1.Pod{*pod}) {
		t.Fatal("a valid ready endpoint masked an unverified endpoint in another slice")
	}
}

func TestVClusterNodePortUsesKubernetesAllocation(t *testing.T) {
	ctx := context.Background()
	const name, namespace = "blue", "misokube-blue"
	client := fake.NewSimpleClientset()
	if port, err := VClusterNodePort(ctx, client, name, namespace); err != nil || port != 0 {
		t.Fatalf("new release: port=%d, error=%v", port, err)
	}
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{
			{Name: "kubelet", Port: 10250, NodePort: 31201},
			{Name: "https", Port: 443, NodePort: 31202},
		}},
	}
	client = fake.NewSimpleClientset(service)
	if port, err := VClusterNodePort(ctx, client, name, namespace); err != nil || port != 31202 {
		t.Fatalf("existing release: port=%d, error=%v", port, err)
	}
	if actions := client.Actions(); len(actions) != 1 || actions[0].GetVerb() != "get" || actions[0].GetNamespace() != namespace {
		t.Fatalf("port discovery made unexpected API calls: %v", actions)
	}
}

func TestCheckVClusterStorageProtectsDeploymentBackedRelease(t *testing.T) {
	ctx := context.Background()
	name, namespace := "blue", "misokube-blue"
	meta := metav1.ObjectMeta{Name: name, Namespace: namespace}
	legacy := fake.NewSimpleClientset(&appsv1.Deployment{ObjectMeta: meta})
	if err := CheckVClusterStorage(ctx, legacy, name, namespace); err == nil {
		t.Fatal("provisioning could replace a legacy Deployment")
	}
	persistent := fake.NewSimpleClientset(&appsv1.StatefulSet{ObjectMeta: meta})
	if err := CheckVClusterStorage(ctx, persistent, name, namespace); err != nil {
		t.Fatalf("persistent release could not be updated: %v", err)
	}
	if err := CheckVClusterStorage(ctx, fake.NewSimpleClientset(), name, namespace); err != nil {
		t.Fatalf("new release could not be provisioned: %v", err)
	}
}
