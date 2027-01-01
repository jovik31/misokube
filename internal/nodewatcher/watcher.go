package nodewatcher

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github/misokube/internal/noderouting"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
)

const (
	fullSyncKey   = "__misokube_full_node_routing_sync__"
	checkInterval = 2 * time.Second
	maxCheckAge   = 3 * checkInterval
)

type routingDatapath interface {
	WatchLocal(context.Context, func()) error
	CheckAttachment() error
	CheckLocal() error
	EnsureLocal(netip.Prefix, netip.Addr) (noderouting.LocalNode, error)
	ReconcileRemoteNodes(context.Context, []noderouting.RemoteNode) error
}

type nodeClient interface {
	Patch(
		context.Context,
		string,
		types.PatchType,
		[]byte,
		metav1.PatchOptions,
		...string,
	) (*corev1.Node, error)
}

// Watcher translates Kubernetes Node state into the node-wide VXLAN routing
// datapath. Tenant membership is deliberately ignored here.
type Watcher struct {
	logger        klog.Logger
	localNodeName string
	localNodeUID  types.UID
	localPodCIDR  netip.Prefix

	nodeInformer cache.SharedIndexInformer
	nodeLister   corelisters.NodeLister
	nodeClient   nodeClient
	routing      routingDatapath

	queue workqueue.TypedRateLimitingInterface[string]

	ready      chan struct{}
	readyOnce  sync.Once
	localWork  atomic.Pointer[time.Time]
	health     atomic.Pointer[routingHealth]
	generation uint64 // single reconciliation worker
}

type routingHealth struct {
	local   noderouting.LocalNode
	epoch   uint64
	checked time.Time
}

func New(
	logger klog.Logger,
	localNodeName string,
	localNodeUID types.UID,
	localPodCIDR netip.Prefix,
	nodeInformer cache.SharedIndexInformer,
	nodeLister corelisters.NodeLister,
	nodeClient nodeClient,
	routing routingDatapath,
) (*Watcher, error) {
	if localNodeName == "" || localNodeUID == "" {
		return nil, fmt.Errorf("nodewatcher: local Node identity is incomplete")
	}
	if !localPodCIDR.IsValid() || !localPodCIDR.Addr().Unmap().Is4() {
		return nil, fmt.Errorf("nodewatcher: invalid local IPv4 PodCIDR %s", localPodCIDR)
	}
	if nodeInformer == nil {
		return nil, fmt.Errorf("nodewatcher: Node informer is nil")
	}
	if nodeLister == nil {
		return nil, fmt.Errorf("nodewatcher: Node lister is nil")
	}
	if nodeClient == nil {
		return nil, fmt.Errorf("nodewatcher: Node client is nil")
	}
	if routing == nil {
		return nil, fmt.Errorf("nodewatcher: routing datapath is nil")
	}

	w := &Watcher{
		logger:        logger.WithName("node-watcher"),
		localNodeName: localNodeName,
		localNodeUID:  localNodeUID,
		localPodCIDR:  localPodCIDR.Masked(),
		nodeInformer:  nodeInformer,
		nodeLister:    nodeLister,
		nodeClient:    nodeClient,
		routing:       routing,
		queue: workqueue.NewTypedRateLimitingQueue(
			workqueue.DefaultTypedControllerRateLimiter[string](),
		),
		ready: make(chan struct{}),
	}

	w.registerEventHandlers()
	return w, nil
}

// Ready is closed after the local VTEP is created/published and the initial
// authoritative remote-node reconciliation succeeds.
func (w *Watcher) Ready() <-chan struct{} {
	return w.ready
}

// LocalWorkLive bounds the active routing reconciliation.
// Waiting for informer sync or a Node API update does not count.
func (w *Watcher) LocalWorkLive(limit time.Duration) bool {
	started := w.localWork.Load()
	return started == nil || time.Since(*started) < limit
}

// Epoch requires live local enforcement and a recent successful peer audit.
// ADD and STATUS avoid walking the peer map themselves. Reconciliation
// checks the complete peer map before and after repair.
func (w *Watcher) Epoch() uint64 {
	current := w.health.Load()
	if current == nil {
		return 0
	}
	err := w.routing.CheckAttachment()
	// A concurrent refresh can extend the same epoch while a probe waits
	// for the routing lock. An observed attachment loss still ends it.
	for latest := w.health.Load(); latest != nil && latest.epoch == current.epoch; latest = w.health.Load() {
		if err == nil && time.Since(latest.checked) < maxCheckAge {
			return latest.epoch
		}
		if w.health.CompareAndSwap(latest, nil) {
			if err == nil {
				err = errStaleRouting
			}
			w.logger.Error(err, "local routing lost")
			w.queue.Add(fullSyncKey)
			break
		}
	}
	return 0
}

var errStaleRouting = errors.New("node routing reconciliation is stale")

func (w *Watcher) Run(ctx context.Context) error {
	defer w.queue.ShutDown()

	if ok := cache.WaitForCacheSync(ctx.Done(), w.nodeInformer.HasSynced); !ok {
		return fmt.Errorf("nodewatcher: informer cache sync failed")
	}

	defer w.health.Store(nil)
	notify := func() { w.queue.Add(fullSyncKey) }
	go wait.UntilWithContext(ctx, func(ctx context.Context) {
		if err := w.routing.WatchLocal(ctx, func() {
			// Avoid feedback from our own link setup on failed retries.
			if w.health.Load() != nil {
				notify()
			}
		}); err != nil && ctx.Err() == nil {
			w.logger.Error(err, "local link watch failed, retrying")
		}
	}, checkInterval)
	// Link events do not cover filter or peer map deletions.
	go wait.UntilWithContext(ctx, func(context.Context) { notify() }, checkInterval)
	go func() {
		<-ctx.Done()
		w.queue.ShutDown()
	}()
	for w.processNext(ctx) {
	}
	return nil
}

func (w *Watcher) processNext(ctx context.Context) bool {
	key, shutdown := w.queue.Get()
	if shutdown {
		return false
	}
	defer w.queue.Done(key)

	checkCtx, cancel := context.WithTimeout(ctx, checkInterval)
	defer cancel()
	if err := w.reconcileAll(checkCtx); err != nil {
		w.health.Store(nil)
		if ctx.Err() != nil {
			return false
		}
		closeCtx, stop := context.WithTimeout(ctx, checkInterval)
		defer stop()
		w.logger.Error(errors.Join(err, w.withdrawLocalVTEP(closeCtx)), "routing unavailable", "key", key)
		w.queue.AddAfter(key, checkInterval)
		return true
	}
	w.readyOnce.Do(func() { close(w.ready) })
	w.queue.Forget(key)
	return true
}
