package k8s

import (
	"context"
	"errors"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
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
	https, kubelet := "https", "kubelet"
	ready := true
	slices := []discoveryv1.EndpointSlice{{
		Ports: []discoveryv1.EndpointPort{{Name: &kubelet}},
		Endpoints: []discoveryv1.Endpoint{{
			Addresses: []string{"10.244.0.2"}, Conditions: discoveryv1.EndpointConditions{Ready: &ready},
		}},
	}}
	if hasReadyVClusterEndpoint(slices) {
		t.Fatal("accepted the kubelet proxy as a ready HTTPS backend")
	}
	slices[0].Ports[0].Name = &https
	ready = false
	if hasReadyVClusterEndpoint(slices) {
		t.Fatal("accepted an unready HTTPS backend")
	}
	ready = true
	if !hasReadyVClusterEndpoint(slices) {
		t.Fatal("did not recognize the ready HTTPS backend")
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
