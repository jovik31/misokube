package servicepolicy

import (
	"net/netip"
	"slices"
	"strconv"
	"strings"

	misokubev1 "github/misokube/pkg/api/misokube.com/v1"
	"github/misokube/pkg/tenantmeta"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// Policy is the complete authorization snapshot for the managed IPv4 Linux path.
type Policy struct {
	Services     []TenantPolicy
	Sources      []Source
	LegacyEgress []Source
	HostAPI      []HostAPIClient
	sourceUIDs   map[Source]types.UID
	observed     serviceObservations
	host         hostProxyPolicy
	nodeIPs      []netip.Addr
}

type HostAPIClient struct {
	Source      Source
	Destination netip.AddrPort
}

type vclusterWorkloads struct {
	deployments  map[types.NamespacedName]*appsv1.Deployment
	replicaSets  map[types.UID]*appsv1.ReplicaSet
	statefulSets map[types.NamespacedName]*appsv1.StatefulSet
}

func indexVClusterWorkloads(input policyInputs) vclusterWorkloads {
	workloads := vclusterWorkloads{
		deployments:  make(map[types.NamespacedName]*appsv1.Deployment),
		replicaSets:  make(map[types.UID]*appsv1.ReplicaSet),
		statefulSets: make(map[types.NamespacedName]*appsv1.StatefulSet),
	}
	for _, deployment := range input.deployments {
		key := types.NamespacedName{Namespace: deployment.Namespace, Name: deployment.Name}
		indexUnique(workloads.deployments, key, deployment)
	}
	for _, replicaSet := range input.replicaSets {
		indexUnique(workloads.replicaSets, replicaSet.UID, replicaSet)
	}
	for _, statefulSet := range input.statefulSets {
		key := types.NamespacedName{Namespace: statefulSet.Namespace, Name: statefulSet.Name}
		indexUnique(workloads.statefulSets, key, statefulSet)
	}
	return workloads
}

// compileEgress preserves direct egress for infrastructure and enrolled
// native workloads. A registered
// vCluster only gets a direct host API route for its verified syncer Pod.
func compileEgress(tenants []*misokubev1.Tenant, namespaces []*corev1.Namespace, pods []*corev1.Pod,
	local []LocalPod, workloads vclusterWorkloads,
) Policy {
	byTenant, byNamespace := indexOwnership(tenants, namespaces)
	byUID, byIP := indexPods(pods)
	out := Policy{sourceUIDs: make(map[Source]types.UID)}
	for source, pod := range verifiedLocalPods(local, byUID, byIP) {
		namespace := byNamespace[pod.Namespace]
		owner, err := tenantmeta.BoundTenant(namespace)
		if !liveNamespace(namespace) || err != nil {
			continue
		}
		_, registered := namespace.Annotations[tenantmeta.VClusterAnnotation]
		if !registered {
			if owner == tenantmeta.DefaultTenant || tenantOf(namespace, byTenant) != "" {
				out.LegacyEgress = append(out.LegacyEgress, source)
			}
		} else if release := tenantmeta.RegisteredVCluster(namespace); release != "" && tenantOf(namespace, byTenant) == release {
			if endpoint := workloads.hostAPIEndpoint(pod, release); endpoint.IsValid() {
				out.HostAPI = append(out.HostAPI, HostAPIClient{Source: source, Destination: endpoint})
			}
		}
		out.Sources = append(out.Sources, source)
		out.sourceUIDs[source] = pod.UID
	}
	slices.SortFunc(out.Sources, compareSources)
	slices.SortFunc(out.LegacyEgress, compareSources)
	slices.SortFunc(out.HostAPI, func(a, b HostAPIClient) int { return compareSources(a.Source, b.Source) })
	return out
}

// controlPlaneTemplates checks the live controller chain of the native Pod.
// The second template is present for Deployment-backed releases.
func (workloads vclusterWorkloads) controlPlaneTemplates(pod *corev1.Pod, release string) (controller, replica *corev1.PodSpec) {
	if pod == nil {
		return nil, nil
	}
	if _, synced := pod.Labels["vcluster.loft.sh/managed-by"]; synced {
		return nil, nil
	}
	owner := metav1.GetControllerOfNoCopy(pod)
	if owner == nil || owner.APIVersion != "apps/v1" || owner.UID == "" {
		return nil, nil
	}
	key := types.NamespacedName{Namespace: pod.Namespace, Name: release}
	if set, exists := workloads.statefulSets[key]; exists {
		if set == nil || set.DeletionTimestamp != nil || owner.Kind != "StatefulSet" ||
			owner.Name != set.Name || owner.UID != set.UID ||
			pod.Spec.ServiceAccountName != set.Spec.Template.Spec.ServiceAccountName {
			return nil, nil
		}
		ordinal, prefixed := strings.CutPrefix(pod.Name, set.Name+"-")
		index, err := strconv.ParseUint(ordinal, 10, 32)
		if !prefixed || err != nil || ordinal != strconv.FormatUint(index, 10) {
			return nil, nil
		}
		return &set.Spec.Template.Spec, nil
	}
	deployment := workloads.deployments[key]
	if deployment == nil || deployment.UID == "" || deployment.DeletionTimestamp != nil || owner.Kind != "ReplicaSet" {
		return nil, nil
	}
	rs := workloads.replicaSets[owner.UID]
	if rs == nil || rs.DeletionTimestamp != nil || rs.Namespace != pod.Namespace || rs.Name != owner.Name ||
		pod.Spec.ServiceAccountName != rs.Spec.Template.Spec.ServiceAccountName {
		return nil, nil
	}
	suffix, prefixed := strings.CutPrefix(pod.Name, rs.Name+"-")
	if !prefixed || suffix == "" || strings.Contains(suffix, "-") {
		return nil, nil
	}
	parent := metav1.GetControllerOfNoCopy(rs)
	if parent == nil || parent.APIVersion != "apps/v1" || parent.Kind != "Deployment" ||
		parent.UID != deployment.UID || parent.Name != deployment.Name {
		return nil, nil
	}
	return &deployment.Spec.Template.Spec, &rs.Spec.Template.Spec
}

func (workloads vclusterWorkloads) hostAPIEndpoint(pod *corev1.Pod, release string) netip.AddrPort {
	controller, replica := workloads.controlPlaneTemplates(pod, release)
	if controller == nil {
		return netip.AddrPort{}
	}
	endpoint := syncerEndpoint(controller.Containers)
	if endpoint != syncerEndpoint(pod.Spec.Containers) ||
		(replica != nil && endpoint != syncerEndpoint(replica.Containers)) {
		return netip.AddrPort{}
	}
	return endpoint
}

func syncerEndpoint(containers []corev1.Container) netip.AddrPort {
	for _, container := range containers {
		if container.Name != "syncer" {
			continue
		}
		var host, port string
		for _, variable := range container.Env {
			switch variable.Name {
			case "KUBERNETES_SERVICE_HOST":
				host = variable.Value
			case "KUBERNETES_SERVICE_PORT":
				port = variable.Value
			}
		}
		ip, valid := ipv4(host)
		number, err := strconv.ParseUint(port, 10, 16)
		if valid && err == nil && number != 0 {
			return netip.AddrPortFrom(ip, uint16(number))
		}
	}
	return netip.AddrPort{}
}
