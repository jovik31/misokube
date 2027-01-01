package cniserver

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	misokubev1 "github/misokube/pkg/api/misokube.com/v1"
	tenantfake "github/misokube/pkg/generated/clientset/versioned/fake"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github/misokube/internal/nodeipam"
	"github/misokube/internal/podnetwork"
	"github/misokube/pkg/tenantmeta"
	"github/misokube/pkg/wire"
)

func TestHandleAddUsesNamespaceBinding(t *testing.T) {
	pods := testPods("tenant-a", &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant-a-ns",
			Name:      "pod-a",
			UID:       "pod-uid-a",
		},
	})

	podNetwork := &fakePodNetwork{
		addResult: podnetwork.Result{
			IP:              netip.MustParseAddr("10.244.0.10"),
			HostVethName:    "veth1234",
			HostVethIfIndex: 42,
		},
	}

	server := newTestServer(t, pods, podNetwork)

	response := server.handleRequest(
		context.Background(),
		&wire.Request{
			Cmd:          wire.CmdADD,
			CNIVersion:   "1.1.0",
			ContainerID:  "container-a",
			NetNS:        "/var/run/netns/pod-a",
			IfName:       "eth0",
			PodNamespace: "tenant-a-ns",
			PodName:      "pod-a",
			PodUID:       "pod-uid-a",
		},
	)

	if !response.OK {
		t.Fatalf("ADD failed: %s", response.Message)
	}

	if podNetwork.addCalls != 1 {
		t.Fatalf(
			"got %d AddPod calls, want 1",
			podNetwork.addCalls,
		)
	}

	want := podnetwork.Request{
		ContainerID: "container-a",
		NetNS:       "/var/run/netns/pod-a",
		IfName:      "eth0",
		PodUID:      "pod-uid-a",
		TenantID:    "tenant-a",
	}

	if podNetwork.addReq != want {
		t.Fatalf(
			"got request %+v, want %+v",
			podNetwork.addReq,
			want,
		)
	}

	if len(response.Result) == 0 {
		t.Fatal("ADD response has no CNI result")
	}
}

func TestHandleAddRequiresRegisteredNamespaceOwner(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "workloads", Name: "client", UID: "client-uid",
		},
		Spec: corev1.PodSpec{NodeName: "node-a"},
	}
	request := &wire.Request{
		Cmd: wire.CmdADD, CNIVersion: "1.1.0", ContainerID: "container-a",
		NetNS: "/var/run/netns/client", IfName: "eth0",
		PodNamespace: pod.Namespace, PodName: pod.Name, PodUID: string(pod.UID),
	}
	for _, tc := range []struct {
		name        string
		assignment  []string
		binding     string
		unmanaged   bool
		terminating bool
		allow       bool
	}{
		{name: "both tenants assigned", assignment: []string{"blue", "red"}, binding: "blue", allow: true},
		{name: "only another tenant assigned", assignment: []string{"red"}, binding: "blue"},
		{name: "registration disagrees", assignment: []string{"blue", "red"}, binding: "red"},
		{name: "missing managed marker", assignment: []string{"blue"}, binding: "blue", unmanaged: true},
		{name: "namespace terminating", assignment: []string{"blue", "red"}, binding: "blue", terminating: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := boundNamespace(pod.Namespace, tc.binding)
			ns.Annotations = map[string]string{tenantmeta.VClusterAnnotation: "blue"}
			if tc.unmanaged {
				delete(ns.Labels, tenantmeta.NamespaceManagedLabel)
			}
			if tc.terminating {
				ns.Status.Phase = corev1.NamespaceTerminating
			}
			network := &fakePodNetwork{addResult: podnetwork.Result{IP: netip.MustParseAddr("10.244.0.10")}}
			node := nodeWithTenants(t, "node-a", tc.assignment...)
			authority := testAuthority(node, pod, ns)
			server, err := New("/tmp/misokube-test.sock", "node-a", authority, network, "1.1.0")
			if err != nil {
				t.Fatal(err)
			}
			response := server.handleRequest(t.Context(), request)
			if !tc.allow {
				if response.OK || network.addCalls != 0 {
					t.Fatalf("unexpected attachment: response=%+v calls=%d", response, network.addCalls)
				}
				return
			}
			if !response.OK || network.addCalls != 1 || network.addReq.TenantID != "blue" {
				t.Fatalf("expected one blue attachment: response=%+v calls=%d request=%+v", response, network.addCalls, network.addReq)
			}
		})
	}
}

func TestFenceDuringAttachment(t *testing.T) {
	req := &wire.Request{Cmd: wire.CmdADD, CNIVersion: "1.1.0", ContainerID: "box", NetNS: "/var/run/netns/box",
		IfName: "eth0", PodNamespace: "workloads", PodName: "client", PodUID: "uid"}
	for _, tc := range []struct {
		name   string
		failAt int
	}{
		{"fenced before reads", 1},
		{"fenced after reads", 2},
		{"fenced after ADD", 3},
		{"fenced and recovered during ADD", 3},
		{"Namespace read failed", 0},
		{"policy label missing", 0},
		{"Node replaced", 0},
		{"assignment revoked", 0},
		{"wrong worker", 0},
		{"Pod deleting", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: req.PodNamespace, Name: req.PodName, UID: "uid"},
				Spec:       corev1.PodSpec{NodeName: "node-a"},
			}
			node := nodeWithTenants(t, "node-a", "blue")
			authority := testAuthority(node)
			switch tc.name {
			case "policy label missing":
				delete(node.Labels, tenantmeta.NodePolicyReadyLabel)
			case "Node replaced":
				node.UID = "new"
			case "assignment revoked":
				authority.Tenants = tenantfake.NewSimpleClientset(&misokubev1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "blue"}}).MIsoKubeV1().Tenants()
			case "wrong worker":
				pod.Spec.NodeName = "node-b"
			case "Pod deleting":
				now := metav1.Now()
				pod.DeletionTimestamp = &now
			}
			client := fake.NewClientset(pod, boundNamespace(req.PodNamespace, "blue"), node)
			if tc.name == "Namespace read failed" {
				client.PrependReactor("get", "namespaces", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("API unavailable")
				})
			}
			authority.Core = client.CoreV1()
			checks := 0
			authority.AttachmentEpoch = func() uint64 {
				checks++
				if tc.failAt == 0 || checks < tc.failAt {
					return 1
				}
				if tc.name == "fenced and recovered during ADD" {
					return 2
				}
				return 0
			}
			network := &fakePodNetwork{addResult: podnetwork.Result{IP: netip.MustParseAddr("10.244.0.10")}}
			server, err := New("/tmp/server.sock", "node-a", authority, network, "1.1.0")
			if err != nil {
				t.Fatal(err)
			}
			resp := server.handleRequest(t.Context(), req)
			if resp.OK {
				t.Fatal("ADD succeeded")
			}
			if tc.failAt == 1 && len(client.Actions()) > 0 {
				t.Fatal("fenced request consulted API")
			}
			if tc.failAt == 3 {
				if network.addCalls != 1 || network.delCalls != 1 || network.addReq != network.delReq {
					t.Fatalf("missing rollback: %+v", network)
				}
			} else if network.addCalls != 0 || network.delCalls != 0 {
				t.Fatalf("unauthorized mutation: %+v", network)
			}
		})
	}
}

func TestLiveProbeChecksOnlyLocalProgress(t *testing.T) {
	server := &Server{}
	check := func(want bool) {
		t.Helper()
		if got := server.handleRequest(t.Context(), &wire.Request{Cmd: wire.CmdLIVE}); got.OK != want {
			t.Fatalf("LIVE returned %+v, want OK=%v", got, want)
		}
	}
	check(false) // No native policy loop registered.
	progress := true
	server.authority.Live = func() bool { return progress }
	check(true) // No API clients or attachment authority needed.
	server.authority.AttachmentEpoch = func() uint64 { return 0 }
	if server.handleRequest(t.Context(), &wire.Request{Cmd: wire.CmdSTATUS}).OK {
		t.Fatal("live but fenced worker reported ready")
	}
	check(true)
	progress = false
	check(false)
	progress = true
	check(true)
}

func TestDeleteDoesNotRequirePolicyOrAPI(t *testing.T) {
	network := &fakePodNetwork{}
	server := newTestServer(t, nil, network)
	server.authority = Authority{AttachmentEpoch: func() uint64 { return 0 }}
	if server.handleRequest(t.Context(), &wire.Request{Cmd: wire.CmdSTATUS}).OK {
		t.Fatal("reported ready while fenced")
	}
	resp := server.handleRequest(t.Context(), &wire.Request{Cmd: wire.CmdDEL, ContainerID: "box", IfName: "eth0"})
	if !resp.OK || network.delCalls != 1 {
		t.Fatalf("DEL failed: %+v", resp)
	}
}

func TestHandleAddRejectsPodUIDMismatch(t *testing.T) {
	pods := testPods(tenantmeta.DefaultTenant, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "pod-a",
			UID:       "current-uid",
		},
	})

	podNetwork := &fakePodNetwork{}
	server := newTestServer(t, pods, podNetwork)

	response := server.handleRequest(
		context.Background(),
		&wire.Request{
			Cmd:          wire.CmdADD,
			ContainerID:  "container-a",
			NetNS:        "/var/run/netns/pod-a",
			IfName:       "eth0",
			PodNamespace: "default",
			PodName:      "pod-a",
			PodUID:       "stale-uid",
		},
	)

	if response.OK {
		t.Fatal("expected ADD failure")
	}

	if podNetwork.addCalls != 0 {
		t.Fatalf(
			"got %d AddPod calls, want 0",
			podNetwork.addCalls,
		)
	}
}

func TestHandleAddRejectsPodSuppliedTenantLabel(t *testing.T) {
	pods := testPods(tenantmeta.DefaultTenant, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "pod-a",
			UID:       "pod-uid-a",
			Labels:    map[string]string{tenantmeta.PodTenantLabel: "tenant-a"},
		},
	})
	podNetwork := &fakePodNetwork{}
	server := newTestServer(t, pods, podNetwork)
	response := server.handleRequest(context.Background(), &wire.Request{
		Cmd: wire.CmdADD, CNIVersion: "1.1.0", ContainerID: "container-a",
		NetNS: "/var/run/netns/pod-a", IfName: "eth0", PodNamespace: "default",
		PodName: "pod-a", PodUID: "pod-uid-a",
	})
	if response.OK || podNetwork.addCalls != 0 {
		t.Fatalf("Pod-supplied tenant identity was accepted: response=%+v calls=%d", response, podNetwork.addCalls)
	}
}

func TestHandleAddUsesDefaultTenantForUnlabeledPod(
	t *testing.T,
) {
	pods := testPods(tenantmeta.DefaultTenant, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "pod-a",
			UID:       "pod-uid-a",
		},
	})

	podNetwork := &fakePodNetwork{
		addResult: podnetwork.Result{
			IP:              netip.MustParseAddr("10.244.0.10"),
			HostVethName:    "veth1234",
			HostVethIfIndex: 42,
		},
	}

	server := newTestServer(t, pods, podNetwork)

	response := server.handleRequest(
		context.Background(),
		&wire.Request{
			Cmd:          wire.CmdADD,
			CNIVersion:   "1.1.0",
			ContainerID:  "container-a",
			NetNS:        "/var/run/netns/pod-a",
			IfName:       "eth0",
			PodNamespace: "default",
			PodName:      "pod-a",
			PodUID:       "pod-uid-a",
		},
	)

	if !response.OK {
		t.Fatalf("ADD failed: %s", response.Message)
	}

	if podNetwork.addCalls != 1 {
		t.Fatalf(
			"got %d AddPod calls, want 1",
			podNetwork.addCalls,
		)
	}

	if podNetwork.addReq.TenantID != tenantmeta.DefaultTenant {
		t.Fatalf(
			"got tenant %q, want %q",
			podNetwork.addReq.TenantID,
			tenantmeta.DefaultTenant,
		)
	}
}

func TestHandleAddUsesDefaultTenantForKubeSystemPod(
	t *testing.T,
) {
	pods := testPods(tenantmeta.DefaultTenant, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "kube-system",
			Name:      "coredns-a",
			UID:       "coredns-uid-a",
		},
	})

	podNetwork := &fakePodNetwork{
		addResult: podnetwork.Result{
			IP:              netip.MustParseAddr("10.244.0.53"),
			HostVethName:    "vethdns",
			HostVethIfIndex: 53,
		},
	}

	server := newTestServer(t, pods, podNetwork)

	response := server.handleRequest(
		context.Background(),
		&wire.Request{
			Cmd:          wire.CmdADD,
			CNIVersion:   "1.1.0",
			ContainerID:  "container-dns",
			NetNS:        "/var/run/netns/coredns-a",
			IfName:       "eth0",
			PodNamespace: "kube-system",
			PodName:      "coredns-a",
			PodUID:       "coredns-uid-a",
		},
	)

	if !response.OK {
		t.Fatalf("ADD failed: %s", response.Message)
	}

	if podNetwork.addCalls != 1 {
		t.Fatalf(
			"got %d AddPod calls, want 1",
			podNetwork.addCalls,
		)
	}

	if podNetwork.addReq.TenantID != tenantmeta.DefaultTenant {
		t.Fatalf(
			"got tenant %q, want %q",
			podNetwork.addReq.TenantID,
			tenantmeta.DefaultTenant,
		)
	}
}

func TestHandleAddRejectsTenantNotAssignedToLocalNode(
	t *testing.T,
) {
	pods := testPods("tenant-b", &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "tenant-b-ns",
			Name:      "pod-a",
			UID:       "pod-uid-a",
		},
	})

	podNetwork := &fakePodNetwork{}

	server := newTestServer(t, pods, podNetwork)

	response := server.handleRequest(
		context.Background(),
		&wire.Request{
			Cmd:          wire.CmdADD,
			CNIVersion:   "1.1.0",
			ContainerID:  "container-a",
			NetNS:        "/var/run/netns/pod-a",
			IfName:       "eth0",
			PodNamespace: "tenant-b-ns",
			PodName:      "pod-a",
			PodUID:       "pod-uid-a",
		},
	)

	if response.OK {
		t.Fatal("expected ADD failure")
	}

	if podNetwork.addCalls != 0 {
		t.Fatalf(
			"got %d AddPod calls, want 0",
			podNetwork.addCalls,
		)
	}
}

func TestHandleDelDoesNotNeedPodMetadata(t *testing.T) {
	podNetwork := &fakePodNetwork{}
	server := newTestServer(
		t,
		nil,
		podNetwork,
	)

	response := server.handleRequest(
		context.Background(),
		&wire.Request{
			Cmd:         wire.CmdDEL,
			ContainerID: "container-a",
			IfName:      "eth0",
		},
	)

	if !response.OK {
		t.Fatalf("DEL failed: %s", response.Message)
	}

	if podNetwork.delCalls != 1 {
		t.Fatalf(
			"got %d DelPod calls, want 1",
			podNetwork.delCalls,
		)
	}

	want := podnetwork.Request{
		ContainerID: "container-a",
		IfName:      "eth0",
	}

	if podNetwork.delReq != want {
		t.Fatalf(
			"got request %+v, want %+v",
			podNetwork.delReq,
			want,
		)
	}
}

func TestHandleCheck(t *testing.T) {
	podNetwork := &fakePodNetwork{}
	server := newTestServer(
		t,
		nil,
		podNetwork,
	)

	response := server.handleRequest(
		context.Background(),
		&wire.Request{
			Cmd:         wire.CmdCHECK,
			ContainerID: "container-a",
			NetNS:       "/var/run/netns/pod-a",
			IfName:      "eth0",
		},
	)

	if !response.OK {
		t.Fatalf("CHECK failed: %s", response.Message)
	}

	if podNetwork.checkCalls != 1 {
		t.Fatalf(
			"got %d CheckPod calls, want 1",
			podNetwork.checkCalls,
		)
	}
}

func TestHandlePodNetworkError(t *testing.T) {
	podNetwork := &fakePodNetwork{
		delErr: errors.New("delete failed"),
	}

	server := newTestServer(
		t,
		nil,
		podNetwork,
	)

	response := server.handleRequest(
		context.Background(),
		&wire.Request{
			Cmd:         wire.CmdDEL,
			ContainerID: "container-a",
			IfName:      "eth0",
		},
	)

	if response.OK {
		t.Fatal("expected DEL failure")
	}
}

func newTestServer(t *testing.T, pods []runtime.Object, network podNetwork) *Server {
	t.Helper()
	auth := testAuthority(nodeWithTenants(t, "node-a", "tenant-a"), pods...)
	server, err := New("/tmp/misokube-test.sock", "node-a", auth, network, "1.1.0")
	if err != nil {
		t.Fatal(err)
	}
	return server
}

func boundNamespace(name, tenant string) *corev1.Namespace {
	labels := map[string]string{}
	if tenant != tenantmeta.DefaultTenant {
		labels[tenantmeta.NamespaceManagedLabel] = "true"
		labels[tenantmeta.NamespaceTenantLabel] = tenant
	}
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
}

func testPods(tenant string, pod *corev1.Pod) []runtime.Object {
	pod.Spec.NodeName = "node-a"
	return []runtime.Object{pod, boundNamespace(pod.Namespace, tenant)}
}

func testAuthority(node *corev1.Node, objects ...runtime.Object) Authority {
	tenant := func(name string) *misokubev1.Tenant {
		return &misokubev1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: name},
			Status: misokubev1.TenantStatus{AssignedNodes: []string{node.Name}}}
	}
	tenants := tenantfake.NewSimpleClientset(tenant("tenant-a"), tenant("tenant-b"), tenant("red"), tenant("blue"))
	return Authority{Core: fake.NewClientset(append(objects, node)...).CoreV1(),
		Tenants: tenants.MIsoKubeV1().Tenants(), NodeUID: node.UID, AttachmentEpoch: func() uint64 { return 1 }}
}

func nodeWithTenants(
	t *testing.T,
	name string,
	tenants ...string,
) *corev1.Node {
	t.Helper()

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, UID: "node-uid",
			Labels: map[string]string{tenantmeta.NodePolicyReadyLabel: "true", tenantmeta.NodeVTEPReadyLabel: "true"},
		},
	}

	for _, tenant := range tenants {
		labelKey, err := tenantmeta.NodeTenantLabel(tenant)
		if err != nil {
			t.Fatal(err)
		}

		node.Labels[labelKey] = "true"
	}

	return node
}

type fakePodNetwork struct {
	allocations []nodeipam.Allocation
	retire      func(nodeipam.Allocation, bool) error

	addReq    podnetwork.Request
	addResult podnetwork.Result
	addErr    error
	addCalls  int

	delReq   podnetwork.Request
	delErr   error
	delCalls int

	checkReq   podnetwork.Request
	checkErr   error
	checkCalls int
}

func (f *fakePodNetwork) Allocations() []nodeipam.Allocation {
	return f.allocations
}

func (f *fakePodNetwork) RetireOrphan(_ context.Context, a nodeipam.Allocation, sandboxGone bool) error {
	return f.retire(a, sandboxGone)
}

func (f *fakePodNetwork) AddPod(
	_ context.Context,
	req podnetwork.Request,
) (podnetwork.Result, error) {
	f.addCalls++
	f.addReq = req

	return f.addResult, f.addErr
}

func (f *fakePodNetwork) DelPod(
	_ context.Context,
	req podnetwork.Request,
) error {
	f.delCalls++
	f.delReq = req

	return f.delErr
}

func (f *fakePodNetwork) CheckPod(
	_ context.Context,
	req podnetwork.Request,
) error {
	f.checkCalls++
	f.checkReq = req

	return f.checkErr
}
