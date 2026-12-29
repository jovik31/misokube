package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	apps "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestWaitForRollout(t *testing.T) {
	attempts := 0
	err := waitForRollout(t.Context(), time.Millisecond, func() error {
		attempts++
		if attempts == 1 {
			return errors.New("old replica still terminating")
		}
		return nil
	})
	if err != nil || attempts != 2 {
		t.Fatalf("got %d attempts, error %v", attempts, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err = waitForRollout(ctx, time.Millisecond, func() error {
		cancel()
		return errors.New("wrong digest")
	})
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "wrong digest") {
		t.Fatalf("lost failure on cancellation: %v", err)
	}
}

func host() *fake.Clientset {
	client := fake.NewClientset(
		&networking.ServiceCIDR{ObjectMeta: metav1.ObjectMeta{Name: "kubernetes"}, Spec: networking.ServiceCIDRSpec{CIDRs: []string{"10.96.0.0/16"}}},
		&v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "kube-proxy"}, Data: map[string]string{"config.conf": "mode: iptables\nclusterCIDR: 10.244.0.0/16"}})
	for i := range 3 {
		n := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("node-%d", i)}}
		n.Status.NodeInfo.OperatingSystem = "linux"
		n.Status.NodeInfo.Architecture = "amd64"
		n.Spec.PodCIDRs = []string{fmt.Sprintf("10.244.%d.0/24", i)}
		if i == 0 {
			n.Labels = map[string]string{"node-role.kubernetes.io/control-plane": ""}
		}
		if err := client.Tracker().Add(n); err != nil {
			panic(err)
		}
	}
	return client
}

func TestRefuseIncompatibleHostBeforeWriting(t *testing.T) {
	ctx := t.Context()
	const network = "10.244.0.0/16"
	if err := CheckHost(ctx, host(), network, "", true); err != nil {
		t.Fatal(err)
	}
	for label, fn := range map[string]func(*v1.Node){
		"existing CNI": func(n *v1.Node) {
			n.Status.Conditions = []v1.NodeCondition{{Type: v1.NodeReady, Status: v1.ConditionTrue}}
		},
		"dual stack":          func(n *v1.Node) { n.Spec.PodCIDRs = append(n.Spec.PodCIDRs, "fd00::/64") },
		"CIDR overlap":        func(n *v1.Node) { n.Spec.PodCIDRs = []string{"10.244.0.0/24"} },
		"outside Pod network": func(n *v1.Node) { n.Spec.PodCIDRs = []string{"10.245.0.0/24"} },
		"architecture":        func(n *v1.Node) { n.Status.NodeInfo.Architecture = "arm64" },
	} {
		t.Run(label, func(t *testing.T) {
			c := host()
			nodes := c.CoreV1().Nodes()
			node, err := nodes.Get(ctx, "node-2", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			fn(node)
			if _, err = nodes.Update(ctx, node, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			c.ClearActions()
			if err = Run(ctx, c, "install", network, "", nil); err == nil {
				t.Fatal("incompatible host passed")
			}
			for _, action := range c.Actions() {
				if action.GetVerb() != "get" && action.GetVerb() != "list" {
					t.Fatalf("unexpected write: %s", action.GetVerb())
				}
			}
			if label == "existing CNI" {
				if err = CheckHost(ctx, c, network, "", false); err != nil {
					t.Fatal("upgrade should allow existing MisoKube networking", err)
				}
			}
		})
	}
}

func TestProxyAndServiceCIDR(t *testing.T) {
	ctx := t.Context()
	client := host()
	maps := client.CoreV1().ConfigMaps("kube-system")
	cfg, err := maps.Get(ctx, "kube-proxy", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		config, expected string
		allow            bool
	}{
		{"mode: iptables", "", true},
		{"mode: nftables", "", true},
		{"mode: iptables", "auto", true},
		{"mode: nftables", "auto", true},
		{"mode: \"\"", "auto", true},
		{"mode: \"\"", "iptables", true},
		{"clusterCIDR: 10.244.0.0/16", "iptables", true},
		{"clusterCIDR: 10.244.0.0/16", "nftables", false},
		{"mode: nftables\nclusterCIDR: 10.244.0.0/16", "nftables", true},
		{"mode: ipvs", "", false},
		{"mode: ipvs", "ipvs", false},
		{"mode: ipvs", "auto", false},
		{"mode: auto", "auto", false},
		{"mode: [nftables]", "auto", false},
		{"mode: nftables\nmode: iptables", "auto", false},
		{"mode: nftables", "invalid", false},
		{"{}", "auto", false},
		{"mode: nftables", "iptables", false},
		{"mode: iptables", "nftables", false},
		{"mode: \"\"", "nftables", false},
		{"mode: nftables\nmode: iptables", "iptables", false},
		{"clusterCIDR: 192.168.0.0/16", "", false},
		{"mode: nftables\nclusterCIDR: 192.168.0.0/16", "nftables", false},
		{"", "", false},
	} {
		cfg.Data["config.conf"] = tt.config
		if _, err = maps.Update(ctx, cfg, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		for _, fresh := range []bool{true, false} {
			err = CheckHost(ctx, client, "10.244.0.0/16", tt.expected, fresh)
			if (err == nil) != tt.allow {
				t.Errorf("config %q, expected mode %q, fresh=%t, want allow=%t, got error %v", tt.config, tt.expected, fresh, tt.allow, err)
			}
		}
	}
	if CheckHost(ctx, host(), "10.0.0.0/8", "", true) == nil {
		t.Fatal("accepted overlapping Service network")
	}
}

func TestProxyMismatchStopsEveryChartAction(t *testing.T) {
	for _, action := range []string{"install", "upgrade", "test"} {
		client := host()
		err := Run(t.Context(), client, action, "10.244.0.0/16", "nftables", nil)
		if err == nil || !strings.Contains(err.Error(), "expected kube-proxy mode nftables") {
			t.Errorf("%s skipped proxy check: %v", action, err)
		}
		for _, call := range client.Actions() {
			if call.GetVerb() != "get" && call.GetVerb() != "list" {
				t.Fatalf("%s wrote to the cluster before verifying the proxy: %s", action, call.GetVerb())
			}
		}
	}
}

func TestProxyFreeHostRequiresExplicitModeAndNoProxy(t *testing.T) {
	ctx := t.Context()
	const cidr = "10.244.0.0/16"
	client := host()
	if err := client.CoreV1().ConfigMaps("kube-system").Delete(ctx, "kube-proxy", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"auto", "iptables", "nftables"} {
		if err := CheckHost(ctx, client, cidr, mode, true); err == nil {
			t.Errorf("%s unexpectedly allowed an absent kube-proxy", mode)
		}
	}
	if err := CheckHost(ctx, client, cidr, "none", true); err != nil {
		t.Fatal(err)
	}
	metadata := metav1.ObjectMeta{Name: "kube-proxy", Namespace: "kube-system"}
	for _, conflict := range []runtime.Object{
		&apps.DaemonSet{ObjectMeta: metadata},
		&v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "old-proxy", Namespace: "kube-system", Labels: map[string]string{"k8s-app": "kube-proxy"}}},
	} {
		c := host()
		if err := c.Tracker().Add(conflict); err != nil {
			t.Fatal(err)
		}
		for _, action := range []string{"install", "upgrade", "test"} {
			err := Run(ctx, c, action, cidr, "none", nil)
			if err == nil || !strings.Contains(err.Error(), "conflicts") {
				t.Errorf("%s accepted %T: %v", action, conflict, err)
			}
		}
	}
	for _, resource := range []string{"daemonsets", "pods"} {
		c := host()
		denied := errors.New("permission denied")
		c.PrependReactor("*", resource, func(ktesting.Action) (bool, runtime.Object, error) {
			return true, nil, denied
		})
		if err := CheckHost(ctx, c, cidr, "none", true); !errors.Is(err, denied) {
			t.Errorf("expected a %s read failure, got %v", resource, err)
		}
	}
}
