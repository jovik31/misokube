#include "common.h"
#ifdef MISOKUBE_SERVICE_REPLIES
#include "service_reply.h"
#define MISOKUBE_POD_SELECTOR
#include "service_selector.h"
#endif

volatile const char my_tenant[64] __attribute__((aligned(8)));

struct {
    __uint(type, BPF_MAP_TYPE_ARRAY);
    __uint(max_entries, 1);
    __type(key, __u32);
    __type(value, struct iface_config);
    __uint(pinning, LIBBPF_PIN_BY_NAME);
} tc_iface_cfg SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, 2);
    __type(key, __u32); //IP address
    __type(value, struct pkt_stats);
    __uint(pinning, LIBBPF_PIN_BY_NAME);
} tc_stats SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, 4096);
    __type(key, __u32);      // IP address of a pod
    __type(value, struct veth_tenant); // tenant name + veth ifindex
    __uint(pinning, LIBBPF_PIN_BY_NAME);
} tc_podIDs SEC(".maps");

// Node-wide VXLAN device selected by the daemon after it creates misokube-vxlan0.
// Key 0 contains that device's ifindex.
struct {
    __uint(type, BPF_MAP_TYPE_ARRAY);
    __uint(max_entries, 1);
    __type(key, __u32);
    __type(value, __u32);
    __uint(pinning, LIBBPF_PIN_BY_NAME);
} tc_vxlan_ifindex SEC(".maps");

#ifdef MISOKUBE_NATIVE
#define MISOKUBE_NATIVE_POD
#include "service_entry.h"
#endif

static __always_inline int redirect_offnode_neigh(struct __sk_buff *skb,
                                                  struct iphdr *iph)
{
    __u32 key = 0;
    __u32 *vxlan_ifindex = bpf_map_lookup_elem(&tc_vxlan_ifindex, &key);

    if (!vxlan_ifindex || *vxlan_ifindex == 0)
        return TC_ACT_OK;

    return bpf_redirect_neigh(*vxlan_ifindex, NULL, 0, 0);
}

static __always_inline int redirect_local_peer(struct __sk_buff *skb, __u32 dst_ifindex)
{
    (void)skb;
    return bpf_redirect_peer(dst_ifindex, 0);
}

static __always_inline int tc_firewall_core(struct __sk_buff *skb, __u32 direction)
{
    int malformed = TC_ACT_OK;
#ifdef MISOKUBE_SERVICE_REPLIES
    skb->mark &= ~POD_FORWARD_MARK;
    // A missing snapshot means kube-proxy mode. An empty snapshot means
    // selection is enabled, with all grants withdrawn.
    void *selectors = active_service_selectors();
    if (selectors) {
        skb->mark &= ~SERVICE_SLOT_MASK;
        malformed = TC_ACT_SHOT;
    }
#endif
    void *data     = (void *)(long)skb->data;
    void *data_end = (void *)(long)skb->data_end;

    // Parse Ethernet header
    struct ethhdr *eth = data;
    if ((void *)(eth + 1) > data_end)
        return malformed;

    // Managed veths carry IPv4 and its ARP adjacency traffic.
#ifdef MISOKUBE_SERVICE_REPLIES
    if (eth->h_proto != bpf_htons(ETH_P_IP))
        return eth->h_proto == bpf_htons(ETH_P_ARP) ? TC_ACT_OK : TC_ACT_SHOT;
#else
    if (eth->h_proto != bpf_htons(ETH_P_IP))
        return TC_ACT_OK;
#endif

    // Parse IP header
    struct iphdr *iph = (void *)(eth + 1);
    if ((void *)(iph + 1) > data_end)
        return malformed;

    if (iph->ihl < 5)
        return malformed;

    // Parse L4
    __u16 src_port = 0, dst_port = 0;
    int l4_valid = parse_l4(data_end, iph, &src_port, &dst_port) == 0;
#ifndef MISOKUBE_SERVICE_REPLIES
    if (!l4_valid)
        return TC_ACT_OK;
#endif

    __u32 pkt_len = data_end - data;

    // Update stats
    struct pkt_stats *stats = bpf_map_lookup_elem(&tc_stats, &direction);
    if (stats) {
        if (direction == DIR_INGRESS) {
            stats->rx_packets++;
            stats->rx_bytes += pkt_len;
        } else {
            stats->tx_packets++;
            stats->tx_bytes += pkt_len;
        }
    }

    struct veth_tenant *dst_info = bpf_map_lookup_elem(&tc_podIDs, &iph->daddr);

    // The program is attached to one managed Pod's host-side veth. Require
    // the packet source address to map back to this exact interface so a Pod
    // cannot spoof another Pod's IPv4 address. This check is independent of
    // whether Service reply handling is enabled.
    struct veth_tenant *src_endpoint = bpf_map_lookup_elem(&tc_podIDs, &iph->saddr);
    if (!src_endpoint || src_endpoint->veth_ifindex != skb->ifindex) {
        if (stats)
            stats->dropped++;
        return TC_ACT_SHOT;
    }

#ifdef MISOKUBE_SERVICE_REPLIES
    // Managed veths may only originate their assigned IPv4 address. In
    // particular, they cannot impersonate a worker's reserved VXLAN address.
    struct veth_tenant *src_info = src_endpoint;
    if (selectors && !same_service_tenant(my_tenant, src_info->tenant))
        return drop_service_traffic(stats);

#ifndef MISOKUBE_NATIVE
    // Local Service replies go through the client's conntrack entry. Require
    // the assigned source address to have arrived on its own host-side veth.
    if (dst_info && dst_info->veth_ifindex != (__u32)-1 &&
        l4_valid && is_authorized_service_reply(skb, iph, src_port, dst_port))
        return TC_ACT_OK;

#endif
    // DNS requests must use the VIP and the host Service guard. tc_router sees
    // the VIP before DNAT, so a CoreDNS Pod address here is a direct request.
    if (is_dns_backend(iph->daddr))
        return drop_service_traffic(stats);

    if (dst_info && is_dns_backend(iph->saddr)) {
        // Remote CoreDNS replies are translated and verified on the client node.
        if (is_service_default_tenant(src_info->tenant) &&
            dst_info->veth_ifindex == (__u32)-1 && l4_valid && is_dns_port(iph, src_port))
            return redirect_offnode_neigh(skb, iph);
        return drop_service_traffic(stats);
    }
#endif

    if (dst_info) {
#ifdef MISOKUBE_SERVICE_REPLIES
        if (!same_service_tenant(my_tenant, dst_info->tenant) ||
            !is_current_direct_pair(iph, my_tenant))
            return drop_service_traffic(stats);
        // Mark validated direct flows before normal Linux forwarding.
        if (is_tcp_or_udp(iph)) {
            if (bpf_skb_change_type(skb, 0) < 0)
                return drop_service_traffic(stats);

            skb->mark |= POD_FORWARD_MARK;
            return TC_ACT_OK;
        }
        if (!l4_valid)
            return TC_ACT_OK;
#else
        if (!tenant_allows_peer(my_tenant, dst_info->tenant)) {
            if (stats)
                stats->dropped++;
            return TC_ACT_SHOT;
        }
#endif
        if (dst_info->veth_ifindex == (__u32)-1) {
            return redirect_offnode_neigh(skb, iph);
        }
        return redirect_local_peer(skb, dst_info->veth_ifindex);
    }

#ifdef MISOKUBE_SERVICE_REPLIES
#ifndef MISOKUBE_NATIVE
    // Only on the Linux path, after the Pod IP and ingress interface check.
    // A zero slot leaves an untranslated VIP for the Service guard to deny.
    if (selectors && l4_valid && src_port && dst_port)
        select_service_slot(skb, selectors, iph, data_end, dst_port);
#endif
#endif
    return TC_ACT_OK;

}


SEC("tc/ingress")
int tc_firewall_ingress(struct __sk_buff *skb)
{
#ifdef MISOKUBE_NATIVE
    int action = svc_ingress(skb, FROM_POD);
    if (action >= 0)
        return action;
#endif
    return tc_firewall_core(skb, DIR_INGRESS);
}

SEC("tc/egress")
int tc_firewall_egress(struct __sk_buff *skb)
{
#ifdef MISOKUBE_NATIVE
    return svc_ingress(skb, TO_POD);
#else
    // Routing/isolation decisions are enforced on ingress.
    // Keeping egress passive avoids veth recirculation artifacts.
    (void)skb;
    return TC_ACT_OK;
#endif
}

char _license[] SEC("license") = "GPL";
