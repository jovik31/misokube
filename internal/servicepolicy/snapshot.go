package servicepolicy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/netip"
	"slices"
	"syscall"
	"time"

	misokubev1 "github/misokube/pkg/api/misokube.com/v1"
	tenantclient "github/misokube/pkg/generated/clientset/versioned"
	"golang.org/x/sync/errgroup"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

type SnapshotReader struct {
	Kubernetes           kubernetes.Interface
	Tenants              tenantclient.Interface
	NodeName             string
	NodeUID              types.UID
	TrackAddresses       bool
	proxy                bool
	ReconcileAttachments func(context.Context, time.Time, []*corev1.Pod, []*corev1.Namespace) error
}

type policyInputs struct {
	nodeName     string
	nodeIP       netip.Addr
	nodeIPs      []netip.Addr
	tenants      []*misokubev1.Tenant
	namespaces   []*corev1.Namespace
	services     []*corev1.Service
	pods         []*corev1.Pod
	slices       []*discoveryv1.EndpointSlice
	addresses    []*networkingv1.IPAddress
	deployments  []*appsv1.Deployment
	replicaSets  []*appsv1.ReplicaSet
	statefulSets []*appsv1.StatefulSet
}

// Only the read-only phase can be retried. Attachment reconciliation can
// already have changed local state, even if it returns a transport error.
type retryableSnapshotRead struct {
	cause error
	delay time.Duration
}

func (e *retryableSnapshotRead) Error() string { return e.cause.Error() }
func (e *retryableSnapshotRead) Unwrap() error { return e.cause }

func classifySnapshotError(err error) error {
	if !apierrors.IsTooManyRequests(err) && !apierrors.IsServiceUnavailable(err) &&
		!apierrors.IsTimeout(err) && !apierrors.IsServerTimeout(err) && !apierrors.IsInternalError(err) &&
		!errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) &&
		!errors.Is(err, syscall.ECONNRESET) && !errors.Is(err, syscall.ECONNREFUSED) {
		return err
	}
	// Spread out workers after a shared interruption and respect Retry-After.
	delay := 100*time.Millisecond + rand.N(200*time.Millisecond)
	if seconds, ok := apierrors.SuggestsClientDelay(err); ok && seconds > 0 {
		delay += time.Duration(seconds) * time.Second
	}
	return &retryableSnapshotRead{cause: err, delay: delay}
}

// read uses the API's default most-recent consistency, rather than treating a
// previously synced informer or a successful health probe as current policy.
func (r SnapshotReader) read(ctx context.Context) (policyInputs, error) {
	out := policyInputs{nodeName: r.NodeName}
	started := time.Now()
	parent := ctx
	group, ctx := errgroup.WithContext(ctx)
	options := metav1.ListOptions{}
	if r.NodeUID != "" {
		group.Go(func() error {
			if r.proxy {
				return r.readProxyNodes(ctx, &out)
			}
			node, err := r.Kubernetes.CoreV1().Nodes().Get(ctx, r.NodeName, metav1.GetOptions{})
			if err != nil {
				return fmt.Errorf("verify local Node registration: %w", err)
			}
			if node.UID != r.NodeUID || node.DeletionTimestamp != nil {
				return fmt.Errorf("local Node %q registration changed", r.NodeName)
			}
			return nil
		})
	}
	vclusters := metav1.ListOptions{LabelSelector: "app=vcluster"}
	group.Go(func() error {
		list, err := r.Tenants.MIsoKubeV1().Tenants().List(ctx, options)
		if err == nil {
			out.tenants = itemPointers(list.Items)
		}
		return listError("Tenants", err)
	})
	group.Go(func() error {
		list, err := r.Kubernetes.CoreV1().Namespaces().List(ctx, options)
		if err == nil {
			out.namespaces = itemPointers(list.Items)
		}
		return listError("Namespaces", err)
	})
	group.Go(func() error {
		list, err := r.Kubernetes.CoreV1().Services("").List(ctx, options)
		if err == nil {
			out.services = itemPointers(list.Items)
		}
		return listError("Services", err)
	})
	group.Go(func() error {
		list, err := r.Kubernetes.CoreV1().Pods("").List(ctx, options)
		if err == nil {
			// A partial page cannot prove that a retired attachment lost its owner.
			if list.Continue != "" || (list.RemainingItemCount != nil && *list.RemainingItemCount != 0) {
				return fmt.Errorf("incomplete Pod list for Service policy")
			}
			out.pods = itemPointers(list.Items)
		}
		return listError("Pods", err)
	})
	group.Go(func() error {
		list, err := r.Kubernetes.DiscoveryV1().EndpointSlices("").List(ctx, options)
		if err == nil {
			out.slices = itemPointers(list.Items)
		}
		return listError("EndpointSlices", err)
	})
	group.Go(func() error {
		list, err := r.Kubernetes.AppsV1().Deployments("").List(ctx, vclusters)
		if err == nil {
			out.deployments = itemPointers(list.Items)
		}
		return listError("vCluster Deployments", err)
	})
	group.Go(func() error {
		list, err := r.Kubernetes.AppsV1().ReplicaSets("").List(ctx, vclusters)
		if err == nil {
			out.replicaSets = itemPointers(list.Items)
		}
		return listError("vCluster ReplicaSets", err)
	})
	group.Go(func() error {
		list, err := r.Kubernetes.AppsV1().StatefulSets("").List(ctx, vclusters)
		if err == nil {
			out.statefulSets = itemPointers(list.Items)
		}
		return listError("vCluster StatefulSets", err)
	})
	if r.TrackAddresses {
		group.Go(func() error {
			list, err := r.Kubernetes.NetworkingV1().IPAddresses().List(ctx, options)
			if err == nil {
				out.addresses = itemPointers(list.Items)
			}
			return listError("IPAddresses", err)
		})
	}
	if err := group.Wait(); err != nil {
		if r.proxy {
			return policyInputs{}, classifySnapshotError(err)
		}
		return out, err
	}
	if r.ReconcileAttachments != nil {
		return out, r.ReconcileAttachments(parent, started, out.pods, out.namespaces)
	}
	return out, nil
}

// A native Pod can have general egress. Block requests to the registered
// NodePorts on other workers before masquerading loses the Pod identity.
func (r SnapshotReader) readProxyNodes(ctx context.Context, out *policyInputs) error {
	nodes, err := r.Kubernetes.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list Service proxy nodes: %w", err)
	}
	if nodes.Continue != "" || (nodes.RemainingItemCount != nil && *nodes.RemainingItemCount != 0) {
		return fmt.Errorf("incomplete Service proxy node list")
	}
	for i := range nodes.Items {
		node := &nodes.Items[i]
		for _, address := range node.Status.Addresses {
			if address.Type != corev1.NodeInternalIP {
				continue
			}
			if ip, ok := ipv4(address.Address); ok {
				out.nodeIPs = append(out.nodeIPs, ip)
				if node.Name == r.NodeName && node.UID == r.NodeUID && node.DeletionTimestamp == nil && !out.nodeIP.IsValid() {
					out.nodeIP = ip
				}
			}
		}
	}
	if !out.nodeIP.IsValid() {
		return fmt.Errorf("local Node %q registration changed or missing IPv4 InternalIP", r.NodeName)
	}
	slices.SortFunc(out.nodeIPs, netip.Addr.Compare)
	out.nodeIPs = slices.Compact(out.nodeIPs)
	return nil
}

func itemPointers[T any](items []T) []*T {
	pointers := make([]*T, len(items))
	for i := range items {
		pointers[i] = &items[i]
	}
	return pointers
}

func listError(resource string, err error) error {
	if err != nil {
		return fmt.Errorf("list %s for Service policy: %w", resource, err)
	}
	return nil
}
