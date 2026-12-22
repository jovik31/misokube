package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

const vclusterChartDir = "/usr/local/share/vcluster"

const vclusterHTTPSBackendPort = 8443

var ErrVClusterUpgrade = errors.New("unsupported vCluster upgrade")

// VClusterEndpoints returns the client-facing host and the host API address.
func VClusterEndpoints() (string, string, error) {
	external := strings.TrimSpace(os.Getenv("VCLUSTER_EXTERNAL_HOST"))
	if problems := validation.IsDNS1123Subdomain(external); len(problems) != 0 {
		return "", "", fmt.Errorf("set VCLUSTER_EXTERNAL_HOST to a DNS name or IPv4 address")
	}
	hostAPI := strings.TrimSpace(os.Getenv("VCLUSTER_HOST_API_IP"))
	if hostAPI == "" {
		hostAPI = external
	}
	ip, err := netip.ParseAddr(hostAPI)
	if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() {
		return "", "", fmt.Errorf("set VCLUSTER_HOST_API_IP to the host API's reachable IPv4 address")
	}
	return external, ip.String(), nil
}

// VClusterNodePort returns the HTTPS port assigned by the host API. Zero for a
// new release leaves allocation to Kubernetes. Upgrades keep the existing port.
func VClusterNodePort(ctx context.Context, client kubernetes.Interface, name, namespace string) (int32, error) {
	service, err := client.CoreV1().Services(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("get existing vCluster Service %s/%s: %w", namespace, name, err)
	}
	for _, port := range service.Spec.Ports {
		if port.Port == 443 && port.Name == "https" {
			return port.NodePort, nil
		}
	}
	return 0, fmt.Errorf("vCluster Service %s/%s is missing the HTTPS port", namespace, name)
}

func (p *Provisioning) InstallVCluster(ctx context.Context, externalHost, hostAPI string, nodePort int32) error {
	name, namespace := p.name, p.namespace
	if err := CheckVClusterUpgrade(ctx, name, namespace); err != nil {
		return err
	}
	values, err := os.CreateTemp("", "vcluster-values-*.yaml")
	if err != nil {
		return fmt.Errorf("create temporary vCluster values: %w", err)
	}
	valuesPath := values.Name()
	defer os.Remove(valuesPath)

	config := fmt.Sprintf(`controlPlane:
  proxy:
    extraSANs:
      - %q
  service:
    httpsNodePort: %d
    spec:
      type: NodePort
  statefulSet:
    dnsPolicy: ClusterFirst
    env:
      - name: KUBERNETES_SERVICE_HOST
        value: %q
      - name: KUBERNETES_SERVICE_PORT
        value: "6443"
      - name: KUBERNETES_SERVICE_PORT_HTTPS
        value: "6443"
    scheduling:
      nodeSelector:
        %q: "true"
    persistence:
      volumeClaim:
        enabled: true
        retentionPolicy: Retain
`, externalHost, nodePort, hostAPI, "misokube.com/tenant."+name)
	if _, err := values.WriteString(config); err != nil {
		_ = values.Close()
		return fmt.Errorf("write temporary vCluster values: %w", err)
	}
	if err := values.Close(); err != nil {
		return fmt.Errorf("close temporary vCluster values: %w", err)
	}

	commandCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(
		commandCtx,
		"helm", "upgrade", "--install", name, vclusterChartDir+"/chart.tgz",
		"--namespace", namespace,
		"--values", vclusterChartDir+"/chart-values.yaml",
		"--values", valuesPath,
	)

	return p.runInstall(ctx, commandCtx, cmd.Run)
}

// Helm may write a partial release even on failure. Never roll back by name
// after an identity change. A different owner may already hold that name.
func (p *Provisioning) runInstall(ctx, commandCtx context.Context, run func() error) error {
	if err := p.Verify(commandCtx); err != nil {
		return err
	}
	runErr := run()
	if err := p.Verify(ctx); err != nil {
		log.Printf("cannot confirm ownership after Helm for %s/%s (namespace UID %s, tenant UID %s, generation %d), inspect the release before retrying",
			p.namespace, p.name, p.namespaceUID, p.tenantUID, p.generation)
		return fmt.Errorf("inspect the Helm release before retrying: %w", err)
	}
	if runErr != nil {
		if commandCtx.Err() != nil {
			return fmt.Errorf("vCluster installation stopped: %w", commandCtx.Err())
		}
		return fmt.Errorf("install vCluster %s/%s: %w", p.namespace, p.name, runErr)
	}
	log.Printf("installed vCluster %s/%s", p.namespace, p.name)
	return nil
}

// CheckVClusterUpgrade compares the bundled chart with the latest Helm release
// revision, including a failed upgrade that may already have changed the PVC.
func CheckVClusterUpgrade(ctx context.Context, name, namespace string) error {
	bundled, err := os.ReadFile(vclusterChartDir + "/chart-version")
	if err != nil {
		return fmt.Errorf("read bundled vCluster chart version: %w", err)
	}
	commandCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	args := []string{"list", "--namespace", namespace, "--filter", "^" + regexp.QuoteMeta(name) + "$", "--output", "json"}
	output, err := exec.CommandContext(commandCtx, "helm", append(args, "--all")...).Output()
	var exitErr *exec.ExitError
	// Helm 3 needs --all to include pending revisions. Helm 4 includes every status by default.
	if errors.As(err, &exitErr) && strings.TrimSpace(string(exitErr.Stderr)) == "Error: unknown flag: --all" {
		output, err = exec.CommandContext(commandCtx, "helm", args...).Output()
	}
	if err != nil {
		return fmt.Errorf("list Helm release %s/%s: %w", namespace, name, err)
	}
	return checkVClusterReleaseVersion(output, name, string(bundled))
}

func checkVClusterReleaseVersion(output []byte, name, bundled string) error {
	next, err := version.ParseSemantic(strings.TrimSpace(bundled))
	if err != nil {
		return fmt.Errorf("parse bundled vCluster chart version: %w", err)
	}
	var releases []struct {
		Name  string `json:"name"`
		Chart string `json:"chart"`
	}
	if err := json.Unmarshal(output, &releases); err != nil {
		return fmt.Errorf("parse Helm release list: %w", err)
	}
	if len(releases) == 0 {
		return nil
	}
	if len(releases) != 1 || releases[0].Name != name {
		return fmt.Errorf("unexpected Helm release list for %s", name)
	}
	installed, ok := strings.CutPrefix(releases[0].Chart, "vcluster-")
	if !ok {
		return fmt.Errorf("%w: release %s uses chart %q", ErrVClusterUpgrade, name, releases[0].Chart)
	}
	current, err := version.ParseSemantic(installed)
	if err != nil {
		return fmt.Errorf("%w: cannot identify the installed vCluster chart version for %s", ErrVClusterUpgrade, name)
	}
	switch {
	case next.LessThan(current):
		return fmt.Errorf("%w: cannot downgrade %s from %s to %s", ErrVClusterUpgrade, name, current, next)
	case next.Major() != current.Major() || next.Minor()-current.Minor() > 1:
		return fmt.Errorf("%w: upgrade %s from %s to %s one minor at a time", ErrVClusterUpgrade, name, current, next)
	case next.Major() == 0 && next.Minor() == 38 && current.Minor() < 38:
		return fmt.Errorf("%w: vCluster 0.38 is reserved for fresh deployments", ErrVClusterUpgrade)
	default:
		return nil
	}
}

// CheckVClusterStorage protects legacy releases from replacing a Deployment
// whose control-plane data may still live on an emptyDir.
func CheckVClusterStorage(ctx context.Context, client kubernetes.Interface, name, namespace string) error {
	_, err := client.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		return fmt.Errorf("check existing vCluster storage: %w", err)
	default:
		return fmt.Errorf("vCluster %s/%s is Deployment-backed; export its state and migrate it before provisioning with persistent storage", namespace, name)
	}
}

// WaitVClusterReady returns the HTTPS NodePort of the Service whose backends
// were verified, so the caller uses the same Service snapshot for the URL.
func (p *Provisioning) WaitVClusterReady(ctx context.Context, timeout time.Duration) (int32, error) {
	client, name, namespace := p.client, p.name, p.namespace
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	lastState := "waiting for the StatefulSet"
	for {
		if err := p.Verify(waitCtx); err != nil {
			return 0, err
		}
		port, state, err := vclusterReadiness(waitCtx, client, name, namespace)
		if err == nil {
			lastState = state
			if port != 0 {
				return port, nil
			}
		} else if waitCtx.Err() == nil {
			return 0, err
		}

		select {
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			return 0, fmt.Errorf("timed out waiting for vCluster %s/%s to become ready (%s)", namespace, name, lastState)
		case <-ticker.C:
		}
	}
}

func vclusterReadiness(ctx context.Context, client kubernetes.Interface, name, namespace string) (int32, string, error) {
	statefulSet, err := client.AppsV1().StatefulSets(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return 0, "waiting for the StatefulSet", nil
	}
	if err != nil {
		return 0, "", fmt.Errorf("get vCluster StatefulSet %s/%s: %w", namespace, name, err)
	}
	status := statefulSet.Status
	if statefulSet.DeletionTimestamp != nil || status.ReadyReplicas < 1 ||
		status.ObservedGeneration < statefulSet.Generation || status.CurrentRevision == "" ||
		status.CurrentRevision != status.UpdateRevision {
		return 0, fmt.Sprintf("ready=%d revision=%s update=%s", status.ReadyReplicas, status.CurrentRevision, status.UpdateRevision), nil
	}

	service, err := client.CoreV1().Services(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return 0, "waiting for the API Service", nil
	}
	if err != nil {
		return 0, "", fmt.Errorf("get vCluster API Service %s/%s: %w", namespace, name, err)
	}
	nodePort := readyVClusterNodePort(service)
	if nodePort == 0 {
		return 0, "waiting for the registered HTTPS NodePort", nil
	}
	slices, err := client.DiscoveryV1().EndpointSlices(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labels.Set{discoveryv1.LabelServiceName: name}.String(),
	})
	if err != nil {
		return 0, "", fmt.Errorf("list vCluster API EndpointSlices %s/%s: %w", namespace, name, err)
	}
	pods, err := client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labels.Set(service.Spec.Selector).String(),
	})
	if err != nil {
		return 0, "", fmt.Errorf("list vCluster API Pods %s/%s: %w", namespace, name, err)
	}
	if !hasReadyVClusterEndpoint(service, statefulSet, slices.Items, pods.Items) {
		return 0, "waiting for verified HTTPS EndpointSlices and ready control-plane Pods", nil
	}
	return nodePort, "", nil
}

func readyVClusterNodePort(service *corev1.Service) int32 {
	selector := service.Spec.Selector
	if service.DeletionTimestamp != nil || service.Spec.Type != corev1.ServiceTypeNodePort ||
		len(selector) != 2 || selector["app"] != "vcluster" || selector["release"] != service.Name {
		return 0
	}
	for _, port := range service.Spec.Ports {
		if port.Name == "https" && port.Port == 443 && port.Protocol == corev1.ProtocolTCP &&
			port.TargetPort == intstr.FromInt32(vclusterHTTPSBackendPort) {
			return port.NodePort
		}
	}
	return 0
}

func hasReadyVClusterEndpoint(service *corev1.Service, statefulSet *appsv1.StatefulSet,
	slices []discoveryv1.EndpointSlice, pods []corev1.Pod,
) bool {
	selector := labels.SelectorFromSet(service.Spec.Selector)
	byName := make(map[string]*corev1.Pod, len(pods))
	for i := range pods {
		pod := &pods[i]
		if selector.Matches(labels.Set(pod.Labels)) {
			byName[pod.Name] = pod
		}
	}
	ready := false
	for _, slice := range slices {
		owner := metav1.GetControllerOfNoCopy(&slice)
		if slice.DeletionTimestamp != nil || slice.AddressType != discoveryv1.AddressTypeIPv4 ||
			slice.Labels[discoveryv1.LabelManagedBy] != "endpointslice-controller.k8s.io" ||
			owner == nil || owner.APIVersion != "v1" || owner.Kind != "Service" ||
			owner.Name != service.Name || owner.UID != service.UID {
			return false
		}
		https := false
		for _, port := range slice.Ports {
			if port.Name != nil && *port.Name == "https" {
				https = port.Port != nil && *port.Port == vclusterHTTPSBackendPort &&
					port.Protocol != nil && *port.Protocol == corev1.ProtocolTCP
				break
			}
		}
		for _, endpoint := range slice.Endpoints {
			if endpoint.Conditions.Ready != nil && !*endpoint.Conditions.Ready &&
				(endpoint.Conditions.Serving == nil || !*endpoint.Conditions.Serving) {
				continue
			}
			ref := endpoint.TargetRef
			if !https || ref == nil || ref.Kind != "Pod" || ref.Namespace != service.Namespace ||
				len(endpoint.Addresses) != 1 {
				return false
			}
			address, err := netip.ParseAddr(endpoint.Addresses[0])
			pod := byName[ref.Name]
			if err != nil || !address.Is4() || !address.IsGlobalUnicast() || pod == nil ||
				pod.UID != ref.UID || pod.Status.PodIP != address.String() ||
				!isVClusterControlPlanePod(pod, statefulSet) {
				return false
			}
			if endpoint.Conditions.Ready != nil && *endpoint.Conditions.Ready &&
				(endpoint.Conditions.Terminating == nil || !*endpoint.Conditions.Terminating) &&
				pod.DeletionTimestamp == nil && pod.Status.Phase == corev1.PodRunning {
				for _, condition := range pod.Status.Conditions {
					if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
						ready = true
					}
				}
			}
		}
	}
	return ready
}

func isVClusterControlPlanePod(pod *corev1.Pod, statefulSet *appsv1.StatefulSet) bool {
	owner := metav1.GetControllerOfNoCopy(pod)
	return pod.Spec.ServiceAccountName == "vc-"+statefulSet.Name && owner != nil &&
		owner.APIVersion == "apps/v1" && owner.Kind == "StatefulSet" &&
		owner.Name == statefulSet.Name && owner.UID == statefulSet.UID
}

// GetVClusterKubeconfig retrieves the generated kubeconfig and writes the
// externally reachable endpoint into it while preserving its CA and credentials.
func (p *Provisioning) GetVClusterKubeconfig(ctx context.Context, endpoint string) (string, error) {
	name, namespace, client := p.name, p.namespace, p.client
	secretNames := []string{"vc-config-" + name, "vc-" + name}

	var lastErr error
	for i := 0; i < 60; i++ {
		if err := p.Verify(ctx); err != nil {
			return "", err
		}
		for _, secretName := range secretNames {
			secret, err := client.CoreV1().Secrets(namespace).Get(ctx, secretName, metav1.GetOptions{})
			if err != nil {
				lastErr = err
				continue
			}

			data, ok := secret.Data["config"]
			if !ok || len(data) == 0 {
				keys := make([]string, 0, len(secret.Data))
				for key := range secret.Data {
					keys = append(keys, key)
				}
				lastErr = fmt.Errorf("secret %s/%s exists but no 'config' key (keys: %v)", namespace, secretName, keys)
				continue
			}

			config, err := clientcmd.Load(data)
			if err != nil {
				return "", fmt.Errorf("parse kubeconfig from %s/%s: %w", namespace, secretName, err)
			}
			for _, cluster := range config.Clusters {
				cluster.Server = endpoint
			}
			rewritten, err := clientcmd.Write(*config)
			if err != nil {
				return "", fmt.Errorf("serialize external vCluster kubeconfig: %w", err)
			}

			// A Secret read can race Namespace replacement or Tenant deletion.
			if err := p.Verify(ctx); err != nil {
				return "", err
			}
			log.Printf("found kubeconfig in secret %s/%s (%d bytes)", namespace, secretName, len(rewritten))
			return string(rewritten), nil
		}

		log.Printf("waiting for kubeconfig secret %s/%v (attempt %d/60): %v", namespace, secretNames, i+1, lastErr)
		if err := waitForRetry(ctx); err != nil {
			return "", err
		}
	}

	return "", fmt.Errorf("timed out waiting for kubeconfig secret %s/%v: %w", namespace, secretNames, lastErr)
}

func waitForRetry(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(5 * time.Second):
		return nil
	}
}
