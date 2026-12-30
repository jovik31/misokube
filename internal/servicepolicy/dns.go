package servicepolicy

import (
	"net/netip"
	"slices"

	misokubev1 "github/misokube/pkg/api/misokube.com/v1"
	"github/misokube/pkg/tenantmeta"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const (
	coreDNSServiceAccount = "coredns"
	apiNamespace          = "default"
	apiService            = "kubernetes"
	dnsPort               = 53
	apiFrontendPort       = 443
)

// DNSPolicy separates the routed Service grants from verified CoreDNS Pod
// identities used at the veth and VXLAN hooks.
type DNSPolicy struct {
	Policies []TenantPolicy
	Backends []netip.Addr
}

// CompileDNS allows verified managed Pods to use the standard CoreDNS Service
// and allows CoreDNS itself to initialize through the Kubernetes API Service.
// The API grant includes verified CoreDNS endpoints that are still unready.
func CompileDNS(
	serviceCIDR netip.Prefix,
	tenants []*misokubev1.Tenant,
	namespaces []*corev1.Namespace,
	services []*corev1.Service,
	endpointSlices []*discoveryv1.EndpointSlice,
	pods []*corev1.Pod,
	localPods []LocalPod,
) DNSPolicy {
	byTenant, byNamespace := indexOwnership(tenants, namespaces)
	if !liveNamespace(byNamespace[tenantmeta.CoreDNSNamespace]) {
		return DNSPolicy{}
	}
	dnsKey := types.NamespacedName{Namespace: tenantmeta.CoreDNSNamespace, Name: tenantmeta.CoreDNSServiceName}
	apiKey := types.NamespacedName{Namespace: apiNamespace, Name: apiService}
	byIP, byUID, byName := indexServices(services)
	dns := byName[dnsKey]
	dnsVIP, ok := infrastructureVIP(dns, serviceCIDR, byIP, byUID)
	if !ok || dns.Spec.Selector[tenantmeta.CoreDNSPodLabel] != tenantmeta.CoreDNSServiceName || !hasDNSPorts(dns.Spec.Ports) {
		return DNSPolicy{}
	}

	podsByUID, podsByIP := indexPods(pods)
	slicesByService := indexEndpointSlices(endpointSlices)
	dnsSlices := slicesByService[dnsKey]
	verifiedDNS := dnsEndpointPods(dns, dnsSlices, podsByUID, podsByIP)
	if len(verifiedDNS) == 0 {
		return DNSPolicy{}
	}

	dnsRows := map[Backend]struct{}{}
	backends, _ := serviceBackends(dns, dnsVIP, dnsSlices, podsByUID, podsByIP)
	for _, backend := range backends {
		if backend.Port == dnsPort && backend.TargetPort == dnsPort {
			dnsRows[backend] = struct{}{}
		}
	}
	dnsGrant := TenantPolicy{Tenant: "kube-system/kube-dns"}
	for backend := range dnsRows {
		dnsGrant.Backends = append(dnsGrant.Backends, backend)
	}
	apiGrant := TenantPolicy{Tenant: "kube-system/coredns-to-apiserver"}
	api := byName[apiKey]
	if apiVIP, valid := infrastructureVIP(api, serviceCIDR, byIP, byUID); valid && liveNamespace(byNamespace[apiNamespace]) {
		apiGrant.Backends = apiBackends(api, apiVIP, serviceCIDR, slicesByService[apiKey], pods)
	}
	for source, pod := range verifiedLocalPods(localPods, podsByUID, podsByIP) {
		ns := byNamespace[pod.Namespace]
		if !liveNamespace(ns) {
			continue
		}
		owner, err := tenantmeta.BoundTenant(ns)
		if err != nil {
			continue
		}
		tenant := tenantOf(ns, byTenant)
		_, registered := ns.Annotations[tenantmeta.VClusterAnnotation]
		native := !registered && (owner == tenantmeta.DefaultTenant || tenant != "")
		optedIn := registered && tenant != "" && tenantmeta.RegisteredVCluster(ns) == tenant &&
			ns.Annotations[tenantmeta.AllowHostDNSAnnotation] == "true"
		if native || optedIn {
			dnsGrant.Sources = append(dnsGrant.Sources, source)
		}
		if verifiedDNS[source.IP] == pod {
			apiGrant.Sources = append(apiGrant.Sources, source)
		}
	}

	var policy DNSPolicy
	for _, grant := range []TenantPolicy{dnsGrant, apiGrant} {
		if len(grant.Sources) != 0 && len(grant.Backends) != 0 {
			for i := range grant.Backends {
				grant.Backends[i].infrastructure = true
			}
			grant.sort()
			policy.Policies = append(policy.Policies, grant)
		}
	}
	for ip := range verifiedDNS {
		policy.Backends = append(policy.Backends, ip)
	}
	slices.SortFunc(policy.Backends, netip.Addr.Compare)
	return policy
}

func infrastructureVIP(service *corev1.Service, serviceCIDR netip.Prefix,
	byIP map[netip.Addr]*corev1.Service, byUID map[types.UID]*corev1.Service,
) (netip.Addr, bool) {
	ip, valid := ipv4ClusterIP(service)
	if !valid || !serviceCIDR.Contains(ip) || byIP[ip] != service || byUID[service.UID] != service {
		return netip.Addr{}, false
	}
	return ip, true
}

func hasDNSPorts(ports []corev1.ServicePort) bool {
	var tcp, udp bool
	for _, port := range ports {
		if port.Port == dnsPort {
			switch port.Protocol {
			case "", corev1.ProtocolTCP:
				tcp = true
			case corev1.ProtocolUDP:
				udp = true
			}
		}
	}
	return tcp && udp
}

func dnsEndpointPods(dns *corev1.Service, endpointSlices []*discoveryv1.EndpointSlice,
	podsByUID map[types.UID]*corev1.Pod, podsByIP map[netip.Addr]*corev1.Pod,
) map[netip.Addr]*corev1.Pod {
	selector := labels.SelectorFromSet(dns.Spec.Selector)
	verified := map[netip.Addr]*corev1.Pod{}
	for _, slice := range endpointSlices {
		if !serviceOwnsSlice(dns, slice) {
			return nil
		}
		for _, endpoint := range slice.Endpoints {
			if terminatingEndpoint(endpoint) {
				continue
			}
			pod, ip := endpointPod(dns.Namespace, selector, endpoint, podsByUID, podsByIP)
			if pod == nil || pod.Spec.ServiceAccountName != coreDNSServiceAccount {
				return nil
			}
			verified[ip] = pod
		}
	}
	return verified
}

func apiBackends(service *corev1.Service, vip netip.Addr, serviceCIDR netip.Prefix,
	endpointSlices []*discoveryv1.EndpointSlice, pods []*corev1.Pod,
) []Backend {
	// Kubernetes publishes the bootstrap Service and a single same-named
	// EndpointSlice directly from the apiserver endpoint reconciler.
	if len(service.Spec.Selector) != 0 || len(service.Spec.Ports) != 1 ||
		service.Labels["provider"] != "kubernetes" || service.Labels["component"] != "apiserver" || len(endpointSlices) != 1 {
		return nil
	}
	port := service.Spec.Ports[0]
	if port.Name != "https" || port.Port != apiFrontendPort || port.Protocol != corev1.ProtocolTCP ||
		port.TargetPort.Type != intstr.Int || !validPort(port.TargetPort.IntVal) {
		return nil
	}
	slice := endpointSlices[0]
	if slice.Name != apiService || slice.AddressType != discoveryv1.AddressTypeIPv4 || slice.DeletionTimestamp != nil ||
		len(slice.OwnerReferences) != 0 || slice.Labels[discoveryv1.LabelManagedBy] != "" || len(slice.Ports) != 1 {
		return nil
	}
	backendPort := slice.Ports[0]
	if backendPort.Name == nil || *backendPort.Name != port.Name || backendPort.Protocol == nil ||
		*backendPort.Protocol != port.Protocol || backendPort.Port == nil || *backendPort.Port != port.TargetPort.IntVal {
		return nil
	}
	workloadIPs := map[netip.Addr]struct{}{}
	for _, pod := range pods {
		if pod == nil || pod.Spec.HostNetwork {
			continue
		}
		if ip, ok := ipv4(pod.Status.PodIP); ok {
			workloadIPs[ip] = struct{}{}
		}
		for _, address := range pod.Status.PodIPs {
			if ip, ok := ipv4(address.IP); ok {
				workloadIPs[ip] = struct{}{}
			}
		}
	}
	var backends []Backend
	seen := map[netip.Addr]bool{}
	for _, endpoint := range slice.Endpoints {
		if !readyEndpoint(endpoint) {
			continue
		}
		if endpoint.TargetRef != nil || len(endpoint.Addresses) != 1 {
			return nil
		}
		ip, valid := ipv4(endpoint.Addresses[0])
		_, workload := workloadIPs[ip]
		if !valid || workload || serviceCIDR.Contains(ip) {
			return nil
		}
		if !seen[ip] {
			seen[ip] = true
			backends = append(backends, Backend{VIP: vip, Protocol: corev1.ProtocolTCP, Port: apiFrontendPort,
				IP: ip, TargetPort: uint16(*backendPort.Port)})
		}
	}
	return backends
}
