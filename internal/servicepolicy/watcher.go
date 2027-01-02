package servicepolicy

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"sync/atomic"
	"time"

	"github/misokube/internal/policyhealth"
	"github/misokube/pkg/ebpf/loader"
	"golang.org/x/sys/unix"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
)

const (
	refreshInterval = 10 * time.Second
	refreshBatch    = 2 * time.Second
	refreshTimeout  = 5 * time.Second
	// ProgressTimeout allows a full refresh and a separate withdrawal timeout, with
	// scheduling margin. API errors still advance the reconciliation loop.
	ProgressTimeout = 3 * refreshTimeout
	// PodIPReuseDelay covers the kernel lease and an in-flight API snapshot.
	PodIPReuseDelay = policyLease + refreshTimeout + refreshBatch
)

type policyGuard interface {
	Replace(context.Context, Policy, uint64) (map[string]struct{}, error)
	Renew(context.Context, []Source, uint64) error
}

type heartbeatPublisher interface {
	Prepare(context.Context) error
	Renew(context.Context, time.Time) error
	Withdraw(context.Context) error
}

// Watcher batches informer notifications and publishes policy from current API
// snapshots. A periodic refresh also reconciles missed events and CNI changes.
type Watcher struct {
	logger         klog.Logger
	serviceCIDR    netip.Prefix
	read           func(context.Context) (policyInputs, error)
	localPods      func() []LocalPod
	guard          policyGuard
	proxy          bool
	replaceDNS     func([]netip.Addr) error
	replaceDirect  func(map[netip.Addr]string, uint64) error
	changed        chan struct{}
	ready          chan struct{}
	installed      bool
	fenced         bool
	attachment     atomic.Pointer[attachmentWindow]
	progress       atomic.Pointer[time.Time]
	stats          PolicyStats // owned by the single reconciliation writer
	publishedStats atomic.Pointer[PolicyStats]
	heartbeat      heartbeatPublisher
	datapath       func() datapathEpoch
	last           Policy
	lastDNS        []netip.Addr
	exhausted      map[string]struct{}
	decisions      map[types.NamespacedName]serviceDecision
	summary        serviceDecisionSummary
}

type serviceDecisionSummary struct {
	discovered  int
	granted     int
	skipped     int
	withdrawals uint64
	rejected    map[string]int
}

func NewWatcher(logger klog.Logger, serviceCIDR netip.Prefix, reader SnapshotReader,
	informers []cache.SharedIndexInformer, localPods func() []LocalPod, guard *Guard,
	replaceDNS func([]netip.Addr) error, replaceDirect func(map[netip.Addr]string, uint64) error,
	heartbeat *policyhealth.Publisher,
	routingEpoch, endpointEpoch func() uint64,
) (*Watcher, error) {
	if reader.NodeUID == "" || guard == nil || replaceDirect == nil || replaceDNS == nil || heartbeat == nil ||
		routingEpoch == nil || endpointEpoch == nil {
		return nil, errors.New("incomplete worker policy publisher")
	}
	reader.proxy = guard.selectBackends != nil
	w, err := newWatcher(logger, serviceCIDR, reader.read, informers, localPods, guard, replaceDNS)
	if err == nil {
		w.proxy = reader.proxy
		w.replaceDirect = replaceDirect
		w.heartbeat = heartbeat
		w.datapath = func() datapathEpoch {
			return datapathEpoch{routing: routingEpoch(), endpoints: endpointEpoch()}
		}
	}
	return w, err
}

func newWatcher(logger klog.Logger, serviceCIDR netip.Prefix, read func(context.Context) (policyInputs, error),
	informers []cache.SharedIndexInformer, localPods func() []LocalPod, guard policyGuard,
	replaceDNS func([]netip.Addr) error,
) (*Watcher, error) {
	w := &Watcher{
		logger: logger.WithName("service-policy"), serviceCIDR: serviceCIDR,
		read: read, localPods: localPods, guard: guard, replaceDNS: replaceDNS,
		changed: make(chan struct{}, 1), ready: make(chan struct{}),
		datapath: func() datapathEpoch { return datapathEpoch{routing: 1, endpoints: 1} },
	}
	notify := func() {
		select {
		case w.changed <- struct{}{}:
		default:
		}
	}
	handlers := cache.ResourceEventHandlerFuncs{
		AddFunc:    func(_ any) { notify() },
		UpdateFunc: func(_, _ any) { notify() },
		DeleteFunc: func(_ any) { notify() },
	}
	for _, informer := range informers {
		if _, err := informer.AddEventHandler(handlers); err != nil {
			return nil, fmt.Errorf("register Service policy handler: %w", err)
		}
	}
	return w, nil
}

// Ready closes after the first complete policy installation.
func (w *Watcher) Ready() <-chan struct{} { return w.ready }

// PolicyStats counts completed refreshes and recovery events in this
// process. A refresh can include one extra API read.
type PolicyStats struct {
	Successes, Failures, ReadRetries, StateErrors uint64
	Withdrawals, WithdrawalErrors, Recoveries     uint64
	LastSuccess                                   time.Time
}

// Stats never takes a datapath lock or waits for a Kubernetes client.
func (w *Watcher) Stats() PolicyStats {
	if s := w.publishedStats.Load(); s != nil {
		return *s
	}
	return PolicyStats{}
}

// Live reports local progress independently of readiness. Routing and
// endpoint startup can legitimately keep Run waiting on the API. Once
// started, the policy loop must keep making attempts even while fenced.
func (w *Watcher) Live() bool {
	last := w.progress.Load()
	return last == nil || time.Since(*last) < ProgressTimeout
}

func (w *Watcher) Run(ctx context.Context) error {
	defer w.attachment.Store(nil)
	previousFailed := false
	stateLost := false
	batch := time.NewTicker(refreshBatch)
	defer batch.Stop()
	for {
		now := time.Now()
		w.progress.Store(&now)
		due := time.Since(w.stats.LastSuccess) >= refreshInterval || previousFailed
		select {
		case <-w.changed:
			due = true
		default:
		}
		if due || w.AttachmentEpoch() == 0 {
			err := w.reconcile(ctx)
			// A lost hook or pin can persist across every refresh. Try a
			// complete publication after withdrawal before handing recovery
			// to kubelet. Startup rebuilds the hooks before starting the GC.
			lost := w.proxy && errors.Is(err, loader.ErrNativeServiceState)
			if lost {
				w.stats.StateErrors++
			}
			if err != nil {
				w.stats.Failures++
				if ctx.Err() == nil && !previousFailed {
					w.logger.Error(err, "Service policy refresh failed", "kernelLease", policyLease)
				}
				previousFailed = true
			} else {
				w.stats.Successes++
				if w.stats.LastSuccess.IsZero() {
					close(w.ready)
				} else if previousFailed {
					w.stats.Recoveries++
					w.logger.Info("Service policy refresh recovered", "sinceLastRefresh", time.Since(w.stats.LastSuccess))
				}
				previousFailed = false
				w.stats.LastSuccess = time.Now()
			}
			snapshot := w.stats
			w.publishedStats.Store(&snapshot)
			if lost && stateLost && ctx.Err() == nil {
				return fmt.Errorf("restart required after repeated Service state loss: %w", err)
			}
			stateLost = lost
		}
		select {
		case <-ctx.Done():
			return nil
		case <-batch.C:
		}
	}
}

type datapathEpoch struct {
	routing, endpoints uint64
}

// A continuous run of successful publications has one nonzero start time.
// An ADD spanning even a brief fence must retry against fresh API state.
type attachmentWindow struct {
	since, until uint64
	datapath     datapathEpoch
}

func (w *Watcher) AttachmentEpoch() uint64 {
	window := w.attachment.Load()
	if window == nil || window.datapath != w.datapath() {
		return 0
	}
	// Local probes can block on a concurrent reconciliation. Allow a renewal
	// of the same interval but never return a withdrawn or superseded one.
	active := w.attachment.Load()
	if active == nil || active.since != window.since || active.datapath != window.datapath || !active.current() {
		return 0
	}
	return window.since
}

func (window *attachmentWindow) current() bool {
	var now unix.Timespec
	return unix.ClockGettime(unix.CLOCK_BOOTTIME, &now) == nil && uint64(now.Nano()) < window.until
}

func (w *Watcher) reconcile(ctx context.Context) error {
	if err := w.refresh(ctx); err != nil {
		w.attachment.Store(nil)
		if ctx.Err() != nil || w.fenced {
			return err
		}
		// Never reuse the expired read context for local enforcement.
		// Attempt every withdrawal even if one of the kernel updates fails.
		w.installed = false
		w.stats.Withdrawals++
		var withdrawErr error
		if w.replaceDirect != nil {
			withdrawErr = w.replaceDirect(nil, 0)
		}
		closeCtx, cancel := context.WithTimeout(ctx, refreshTimeout)
		defer cancel()
		_, guardErr := w.guard.Replace(closeCtx, Policy{}, 0)
		if guardErr == nil {
			w.recordDecisions(nil)
		}
		withdrawErr = errors.Join(withdrawErr, guardErr, w.replaceDNS(nil))
		if w.heartbeat != nil {
			withdrawErr = errors.Join(withdrawErr, w.heartbeat.Withdraw(closeCtx))
		}
		w.fenced = withdrawErr == nil
		if withdrawErr != nil {
			w.stats.WithdrawalErrors++
			return errors.Join(err, fmt.Errorf("withdraw worker policy: %w", withdrawErr))
		}
		w.logger.Info("worker policy withdrawn", "reason", err.Error())
		return err
	}
	return nil
}

func (w *Watcher) refresh(ctx context.Context) error {
	epoch := w.datapath()
	if epoch.routing == 0 || epoch.endpoints == 0 {
		return errors.New("worker routing or endpoint state unavailable")
	}
	// Even a loss repaired between two polls requires withdrawal and a
	// complete publication. A normal lease renewal cannot bridge it.
	previous := w.attachment.Load()
	if previous != nil && previous.datapath != epoch {
		return errors.New("worker datapath replaced since policy publication")
	}
	readCtx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	began := time.Now()
	var started unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &started); err != nil {
		return fmt.Errorf("read direct Pod policy clock: %w", err)
	}
	input, err := w.read(readCtx)
	var retry *retryableSnapshotRead
	if w.proxy && errors.As(err, &retry) {
		// Invalidate outstanding ADDs immediately. The current kernel
		// snapshot keeps only its existing deadline while we retry once
		// within the original timeout. Never renew from a partial read.
		w.attachment.Store(nil)
		previous = nil
		if end, ok := readCtx.Deadline(); ok && time.Until(end) <= retry.delay {
			return err
		}
		select {
		case <-readCtx.Done():
			return readCtx.Err()
		case <-time.After(retry.delay):
		}
		if readCtx.Err() != nil || w.datapath() != epoch {
			return fmt.Errorf("cannot retry interrupted Service policy read: %w", err)
		}
		w.stats.ReadRetries++
		input, err = w.read(readCtx)
	}
	if err != nil {
		return err
	}
	if err := readCtx.Err(); err != nil {
		return err
	}
	if w.heartbeat != nil {
		if err := w.heartbeat.Prepare(readCtx); err != nil {
			return fmt.Errorf("prepare worker policy heartbeat: %w", err)
		}
	}
	if w.datapath() != epoch {
		return errors.New("worker datapath changed during policy read")
	}
	w.fenced = false
	deadline := uint64(started.Nano()) + uint64(policyLease)
	if err := w.apply(readCtx, input, deadline); err != nil {
		return err
	}
	if w.replaceDirect != nil {
		if err := w.replaceDirect(directPodIdentities(input), deadline); err != nil {
			return fmt.Errorf("publish direct Pod policy: %w", err)
		}
	}
	if err := readCtx.Err(); err != nil {
		return err
	}
	if w.datapath() != epoch {
		return errors.New("worker datapath changed during policy publication")
	}
	if w.heartbeat != nil {
		if err := w.heartbeat.Renew(readCtx, began); err != nil {
			return fmt.Errorf("publish worker policy heartbeat: %w", err)
		}
	}
	if err := readCtx.Err(); err != nil {
		return err
	}
	if w.datapath() != epoch {
		return errors.New("worker datapath changed during heartbeat")
	}
	since := uint64(started.Nano())
	// The datapath was checked just above and matched previous at entry.
	// Only the deadline still needs checking to preserve continuity.
	if previous != nil && previous.current() {
		since = previous.since
	}
	w.attachment.Store(&attachmentWindow{since: since, until: uint64(started.Nano()) + uint64(policyhealth.Duration), datapath: epoch})
	return nil
}

func (w *Watcher) apply(ctx context.Context, input policyInputs, deadline uint64) error {
	tenants, namespaces, services, slices, pods := input.tenants, input.namespaces, input.services, input.slices, input.pods
	var allocations map[string]*networkingv1.IPAddress
	if input.addresses != nil {
		allocations = indexAddressAllocations(input.addresses)
	}
	local := w.localPods()
	decisions := make(map[types.NamespacedName]serviceDecision)
	workloads := indexVClusterWorkloads(input)
	var observed serviceObservations
	policies := compile(w.serviceCIDR, tenants, namespaces, services, slices, pods, local, workloads, decisions, &observed)
	dns := CompileDNS(w.serviceCIDR, tenants, namespaces, services, slices, pods, local)
	servicesByIP, _, _ := indexServices(services)
	tenantsByName, _ := indexOwnership(tenants, nil)
	policies = bindAllocations(policies, servicesByIP, tenantsByName, allocations)
	dns.Policies = bindAllocations(dns.Policies, servicesByIP, tenantsByName, allocations)
	combined := append(policies, dns.Policies...)
	bindLocalBackends(combined, local)
	if w.proxy {
		restrictProxyBackends(combined, servicesByIP, decisions)
	}
	// append may have copied the policy structs. Use the filtered slice
	// headers for both the decision log and the DNS transition below.
	policies = combined[:len(policies)]
	bound := make(map[string]struct{})
	for _, policy := range policies {
		for _, backend := range policy.Backends {
			bound[backend.VIP.String()] = struct{}{}
		}
	}
	for name, decision := range decisions {
		if decision.reason == "" {
			decision.reason = "granted"
			if _, ok := bound[decision.vip]; !ok {
				decision.reason = "unverified_vip_allocation"
			}
			decisions[name] = decision
		}
	}
	next := compileEgress(tenants, namespaces, pods, local, workloads)
	next.Services = combined
	next.observed = observed
	if w.proxy {
		next.host = compileHostProxy(w.serviceCIDR, input)
		bindLocalHostBackends(next.host, local)
		next.nodeIPs = input.nodeIPs
	}
	dnsChanged := !w.installed || !reflect.DeepEqual(w.lastDNS, dns.Backends)
	if !dnsChanged && reflect.DeepEqual(w.last, next) {
		if err := w.guard.Renew(ctx, next.Sources, deadline); err != nil {
			return fmt.Errorf("renew Service policy lease: %w", err)
		}
		w.recordDecisions(decisions)
		return nil
	}
	if dnsChanged {
		// Remove prior shared grants before changing TC backend identities.
		if w.installed && len(w.lastDNS) != 0 {
			next.Services = policies
			if _, err := w.guard.Replace(ctx, next, deadline); err != nil {
				return err
			}
			next.Services = combined
		}
		if err := w.replaceDNS(dns.Backends); err != nil {
			return fmt.Errorf("replace route permissions for CoreDNS backends: %w", err)
		}
	}
	exhausted, err := w.guard.Replace(ctx, next, deadline)
	if err != nil {
		return err
	}
	for vip := range exhausted {
		if _, known := w.exhausted[vip]; !known {
			w.logger.Info("Service VIP withheld", "vip", vip, "reason", "service_generation_exhausted")
		}
	}
	w.exhausted = exhausted
	w.installed = true
	w.last = next
	w.lastDNS = dns.Backends
	w.recordDecisions(decisions)
	return nil
}

func (w *Watcher) recordDecisions(decisions map[types.NamespacedName]serviceDecision) {
	summary := serviceDecisionSummary{discovered: len(decisions), withdrawals: w.summary.withdrawals, rejected: make(map[string]int)}
	for name, decision := range decisions {
		if _, exhausted := w.exhausted[decision.vip]; exhausted && decision.reason == "granted" {
			decision.reason = "service_generation_exhausted"
			decisions[name] = decision
		}
		switch decision.reason {
		case "granted":
			summary.granted++
		case "outside_tenant_policy", "no_local_sources":
			summary.skipped++
		default:
			summary.rejected[decision.reason]++
		}
	}
	for name, previous := range w.decisions {
		if current := decisions[name]; previous.reason == "granted" && current.reason != "granted" {
			reason := current.reason
			if reason == "" {
				reason = "service_absent"
				if decisions == nil {
					reason = "worker_fenced"
				}
			}
			w.logger.Info("Service policy withdrawn", "namespace", name.Namespace, "service", name.Name,
				"tenant", previous.tenant, "vip", previous.vip, "reason", reason)
			summary.withdrawals++
		}
	}
	for name, current := range decisions {
		if current != w.decisions[name] && current.reason != "outside_tenant_policy" && current.reason != "no_local_sources" {
			w.logger.Info("Service policy decision", "namespace", name.Namespace, "service", name.Name,
				"tenant", current.tenant, "vip", current.vip, "reason", current.reason)
		}
	}
	if !reflect.DeepEqual(summary, w.summary) {
		w.logger.Info("Service policy summary", "discovered", summary.discovered, "granted", summary.granted,
			"skipped", summary.skipped, "rejected", summary.discovered-summary.granted-summary.skipped,
			"rejectedByReason", summary.rejected, "withdrawals", summary.withdrawals)
		w.summary = summary
	}
	w.decisions = decisions
}
