package main

import (
	"context"
	"fmt"
	"net/netip"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	networkingclient "k8s.io/client-go/kubernetes/typed/networking/v1"
)

// This group is local to each node and reserved for MIsoKube Pod host veths.
const servicePodInterfaceGroup = 0x4d4b

func resolveServiceCIDR(ctx context.Context, serviceCIDRs networkingclient.ServiceCIDRInterface,
	override, clusterPodCIDR string, nodePodCIDR netip.Prefix,
) (netip.Prefix, error) {
	if override != "" {
		return parseServiceCIDR(override, clusterPodCIDR, nodePodCIDR)
	}
	serviceCIDR, err := serviceCIDRs.Get(ctx, "kubernetes", metav1.GetOptions{})
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("discover default ServiceCIDR kubernetes (use --service-cidr or SERVICE_CIDR on clusters without this API): %w", err)
	}
	for _, value := range serviceCIDR.Spec.CIDRs {
		prefix, err := netip.ParsePrefix(value)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("parse CIDR %q in ServiceCIDR kubernetes: %w", value, err)
		}
		if prefix.Addr().Is4() {
			return parseServiceCIDR(value, clusterPodCIDR, nodePodCIDR)
		}
	}
	return netip.Prefix{}, fmt.Errorf("ServiceCIDR kubernetes has no IPv4 range")
}

func parseServiceCIDR(value, clusterPodCIDR string, nodePodCIDR netip.Prefix) (netip.Prefix, error) {
	prefix, err := netip.ParsePrefix(value)
	if err != nil || !prefix.Addr().Is4() || prefix.Bits() == 0 {
		return netip.Prefix{}, fmt.Errorf("Service CIDR must be a specific IPv4 prefix, got %q", value)
	}
	prefix = prefix.Masked()
	if prefix.Overlaps(nodePodCIDR) {
		return netip.Prefix{}, fmt.Errorf("Service CIDR %s overlaps node Pod CIDR %s", prefix, nodePodCIDR)
	}
	if clusterPodCIDR != "" {
		cluster, err := netip.ParsePrefix(clusterPodCIDR)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("parse cluster Pod CIDR %q: %w", clusterPodCIDR, err)
		}
		if prefix.Overlaps(cluster) {
			return netip.Prefix{}, fmt.Errorf("Service CIDR %s overlaps cluster Pod CIDR %s", prefix, cluster)
		}
	}
	return prefix, nil
}
