package cniserver

import (
	"encoding/json"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github/misokube/internal/nodeipam"
	"github/misokube/internal/podnetwork"
	"github/misokube/pkg/wire"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

const gcConfig = `{"cniVersion":"1.1.0","name":"tenantcni","type":"tenantcni","cni.dev/valid-attachments":`

func TestGCAttachmentEvidence(t *testing.T) {
	const entry = `{"containerID":"sandbox","ifname":"eth0"}`
	for _, input := range []string{
		"", `{}`, `{"cniVersion":"1.1.0","name":"tenantcni","type":"tenantcni"}`,
		strings.Replace(gcConfig, "1.1.0", "0.4.0", 1) + "[]}",
		strings.Replace(gcConfig, "tenantcni", "another", 1) + "[]}",
		gcConfig + "null}", gcConfig + `[null]}`, gcConfig + `[{}]}`,
		gcConfig + `[{"containerID":"foo","ifName":"eth0"}]}`,
		gcConfig + `[{"containerID":"foo","ifname":"a/b"}]}`,
		gcConfig + `[{"containerID":"foo","ifname":"eth0","ifname":"eth1"}]}`,
		gcConfig + `[{"containerID":"foo","ifname":""}]}`,
		gcConfig + `[` + entry + `,` + entry + `]}`,
		gcConfig + `[],"cni.dev/valid-attachments":[]}`,
		gcConfig + `[],"cni.dev/attachments":[` + entry + `]}`,
		gcConfig + `[],"cni.dev/attachments":null}`,
	} {
		if _, err := validAttachments([]byte(input)); err == nil {
			t.Errorf("accepted ambiguous GC: %s", input)
		}
	}
	in := gcConfig + `[` + entry + `],"cni.dev/attachments":[` + entry + `]}`
	valid, err := validAttachments([]byte(in))
	if err != nil || len(valid) != 1 || !valid[nodeipam.Owner{ContainerID: "sandbox", IfName: "eth0"}] {
		t.Fatalf("valid libcni input returned %v, %v", valid, err)
	}
}

func orphan() nodeipam.Allocation {
	return nodeipam.Allocation{Owner: nodeipam.Owner{ContainerID: "missing", IfName: "eth0"},
		IP: netip.MustParseAddr("10.244.0.5"), PodUID: "gone", TenantID: "blue"}
}

func daemonPod() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "daemon", Namespace: "default", UID: "daemon"},
		Spec:       corev1.PodSpec{NodeName: "node-a", HostNetwork: true},
	}
}

func gcRequest() *wire.Request {
	return &wire.Request{Cmd: wire.CmdGC, GCInput: json.RawMessage(gcConfig + "[]}")}
}

func ownerReport(t *testing.T, s *Server) wire.OrphanReport {
	t.Helper()
	r := s.handleRequest(t.Context(), &wire.Request{Cmd: wire.CmdListOrphans})
	var report wire.OrphanReport
	if !r.OK || json.Unmarshal(r.Result, &report) != nil || report.Owners == nil {
		t.Fatalf("invalid owner report: %+v", r)
	}
	return report
}

func TestGCPreservesRuntimeOrKubernetesOwner(t *testing.T) {
	a := orphan()
	active := a
	active.PodUID = "active"
	active.IP = netip.MustParseAddr("10.244.0.7")
	active.Owner.ContainerID = "live"
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "active", Namespace: "ns", Name: "client"}, Spec: corev1.PodSpec{NodeName: "node-a"}}
	network := &fakePodNetwork{allocations: []nodeipam.Allocation{a, active}}
	calls := 0
	network.retire = func(got nodeipam.Allocation, sandboxGone bool) error {
		calls++
		if got != a || sandboxGone {
			t.Fatalf("unexpected retirement: %+v sandboxGone=%t", got, sandboxGone)
		}
		network.allocations = []nodeipam.Allocation{active}
		return nil
	}
	s := newTestServer(t, []runtime.Object{daemonPod(), pod}, network)
	req := gcRequest()
	if r := s.handleRequest(t.Context(), req); r.OK || calls != 0 {
		t.Fatalf("incomplete GC modified owners: %+v", r)
	}
	req.GCInput = []byte(gcConfig + `[{"containerID":"live","ifname":"eth0"},{"containerID":"missing","ifname":"eth0"}]}`)
	if r := s.handleRequest(t.Context(), req); !r.OK || calls != 0 {
		t.Fatalf("failed to protect valid attachment without Pod: %+v", r)
	}
	req.GCInput = []byte(gcConfig + `[{"containerID":"live","ifname":"eth0"}]}`)
	for range 2 {
		if r := s.handleRequest(t.Context(), req); !r.OK || r.Code != wire.GCComplete || calls != 1 {
			t.Fatalf("lost DEL retirement failed or repeated: %+v calls=%d", r, calls)
		}
	}
}

func TestGCReportsFailureAndContinues(t *testing.T) {
	first := orphan()
	second := first
	second.Owner.ContainerID = "other"
	second.IP = netip.MustParseAddr("10.244.0.8")
	calls := 0
	network := &fakePodNetwork{allocations: []nodeipam.Allocation{first, second},
		retire: func(a nodeipam.Allocation, _ bool) error {
			calls++
			if a == first {
				return errors.New("purge failed")
			}
			return nil
		},
	}
	s := newTestServer(t, []runtime.Object{daemonPod()}, network)
	if r := s.handleRequest(t.Context(), gcRequest()); r.OK || !strings.Contains(r.Message, "purge failed") || calls != 2 {
		t.Fatalf("GC result %+v, calls=%d", r, calls)
	}
}

func TestGCKeepsUnrecognizedLegacyOwner(t *testing.T) {
	a := orphan()
	a.Owner.ContainerID = "legacy/invalid"
	s := newTestServer(t, []runtime.Object{daemonPod()}, &fakePodNetwork{allocations: []nodeipam.Allocation{a}})
	if r := s.handleRequest(t.Context(), gcRequest()); r.OK || !strings.Contains(r.Message, "unrecognized owner") {
		t.Fatalf("malformed persisted owner accepted: %+v", r)
	}
}

func TestRecoveryRequiresCompletePodRead(t *testing.T) {
	a := orphan()
	for _, name := range []string{"API error", "empty", "continuation", "remaining", "wrong node", "terminating", "IP conflict"} {
		t.Run(name, func(t *testing.T) {
			s := newTestServer(t, nil, &fakePodNetwork{allocations: []nodeipam.Allocation{a}})
			client := fake.NewClientset(nodeWithTenants(t, "node-a"))
			client.PrependReactor("list", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
				pods := &corev1.PodList{Items: []corev1.Pod{*daemonPod()}}
				switch name {
				case "API error":
					return true, nil, errors.New("API unavailable")
				case "empty":
					pods.Items = nil
				case "continuation":
					pods.Continue = "next"
				case "remaining":
					n := int64(1)
					pods.RemainingItemCount = &n
				case "wrong node":
					pods.Items[0].Spec.NodeName = "another"
				case "terminating":
					now := metav1.Now()
					pods.Items[0].UID = "gone"
					pods.Items[0].DeletionTimestamp = &now
				case "IP conflict":
					pods.Items[0].Status.PodIPs = []corev1.PodIP{{IP: a.IP.String()}}
				}
				return true, pods, nil
			})
			s.authority.Core = client.CoreV1()
			if r := s.handleRequest(t.Context(), gcRequest()); r.OK {
				t.Fatalf("accepted unsafe GC: %+v", r)
			}
			if name == "API error" {
				report := ownerReport(t, s)
				if report.Warning == "" || len(report.Owners) != 1 {
					t.Fatalf("no quarantine report: %+v", report)
				}
			}
		})
	}
}

func TestOperatorRecoveryMatchesAllocationAndSandboxInventory(t *testing.T) {
	a := orphan()
	a.AllocatedAt = time.Now().UTC().Add(-time.Hour)
	calls := 0
	n := &fakePodNetwork{allocations: []nodeipam.Allocation{a}, retire: func(got nodeipam.Allocation, sandboxGone bool) error {
		if got != a || !sandboxGone {
			t.Fatal("incorrect operator recovery")
		}
		calls++
		return nil
	}}
	s := newTestServer(t, []runtime.Object{daemonPod()}, n)
	report := ownerReport(t, s)
	if report.Warning != "" || len(report.Owners) != 1 || report.Owners[0].AgeSeconds == nil || *report.Owners[0].AgeSeconds < 3600 {
		t.Fatalf("bad owner age: %+v", report)
	}
	o := report.Owners[0]
	local := wire.Sandbox{ID: "local", PodUID: "daemon"}
	req := &wire.Request{Cmd: wire.CmdRecoverOrphan, Orphan: &o}
	for _, inventory := range [][]wire.Sandbox{
		nil, {{}}, {local, local}, {{ID: "foreign", PodUID: "remote"}},
		{local, {ID: o.ContainerID, PodUID: "different"}}, {local, {ID: "another", PodUID: o.PodUID}},
	} {
		req.Sandboxes = inventory
		if r := s.handleRequest(t.Context(), req); r.OK || calls != 0 {
			t.Fatalf("accepted ambiguous sandbox evidence %+v", inventory)
		}
	}
	req.Sandboxes = []wire.Sandbox{local}
	n.allocations[0].AllocatedAt = time.Now().UTC()
	if r := s.handleRequest(t.Context(), req); r.OK || calls != 0 {
		t.Fatalf("retired changed generation: %+v", r)
	}
	n.allocations[0] = a
	if r := s.handleRequest(t.Context(), req); !r.OK || calls != 1 {
		t.Fatalf("operator retirement failed: %+v", r)
	}
	n.allocations[0] = orphan()
	if legacy := ownerReport(t, s).Owners[0]; legacy.AgeSeconds != nil {
		t.Fatalf("invented legacy age: %+v", legacy)
	}
}

func TestGCExcludesConcurrentADD(t *testing.T) {
	network := &fakePodNetwork{addResult: podnetwork.Result{IP: netip.MustParseAddr("10.244.0.2")}}
	s := newTestServer(t, nil, network)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "client", Namespace: "default", UID: "uid"}, Spec: corev1.PodSpec{NodeName: "node-a"}}
	client := fake.NewClientset(pod, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}})
	started := make(chan struct{})
	resume := make(chan struct{})
	client.PrependReactor("get", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		close(started)
		<-resume
		return false, nil, nil
	})
	s.authority.Core = client.CoreV1()
	result := make(chan *wire.Response, 1)
	go func() {
		result <- s.handleRequest(t.Context(), &wire.Request{Cmd: wire.CmdADD, ContainerID: "client", NetNS: "/test", IfName: "eth0",
			PodName: pod.Name, PodNamespace: pod.Namespace, PodUID: "uid"})
	}()
	<-started
	response := s.handleRequest(t.Context(), gcRequest())
	close(resume)
	if response.OK || !strings.Contains(response.Message, "retry") {
		t.Fatalf("GC overlapped ADD: %+v", response)
	}
	if r := <-result; !r.OK || network.addCalls != 1 {
		t.Fatalf("ADD failed: %+v", r)
	}
}
