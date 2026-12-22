package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	networking "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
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
	if err := CheckHost(ctx, host(), network, true); err != nil {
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
			if err = Run(ctx, c, "install", network, nil); err == nil {
				t.Fatal("incompatible host passed")
			}
			for _, action := range c.Actions() {
				if action.GetVerb() != "get" && action.GetVerb() != "list" {
					t.Fatalf("unexpected write: %s", action.GetVerb())
				}
			}
			if label == "existing CNI" {
				if err = CheckHost(ctx, c, network, false); err != nil {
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
	for _, raw := range []string{"mode: ipvs", "mode: nftables", "clusterCIDR: 192.168.0.0/16", ""} {
		cfg.Data["config.conf"] = raw
		if _, err = maps.Update(ctx, cfg, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		if CheckHost(ctx, client, "10.244.0.0/16", true) == nil {
			t.Fatalf("accepted kube-proxy config %q", raw)
		}
	}
	if CheckHost(ctx, host(), "10.0.0.0/8", true) == nil {
		t.Fatal("accepted overlapping Service network")
	}
}
