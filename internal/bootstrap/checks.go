package bootstrap

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github/misokube/pkg/tenantmeta"
	admission "k8s.io/api/admissionregistration/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes"
)

// CheckHost runs before installation with only the host API available.
// An unset or automatic expectation accepts either supported Linux proxy.
func CheckHost(ctx context.Context, client kubernetes.Interface, cidr, proxyMode string, fresh bool) error {
	if proxyMode == "" {
		proxyMode = "auto"
	}
	if proxyMode != "auto" && proxyMode != "iptables" && proxyMode != "nftables" && proxyMode != "none" {
		return fmt.Errorf("unsupported kube-proxy mode %q", proxyMode)
	}
	network, err := netip.ParsePrefix(cidr)
	if err != nil || !network.Addr().Is4() || network != network.Masked() || network.Bits() == 0 {
		return fmt.Errorf("invalid Pod network %q", cidr)
	}
	nodes, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	var allocated []netip.Prefix
	workers, control := 0, 0
	for i := range nodes.Items {
		node := &nodes.Items[i]
		info := node.Status.NodeInfo
		if info.Architecture != "amd64" || info.OperatingSystem != "linux" || len(node.Spec.PodCIDRs) != 1 {
			return fmt.Errorf("node %s requires Linux amd64 and one IPv4 Pod CIDR", node.Name)
		}
		if fresh && nodeReady(node) {
			return fmt.Errorf("node %s already Ready, refusing to replace existing networking", node.Name)
		}
		block, err := netip.ParsePrefix(node.Spec.PodCIDRs[0])
		if err != nil || block.Bits() < network.Bits() || block.Bits() > 30 || !network.Contains(block.Addr()) {
			return fmt.Errorf("node %s Pod CIDR %s incompatible with %s", node.Name, node.Spec.PodCIDRs[0], cidr)
		}
		for _, prev := range allocated {
			if prev.Overlaps(block) {
				return fmt.Errorf("overlapping Pod CIDRs %s and %s", prev, block)
			}
		}
		allocated = append(allocated, block)
		if _, ok := node.Labels["node-role.kubernetes.io/control-plane"]; ok {
			control++
		} else {
			workers++
		}
	}
	if control == 0 || workers < 2 {
		return fmt.Errorf("need a labeled control plane and at least two workers")
	}
	services, err := client.NetworkingV1().ServiceCIDRs().Get(ctx, "kubernetes", metav1.GetOptions{})
	if err != nil {
		return err
	}
	if len(services.Spec.CIDRs) != 1 {
		return fmt.Errorf("expected a single IPv4 Service CIDR")
	}
	service, err := netip.ParsePrefix(services.Spec.CIDRs[0])
	if err != nil || !service.Addr().Is4() || service.Overlaps(network) {
		return fmt.Errorf("invalid or overlapping Service CIDR %s", services.Spec.CIDRs[0])
	}
	if proxyMode == "none" {
		// Only an explicit opt-in permits a missing proxy. Check the workload
		// itself, since a ConfigMap may be absent or retained independently.
		_, err := client.AppsV1().DaemonSets("kube-system").Get(ctx, "kube-proxy", metav1.GetOptions{})
		if err == nil {
			return fmt.Errorf("kube-proxy mode none conflicts with the kube-proxy DaemonSet")
		}
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("check kube-proxy DaemonSet: %w", err)
		}
		pods, err := client.CoreV1().Pods("kube-system").List(ctx, metav1.ListOptions{LabelSelector: "k8s-app=kube-proxy", Limit: 1})
		if err != nil {
			return fmt.Errorf("check kube-proxy Pods: %w", err)
		}
		if len(pods.Items) > 0 {
			return fmt.Errorf("kube-proxy mode none conflicts with kube-proxy Pods")
		}
		return nil
	}
	proxy, err := client.CoreV1().ConfigMaps("kube-system").Get(ctx, "kube-proxy", metav1.GetOptions{})
	if err != nil {
		return err
	}
	var config map[string]any
	raw := proxy.Data["config.conf"]
	if yaml.UnmarshalStrict([]byte(raw), &config) != nil || len(config) == 0 {
		return fmt.Errorf("cannot read kube-proxy config.conf")
	}
	actual := config["mode"]
	if actual == nil || actual == "" {
		actual = "iptables"
	}
	if actual != "iptables" && actual != "nftables" {
		return fmt.Errorf("unsupported host kube-proxy mode %v", actual)
	}
	if proxyMode != "auto" && actual != proxyMode {
		return fmt.Errorf("expected kube-proxy mode %s, found %v", proxyMode, actual)
	}
	if cluster := config["clusterCIDR"]; cluster != nil && cluster != "" && cluster != cidr {
		return fmt.Errorf("kube-proxy clusterCIDR %v differs from %s", cluster, cidr)
	}
	return nil
}

func nodeReady(node *v1.Node) bool {
	for _, c := range node.Status.Conditions {
		if c.Type == v1.NodeReady {
			return c.Status == v1.ConditionTrue
		}
	}
	return false
}

// Verify inspects live runtime IDs, including the completed CNI installer.
// It has no write access and does not receive any serving credentials.
func Verify(ctx context.Context, client kubernetes.Interface, images map[string]string) error {
	nodes, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	required := map[string]bool{}
	workers := 0
	for i := range nodes.Items {
		node := &nodes.Items[i]
		required[node.Name] = true
		if _, control := node.Labels["node-role.kubernetes.io/control-plane"]; control {
			continue
		}
		if !nodeReady(node) || node.Spec.Unschedulable ||
			node.Labels[tenantmeta.NodeVTEPReadyLabel] != "true" ||
			node.Labels[tenantmeta.NodePolicyReadyLabel] != "true" {
			return fmt.Errorf("worker %s is not eligible", node.Name)
		}
		for _, taint := range node.Spec.Taints {
			if taint.Key == tenantmeta.NodePolicyTaint {
				return fmt.Errorf("worker %s is fenced", node.Name)
			}
		}
		workers++
	}
	if workers < 2 {
		return fmt.Errorf("need two eligible workers")
	}
	pods, err := client.CoreV1().Pods(Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	count := map[string]int{}
	for i := range pods.Items {
		p := &pods.Items[i]
		name := p.Labels["app"]
		if name != "daemon" && name != "orchestrator" && name != "tenant-api" {
			continue
		}
		owner := metav1.GetControllerOf(p)
		if owner == nil || p.DeletionTimestamp != nil || p.Status.Phase != v1.PodRunning || len(p.Status.ContainerStatuses) != 1 {
			return fmt.Errorf("unexpected rollout state for %s", p.Name)
		}
		status := p.Status.ContainerStatuses[0]
		if status.Name != name || !status.Ready || status.State.Running == nil || !matches(status.ImageID, images[name]) {
			return fmt.Errorf("readiness or image mismatch for %s", p.Name)
		}
		if name == "daemon" {
			if owner.Kind != "DaemonSet" || owner.Name != "daemon" || !required[p.Spec.NodeName] || len(p.Status.InitContainerStatuses) != 1 {
				return fmt.Errorf("unexpected agent on %s", p.Spec.NodeName)
			}
			init := p.Status.InitContainerStatuses[0]
			if init.Name != "install-cni-plugin" || init.State.Terminated == nil || init.State.Terminated.ExitCode != 0 || !matches(init.ImageID, images["cni"]) {
				return fmt.Errorf("CNI installer mismatch on %s", p.Spec.NodeName)
			}
			delete(required, p.Spec.NodeName)
		} else if owner.Kind != "ReplicaSet" || !strings.HasPrefix(owner.Name, name+"-") {
			return fmt.Errorf("unexpected deployment owner for %s", p.Name)
		}
		count[name]++
	}
	if len(required) != 0 || count["orchestrator"] != 2 || count["tenant-api"] != 1 {
		return fmt.Errorf("incomplete platform rollout: %v", count)
	}
	config, err := client.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(ctx, "misokube-pod-admission", metav1.GetOptions{})
	if err != nil {
		return err
	}
	if len(config.Webhooks) != 1 {
		return fmt.Errorf("expected one admission webhook")
	}
	w := config.Webhooks[0]
	svc := w.ClientConfig.Service
	if w.Name != "pods.misokube.com" || w.FailurePolicy == nil || *w.FailurePolicy != admission.Fail ||
		len(w.ClientConfig.CABundle) == 0 || svc == nil || svc.Namespace != Namespace ||
		svc.Name != "misokube-webhook" || svc.Path == nil || *svc.Path != "/validate" || len(w.Rules) != 1 {
		return fmt.Errorf("unexpected admission webhook configuration")
	}
	rule := w.Rules[0]
	if !slices.Contains(rule.Operations, admission.Create) || !slices.Contains(rule.Operations, admission.Update) ||
		!slices.Contains(rule.Resources, "pods") || !slices.Contains(rule.APIGroups, "") ||
		!slices.Contains(rule.APIVersions, "v1") {
		return fmt.Errorf("missing Pod CREATE or UPDATE admission rule")
	}
	return nil
}

func matches(id, ref string) bool {
	_, digest, ok := strings.Cut(ref, "@")
	return ok && strings.HasPrefix(digest, "sha256:") && (id == digest || strings.HasSuffix(id, "@"+digest))
}

func Run(ctx context.Context, client kubernetes.Interface, action, cidr, proxyMode string, images map[string]string) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if action != "install" && action != "upgrade" && action != "test" {
		return fmt.Errorf("unsupported chart action %q", action)
	}
	if err := CheckHost(ctx, client, cidr, proxyMode, action == "install"); err != nil {
		return err
	}
	if action == "test" {
		// Helm can finish waiting for a Deployment while its old Pods are
		// still terminating. Require one complete, consistent observation.
		return waitForRollout(ctx, 2*time.Second, func() error {
			return Verify(ctx, client, images)
		})
	}
	return Initialize(ctx, client.CoreV1().Secrets(Namespace), time.Now(), action == "install")
}

func waitForRollout(ctx context.Context, interval time.Duration, check func() error) error {
	var last error
	err := wait.PollUntilContextCancel(ctx, interval, true, func(context.Context) (bool, error) {
		last = check()
		return last == nil, nil
	})
	if err != nil {
		return fmt.Errorf("platform verification stopped (%w), last check: %v", err, last)
	}
	return nil
}
