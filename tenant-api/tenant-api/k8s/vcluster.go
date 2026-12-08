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

	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

const vclusterChartDir = "/usr/local/share/vcluster"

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

func InstallVCluster(
	ctx context.Context,
	name, namespace, externalHost, hostAPI string,
	nodePort int32,
) error {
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

	output, err := cmd.CombinedOutput()
	if err != nil {
		if commandCtx.Err() != nil {
			return fmt.Errorf("vCluster installation stopped: %w", commandCtx.Err())
		}
		log.Printf("Helm provisioning failed for %s/%s: %v: %s", namespace, name, err, output)
		return fmt.Errorf("install vCluster %s/%s: %w", namespace, name, err)
	}

	log.Printf("installed vCluster %s/%s", namespace, name)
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

func WaitVClusterReady(
	ctx context.Context,
	client kubernetes.Interface,
	name,
	namespace string,
	timeout time.Duration,
) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	var lastState string
	for {
		statefulSet, err := client.AppsV1().StatefulSets(namespace).Get(ctx, name, metav1.GetOptions{})
		if err == nil {
			status := statefulSet.Status
			lastState = fmt.Sprintf("ready=%d revision=%s update=%s", status.ReadyReplicas, status.CurrentRevision, status.UpdateRevision)
			if status.ReadyReplicas >= 1 && status.ObservedGeneration >= statefulSet.Generation &&
				status.CurrentRevision == status.UpdateRevision {
				slices, err := client.DiscoveryV1().EndpointSlices(namespace).List(ctx, metav1.ListOptions{
					LabelSelector: labels.Set{discoveryv1.LabelServiceName: name}.String(),
				})
				if err != nil {
					return fmt.Errorf("list vCluster API EndpointSlices %s/%s: %w", namespace, name, err)
				}
				if hasReadyVClusterEndpoint(slices.Items) {
					return nil
				}
				lastState += " waiting for a ready HTTPS endpoint"
			}
		} else if !apierrors.IsNotFound(err) {
			return fmt.Errorf("get vCluster StatefulSet %s/%s: %w", namespace, name, err)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("timed out waiting for vCluster %s/%s to become ready (%s)", namespace, name, lastState)
		case <-ticker.C:
		}
	}
}

func hasReadyVClusterEndpoint(slices []discoveryv1.EndpointSlice) bool {
	for _, slice := range slices {
		for _, port := range slice.Ports {
			if port.Name == nil || *port.Name != "https" {
				continue
			}
			for _, endpoint := range slice.Endpoints {
				if endpoint.Conditions.Ready != nil && *endpoint.Conditions.Ready && len(endpoint.Addresses) != 0 {
					return true
				}
			}
		}
	}
	return false
}

// GetVClusterKubeconfig retrieves the generated kubeconfig and writes the
// externally reachable endpoint into it while preserving its CA and credentials.
func GetVClusterKubeconfig(
	ctx context.Context,
	client *kubernetes.Clientset,
	name,
	namespace,
	endpoint string,
) (string, error) {
	secretNames := []string{"vc-config-" + name, "vc-" + name}

	var lastErr error
	for i := 0; i < 60; i++ {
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
