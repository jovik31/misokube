package servicepolicy

import (
	"cmp"
	"net/netip"
	"slices"

	misokubev1 "github/misokube/pkg/api/misokube.com/v1"
	"github/misokube/pkg/tenantmeta"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const namespaceTenantLabel = tenantmeta.NamespaceTenantLabel

// LocalPod identifies a Pod whose host veth is managed by the local CNI.
type LocalPod struct {
	IP      netip.Addr
	IfIndex int
	IfName  string
	UID     types.UID
}

// Source binds a local Pod IP to its ingress interface.
type Source struct {
	IfIndex int
	IfName  string
	IP      netip.Addr
}

// Backend binds an original Service tuple to a permitted translated endpoint.
type Backend struct {
	VIP             netip.Addr
	Protocol        corev1.Protocol
	Port            uint16
	IP              netip.Addr
	TargetPort      uint16
	PodUID          types.UID
	localIfIndex    int
	localIfName     string
	allocation      allocationIdentity
	affinitySeconds uint32
	// Set only by the verified DNS and registered vCluster API grants.
	// It affects quota admission, never which sources may reach this backend.
	infrastructure bool
}

// TenantPolicy pairs local sources with the Service backends they may reach.
type TenantPolicy struct {
	Tenant   string
	Sources  []Source
	Backends []Backend
}

type serviceDecision struct {
	tenant string
	vip    string
	reason string
}

// serviceObservations supplies attribution for packets already denied by the
// Service guard. Its VIP catalog includes Services without local grants.
type serviceObservations struct {
	vips    []netip.Addr
	owned   map[string][]netip.Addr
	sources map[string][]Source
}

// Compile compiles grants from the current informer and local CNI snapshots.
// Namespace labels and EndpointSlice writes are administrator-controlled.
// The dataplane checks both the original and the translated tuples.
func Compile(
	serviceCIDR netip.Prefix,
	tenants []*misokubev1.Tenant,
	namespaces []*corev1.Namespace,
	services []*corev1.Service,
	endpointSlices []*discoveryv1.EndpointSlice,
	pods []*corev1.Pod,
	localPods []LocalPod,
) []TenantPolicy {
	return compile(serviceCIDR, tenants, namespaces, services, endpointSlices, pods, localPods, vclusterWorkloads{}, nil, nil)
}

func compile(
	serviceCIDR netip.Prefix,
	tenants []*misokubev1.Tenant,
	namespaces []*corev1.Namespace,
	services []*corev1.Service,
	endpointSlices []*discoveryv1.EndpointSlice,
	pods []*corev1.Pod,
	localPods []LocalPod,
	workloads vclusterWorkloads,
	decisions map[types.NamespacedName]serviceDecision,
	observed *serviceObservations,
) []TenantPolicy {
	if !serviceCIDR.IsValid() || !serviceCIDR.Addr().Is4() {
		return nil
	}

	byTenant, byNamespace := indexOwnership(tenants, namespaces)
	podsByUID, podsByIP := indexPods(pods)
	sources := map[string]map[Source]struct{}{}
	for source, pod := range verifiedLocalPods(localPods, podsByUID, podsByIP) {
		tenant := tenantOf(byNamespace[pod.Namespace], byTenant)
		if tenant == "" {
			continue
		}
		if sources[tenant] == nil {
			sources[tenant] = make(map[Source]struct{})
		}
		sources[tenant][source] = struct{}{}
	}

	servicesByIP, servicesByUID, servicesByName := indexServices(services)
	if observed != nil {
		observed.owned = make(map[string][]netip.Addr)
		observed.sources = make(map[string][]Source)
		for vip, service := range servicesByIP {
			if service != nil && service.DeletionTimestamp == nil && service.UID != "" && serviceCIDR.Contains(vip) {
				observed.vips = append(observed.vips, vip)
			}
		}
		slices.SortFunc(observed.vips, netip.Addr.Compare)
		for tenant, items := range sources {
			for source := range items {
				observed.sources[tenant] = append(observed.sources[tenant], source)
			}
			slices.SortFunc(observed.sources[tenant], compareSources)
		}
	}
	slicesByService := indexEndpointSlices(endpointSlices)
	backends := map[string]map[Backend]struct{}{}
	for _, service := range services {
		if service == nil {
			continue
		}
		namespace := byNamespace[service.Namespace]
		tenant := tenantOf(namespace, byTenant)
		name := types.NamespacedName{Namespace: service.Namespace, Name: service.Name}
		if tenant == "" {
			if decisions != nil {
				reason := "outside_tenant_policy"
				if namespace != nil && namespace.Name != "kube-system" &&
					(namespace.Labels[namespaceTenantLabel] != "" || namespace.Annotations[tenantmeta.VClusterAnnotation] != "") {
					reason = "unverified_tenant_binding"
				}
				decisions[name] = serviceDecision{vip: service.Spec.ClusterIP, reason: reason}
			}
			continue
		}
		vip, parsed := ipv4ClusterIP(service)
		virtualAPI := tenantmeta.RegisteredVCluster(namespace) == service.Name
		if virtualAPI {
			vip, parsed = vclusterAPIVIP(service, tenant)
		}
		var rows []Backend
		var reason string
		switch {
		case !parsed || !serviceCIDR.Contains(vip):
			reason = "unsupported_frontend"
		case servicesByIP[vip] != service || servicesByUID[service.UID] != service || servicesByName[name] != service:
			reason = "ambiguous_service_identity"
		default:
			if observed != nil {
				observed.owned[tenant] = append(observed.owned[tenant], vip)
			}
			if len(sources[tenant]) == 0 {
				reason = "no_local_sources"
				break
			}
			rows, reason = serviceBackends(service, vip, slicesByService[name], podsByUID, podsByIP)
			if virtualAPI && len(rows) != 0 {
				rows, reason = workloads.verifyVClusterAPIBackends(rows, podsByUID, tenant)
			}
		}
		if decisions != nil {
			decisions[name] = serviceDecision{tenant: tenant, vip: service.Spec.ClusterIP, reason: reason}
		}
		if len(rows) == 0 {
			continue
		}
		if backends[tenant] == nil {
			backends[tenant] = make(map[Backend]struct{})
		}
		for _, row := range rows {
			// A registered API reaches here only after verifying the live
			// control plane of every selected HTTPS endpoint.
			row.infrastructure = virtualAPI
			backends[tenant][row] = struct{}{}
		}
	}
	if observed != nil {
		for tenant, vips := range observed.owned {
			slices.SortFunc(vips, netip.Addr.Compare)
			observed.owned[tenant] = slices.Compact(vips)
		}
	}

	var policies []TenantPolicy
	for tenant, rows := range backends {
		policy := TenantPolicy{Tenant: tenant}
		for source := range sources[tenant] {
			policy.Sources = append(policy.Sources, source)
		}
		for row := range rows {
			policy.Backends = append(policy.Backends, row)
		}
		policy.sort()
		policies = append(policies, policy)
	}
	slices.SortFunc(policies, func(a, b TenantPolicy) int { return cmp.Compare(a.Tenant, b.Tenant) })
	return policies
}

func (policy *TenantPolicy) sort() {
	slices.SortFunc(policy.Sources, compareSources)
	slices.SortFunc(policy.Backends, func(a, b Backend) int {
		return cmp.Or(a.VIP.Compare(b.VIP), cmp.Compare(a.Protocol, b.Protocol),
			cmp.Compare(a.Port, b.Port), a.IP.Compare(b.IP), cmp.Compare(a.TargetPort, b.TargetPort))
	})
}

func compareSources(a, b Source) int {
	return cmp.Or(cmp.Compare(a.IfIndex, b.IfIndex), a.IP.Compare(b.IP))
}

func indexOwnership(tenants []*misokubev1.Tenant, namespaces []*corev1.Namespace) (map[string]*misokubev1.Tenant, map[string]*corev1.Namespace) {
	byTenant := make(map[string]*misokubev1.Tenant, len(tenants))
	for _, tenant := range tenants {
		if tenant != nil {
			indexUnique(byTenant, tenant.Name, tenant)
		}
	}
	byNamespace := make(map[string]*corev1.Namespace, len(namespaces))
	for _, namespace := range namespaces {
		if namespace != nil {
			indexUnique(byNamespace, namespace.Name, namespace)
		}
	}
	return byTenant, byNamespace
}

func verifiedLocalPods(localPods []LocalPod, podsByUID map[types.UID]*corev1.Pod, podsByIP map[netip.Addr]*corev1.Pod) map[Source]*corev1.Pod {
	localByIP := map[netip.Addr]LocalPod{}
	localByInterface := map[int]LocalPod{}
	for _, pod := range localPods {
		indexUnique(localByIP, pod.IP, pod)
		indexUnique(localByInterface, pod.IfIndex, pod)
	}
	verified := map[Source]*corev1.Pod{}
	for _, local := range localPods {
		pod := podsByUID[local.UID]
		if !usablePod(pod) || local.IfIndex <= 0 || podsByIP[local.IP] != pod ||
			localByIP[local.IP] != local || localByInterface[local.IfIndex] != local {
			continue
		}
		verified[Source{IfIndex: local.IfIndex, IfName: local.IfName, IP: local.IP}] = pod
	}
	return verified
}

func indexEndpointSlices(endpointSlices []*discoveryv1.EndpointSlice) map[types.NamespacedName][]*discoveryv1.EndpointSlice {
	byService := map[types.NamespacedName][]*discoveryv1.EndpointSlice{}
	for _, slice := range endpointSlices {
		if slice != nil {
			name := types.NamespacedName{Namespace: slice.Namespace, Name: slice.Labels[discoveryv1.LabelServiceName]}
			byService[name] = append(byService[name], slice)
		}
	}
	return byService
}

func indexPods(pods []*corev1.Pod) (map[types.UID]*corev1.Pod, map[netip.Addr]*corev1.Pod) {
	byUID := map[types.UID]*corev1.Pod{}
	byIP := map[netip.Addr]*corev1.Pod{}
	for _, pod := range pods {
		if pod == nil || pod.UID == "" {
			continue
		}
		indexUnique(byUID, pod.UID, pod)
		if ip, ok := ipv4(pod.Status.PodIP); ok {
			indexUnique(byIP, ip, pod)
		}
		for _, address := range pod.Status.PodIPs {
			if ip, ok := ipv4(address.IP); ok {
				indexUnique(byIP, ip, pod)
			}
		}
	}
	return byUID, byIP
}

func indexServices(services []*corev1.Service) (
	map[netip.Addr]*corev1.Service,
	map[types.UID]*corev1.Service,
	map[types.NamespacedName]*corev1.Service,
) {
	byIP := map[netip.Addr]*corev1.Service{}
	byUID := map[types.UID]*corev1.Service{}
	byName := map[types.NamespacedName]*corev1.Service{}
	for _, service := range services {
		if service == nil {
			continue
		}
		if service.UID != "" {
			indexUnique(byUID, service.UID, service)
		}
		key := types.NamespacedName{Namespace: service.Namespace, Name: service.Name}
		indexUnique(byName, key, service)
		if ip, ok := ipv4(service.Spec.ClusterIP); ok {
			indexUnique(byIP, ip, service)
		}
		for _, address := range service.Spec.ClusterIPs {
			if ip, ok := ipv4(address); ok {
				indexUnique(byIP, ip, service)
			}
		}
	}
	return byIP, byUID, byName
}

// indexUnique stores the zero value for ambiguous identities, even if later
// records agree with one of the conflicting owners.
func indexUnique[K, V comparable](index map[K]V, key K, value V) {
	if previous, exists := index[key]; exists && previous != value {
		var zero V
		index[key] = zero
		return
	}
	index[key] = value
}

func tenantOf(namespace *corev1.Namespace, tenants map[string]*misokubev1.Tenant) string {
	if !liveNamespace(namespace) || namespace.Name == "kube-system" {
		return ""
	}
	tenant, err := tenantmeta.BoundTenant(namespace)
	if err != nil || tenant == "" || tenant == tenantmeta.DefaultTenant {
		return ""
	}
	if resource := tenants[tenant]; resource == nil || resource.DeletionTimestamp != nil {
		return ""
	}
	return tenant
}

func liveNamespace(namespace *corev1.Namespace) bool {
	return namespace != nil && namespace.Name != "" && namespace.DeletionTimestamp == nil &&
		namespace.Status.Phase != corev1.NamespaceTerminating
}

func usablePod(pod *corev1.Pod) bool {
	return pod != nil && pod.Name != "" && !pod.Spec.HostNetwork && pod.DeletionTimestamp == nil &&
		pod.Status.Phase != corev1.PodFailed && pod.Status.Phase != corev1.PodSucceeded &&
		tenantmeta.ValidatePodMetadata(pod) == nil
}

func ipv4(value string) (netip.Addr, bool) {
	ip, err := netip.ParseAddr(value)
	return ip, err == nil && ip.Is4() && ip.IsGlobalUnicast()
}

func ipv4ClusterIP(service *corev1.Service) (netip.Addr, bool) {
	if service == nil || (service.Spec.Type != "" && service.Spec.Type != corev1.ServiceTypeClusterIP) {
		return netip.Addr{}, false
	}
	return serviceIPv4(service)
}

func serviceIPv4(service *corev1.Service) (netip.Addr, bool) {
	if service == nil || service.Name == "" || service.DeletionTimestamp != nil {
		return netip.Addr{}, false
	}
	spec := service.Spec
	if len(spec.ExternalIPs) != 0 ||
		len(spec.ClusterIPs) > 1 || (len(spec.ClusterIPs) == 1 && spec.ClusterIPs[0] != spec.ClusterIP) ||
		len(spec.IPFamilies) > 1 || (len(spec.IPFamilies) == 1 && spec.IPFamilies[0] != corev1.IPv4Protocol) {
		return netip.Addr{}, false
	}
	return ipv4(spec.ClusterIP)
}

// The registered vCluster API can also be backed by a NodePort. Only its VIP
// is eligible for a Service policy grant.
func vclusterAPIVIP(service *corev1.Service, release string) (netip.Addr, bool) {
	if service.Spec.Selector["app"] != "vcluster" || service.Spec.Selector["release"] != release {
		return netip.Addr{}, false
	}
	if service.Spec.Type == corev1.ServiceTypeNodePort {
		return serviceIPv4(service)
	}
	return ipv4ClusterIP(service)
}

func (workloads vclusterWorkloads) verifyVClusterAPIBackends(rows []Backend, pods map[types.UID]*corev1.Pod, release string) ([]Backend, string) {
	rows = slices.DeleteFunc(rows, func(row Backend) bool {
		return row.Port != apiFrontendPort || row.Protocol != corev1.ProtocolTCP
	})
	if len(rows) == 0 {
		return nil, "missing_vcluster_https_backend"
	}
	for _, row := range rows {
		if controller, _ := workloads.controlPlaneTemplates(pods[row.PodUID], release); controller == nil {
			return nil, "unverified_vcluster_api_backend"
		}
	}
	return rows, ""
}

func serviceBackends(
	service *corev1.Service,
	vip netip.Addr,
	endpointSlices []*discoveryv1.EndpointSlice,
	podsByUID map[types.UID]*corev1.Pod,
	podsByIP map[netip.Addr]*corev1.Pod,
) ([]Backend, string) {
	spec := service.Spec
	if len(spec.Selector) == 0 {
		return nil, "missing_selector"
	}
	ports := make(map[string]corev1.ServicePort, len(spec.Ports))
	frontends := make(map[struct {
		protocol corev1.Protocol
		port     int32
	}]struct{}, len(spec.Ports))
	for _, port := range spec.Ports {
		if port.Protocol == "" {
			port.Protocol = corev1.ProtocolTCP
		}
		if !supportedProtocol(port.Protocol) || !validPort(port.Port) || (port.Name == "" && len(spec.Ports) != 1) {
			return nil, "invalid_service_ports"
		}
		if _, exists := ports[port.Name]; exists {
			return nil, "invalid_service_ports"
		}
		frontend := struct {
			protocol corev1.Protocol
			port     int32
		}{port.Protocol, port.Port}
		if _, exists := frontends[frontend]; exists {
			return nil, "invalid_service_ports"
		}
		ports[port.Name] = port
		frontends[frontend] = struct{}{}
	}
	if len(ports) == 0 {
		return nil, "invalid_service_ports"
	}

	selector := labels.SelectorFromSet(spec.Selector)
	var backends []Backend
	for _, slice := range endpointSlices {
		// The Service label is what joins a slice to kube-proxy. Unexpected
		// ownership or conflicting slice data invalidates this Service's grants.
		if !serviceOwnsSlice(service, slice) {
			return nil, "invalid_endpointslice_ownership"
		}
		for _, endpoint := range slice.Endpoints {
			if !readyEndpoint(endpoint) {
				continue
			}
			pod, ip := endpointPod(service.Namespace, selector, endpoint, podsByUID, podsByIP)
			if pod == nil {
				return nil, "unverified_endpoint_pod"
			}
			for _, endpointPort := range slice.Ports {
				if endpointPort.Name == nil || endpointPort.Port == nil || endpointPort.Protocol == nil {
					return nil, "invalid_endpoint_ports"
				}
				port, exists := ports[*endpointPort.Name]
				if !exists || port.Protocol != *endpointPort.Protocol || !validPort(*endpointPort.Port) ||
					resolveTargetPort(pod, port) != *endpointPort.Port {
					return nil, "invalid_endpoint_ports"
				}
				backends = append(backends, Backend{
					VIP: vip, Protocol: port.Protocol, Port: uint16(port.Port),
					IP: ip, TargetPort: uint16(*endpointPort.Port), PodUID: pod.UID,
				})
			}
		}
	}
	if len(backends) == 0 {
		return nil, "no_ready_backends"
	}
	return backends, ""
}

func serviceOwnsSlice(service *corev1.Service, slice *discoveryv1.EndpointSlice) bool {
	owner := metav1.GetControllerOfNoCopy(slice)
	return owner != nil && owner.UID == service.UID && owner.Kind == "Service" && owner.APIVersion == "v1" &&
		owner.Name == service.Name && slice.Labels[discoveryv1.LabelManagedBy] == "endpointslice-controller.k8s.io" &&
		slice.AddressType == discoveryv1.AddressTypeIPv4 && slice.DeletionTimestamp == nil
}

func readyEndpoint(endpoint discoveryv1.Endpoint) bool {
	return endpoint.Conditions.Ready != nil && *endpoint.Conditions.Ready && !terminatingEndpoint(endpoint)
}

func terminatingEndpoint(endpoint discoveryv1.Endpoint) bool {
	return endpoint.Conditions.Terminating != nil && *endpoint.Conditions.Terminating
}

func endpointPod(namespace string, selector labels.Selector, endpoint discoveryv1.Endpoint,
	podsByUID map[types.UID]*corev1.Pod, podsByIP map[netip.Addr]*corev1.Pod,
) (*corev1.Pod, netip.Addr) {
	ref := endpoint.TargetRef
	if ref == nil || ref.Kind != "Pod" || ref.Namespace != namespace || len(endpoint.Addresses) != 1 {
		return nil, netip.Addr{}
	}
	ip, valid := ipv4(endpoint.Addresses[0])
	pod := podsByUID[ref.UID]
	if !valid || !usablePod(pod) || pod.Namespace != namespace || pod.Name != ref.Name ||
		podsByIP[ip] != pod || !selector.Matches(labels.Set(pod.Labels)) {
		return nil, netip.Addr{}
	}
	return pod, ip
}

func supportedProtocol(protocol corev1.Protocol) bool {
	return protocol == corev1.ProtocolTCP || protocol == corev1.ProtocolUDP
}

func validPort(port int32) bool {
	return port > 0 && port <= 65535
}

func resolveTargetPort(pod *corev1.Pod, servicePort corev1.ServicePort) int32 {
	switch servicePort.TargetPort.Type {
	case intstr.Int:
		if servicePort.TargetPort.IntVal == 0 {
			return servicePort.Port
		}
		return servicePort.TargetPort.IntVal
	case intstr.String:
		for _, container := range pod.Spec.Containers {
			if target := containerPort(container, servicePort); target != 0 {
				return target
			}
		}
		for _, container := range pod.Spec.InitContainers {
			if container.RestartPolicy != nil && *container.RestartPolicy == corev1.ContainerRestartPolicyAlways {
				if target := containerPort(container, servicePort); target != 0 {
					return target
				}
			}
		}
	}
	return 0
}

func containerPort(container corev1.Container, servicePort corev1.ServicePort) int32 {
	for _, port := range container.Ports {
		protocol := port.Protocol
		if protocol == "" {
			protocol = corev1.ProtocolTCP
		}
		if port.Name == servicePort.TargetPort.StrVal && protocol == servicePort.Protocol {
			return port.ContainerPort
		}
	}
	return 0
}
