#include "common.h"
#ifdef MISOKUBE_SERVICE_REPLIES
#include "service_reply.h"
#include "service_selector.h"

// Keep in sync with hostProxyMark. Pod Service and NodePort tags exclude
// a host OUTPUT translation, whose generation is checked by the guard.
#define HOST_PROXY_MARK (1U << 15)
#define HOST_PROXY_MASK ((1U << 31) | SERVICE_CONNTRACK_MARK | HOST_PROXY_MARK)

struct peer_mac {
    __u8 bytes[ETH_ALEN];
};

struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, 4096);
    __type(key, __be32);
    __type(value, struct peer_mac);
} tc_peer_vteps SEC(".maps");

static __always_inline int is_peer_vtep(const struct ethhdr *eth, __be32 ip)
{
    const struct peer_mac *peer = bpf_map_lookup_elem(&tc_peer_vteps, &ip);
    if (!peer)
        return 0;
    for (int i = 0; i < ETH_ALEN; i++) {
        if (peer->bytes[i] != eth->h_source[i])
            return 0;
    }
    return 1;
}
#endif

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

#ifdef MISOKUBE_NATIVE
#include "service_entry.h"
#endif

static __always_inline int tc_firewall_core(struct __sk_buff *skb, __u32 direction)
{
#ifdef MISOKUBE_SERVICE_REPLIES
    skb->mark &= ~POD_FORWARD_MARK;
#endif
    void *data     = (void *)(long)skb->data;
    void *data_end = (void *)(long)skb->data_end;

    // Parse Ethernet header
    struct ethhdr *eth = data;
    if ((void *)(eth + 1) > data_end)
        return TC_ACT_OK;

    // Managed VXLAN transports IPv4 and its ARP adjacency traffic.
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
        return TC_ACT_OK;

    if (iph->ihl < 5)
        return TC_ACT_OK;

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

#ifdef MISOKUBE_SERVICE_REPLIES
#ifndef MISOKUBE_NATIVE
    if (dst_info && dst_info->veth_ifindex != (__u32)-1 && l4_valid &&
        is_authorized_service_reply(skb, iph, src_port, dst_port))
        return TC_ACT_OK;

#endif
    struct veth_tenant *src_info = bpf_map_lookup_elem(&tc_podIDs, &iph->saddr);
    if (is_dns_backend(iph->saddr)) {
#ifndef MISOKUBE_NATIVE
        // A host-network client has no Pod entry. Require a reply to the
        // host's own DNS translation, never an unsolicited backend packet.
        if (!dst_info && src_info && src_info->veth_ifindex == (__u32)-1 &&
            is_service_default_tenant(src_info->tenant) && l4_valid &&
            is_dns_port(iph, src_port) && active_service_selectors() &&
            is_marked_reply(skb, iph, src_port, dst_port, HOST_PROXY_MASK, HOST_PROXY_MARK))
            return TC_ACT_OK;
#endif
        return drop_service_traffic(stats);
    }

    if (is_dns_backend(iph->daddr)) {
        // The trusted origin node enforces the Service VIP and backend before
        // routing over VXLAN. Decapsulation sees only the translated tuple.
        if (dst_info && dst_info->veth_ifindex != (__u32)-1 &&
            is_service_default_tenant(dst_info->tenant) &&
            l4_valid && is_dns_port(iph, dst_port)) {
            if (src_info && src_info->veth_ifindex == (__u32)-1)
                return bpf_redirect_peer(dst_info->veth_ifindex, 0);
            if (!src_info && active_service_selectors() && is_peer_vtep(eth, iph->saddr))
                return TC_ACT_OK;
        }
        return drop_service_traffic(stats);
    }

    if (dst_info && dst_info->veth_ifindex != (__u32)-1) {
        // Cross-node host ingress can be SNATed to the sending VTEP.
        // Keep verified node traffic in Linux and isolate ordinary Pod flows.
        if (!src_info && is_peer_vtep(eth, iph->saddr))
            return TC_ACT_OK;
        if (!src_info || src_info->veth_ifindex != (__u32)-1 ||
            !same_service_tenant(src_info->tenant, dst_info->tenant) ||
            !is_current_direct_pair(iph, dst_info->tenant))
            return drop_service_traffic(stats);
        if (is_tcp_or_udp(iph)) {
            skb->mark |= POD_FORWARD_MARK;
            return TC_ACT_OK;
        }
    }

    if (!l4_valid)
        return TC_ACT_OK;
#endif

    if (!dst_info || dst_info->veth_ifindex == (__u32)-1)
        return TC_ACT_OK;

#ifndef MISOKUBE_SERVICE_REPLIES
    // The Service path above already checks remote identity and freshness.
    // Plain VXLAN ingress must also verify the source before local delivery.
    struct veth_tenant *src_endpoint = bpf_map_lookup_elem(&tc_podIDs, &iph->saddr);
    if (!src_endpoint || src_endpoint->veth_ifindex != (__u32)-1 ||
        !tenant_allows_peer(src_endpoint->tenant, dst_info->tenant)) {
        if (stats)
            stats->dropped++;
        return TC_ACT_SHOT;
    }
#endif

    // Enter the veth peer's network namespace directly. A plain
    // bpf_redirect() targets host-veth egress and retains the VTEP MAC.
    return bpf_redirect_peer(dst_info->veth_ifindex, 0);
}

SEC("tc/ingress")
int tc_node_ingress(struct __sk_buff *skb)
{
#ifdef MISOKUBE_NATIVE
    int service = svc_ingress(skb, FROM_TUNNEL);
    if (service >= 0)
        return service;
#endif
    int action = tc_firewall_core(skb, DIR_INGRESS);
#if defined(MISOKUBE_SERVICE_REPLIES) && !defined(MISOKUBE_NATIVE)
    // The local nftables prerouting hook rejects tunnel packets if this
    // program disappears. Keep this in sync with vxlanIngressMark.
    if (action == TC_ACT_OK)
        skb->mark |= 1U << 28;
#endif
    return action;
}

SEC("tc/egress")
int tc_node_egress(struct __sk_buff *skb)
{
    return tc_firewall_core(skb, DIR_INGRESS);
}

char _license[] SEC("license") = "GPL";
