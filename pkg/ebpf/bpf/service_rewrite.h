#ifndef MISOKUBE_SERVICE_REWRITE_H
#define MISOKUBE_SERVICE_REWRITE_H

// The caller supplies parsed, validated tuples outside the packet. Each skb
// write can move the packet, so retain only offsets across these helpers.
static __always_inline int rewrite_service(struct __sk_buff *skb,
                                           const struct svc_tuple *from,
                                           const struct svc_tuple *to)
{
    void *data = (void *)(long)skb->data;
    void *end = (void *)(long)skb->data_end;
    struct ethhdr *eth = data;
    struct iphdr *ip = (void *)(eth + 1);
    if ((void *)(ip + 1) > end || eth->h_proto != bpf_htons(ETH_P_IP) ||
        ip->version != 4 || ip->ihl < 5 || (ip->frag_off & bpf_htons(0x3fff)) ||
        ip->protocol != from->proto || from->proto != to->proto ||
        (from->proto != IPPROTO_TCP && from->proto != IPPROTO_UDP))
        return -1;

    const __u32 l4 = sizeof(*eth) + ip->ihl * 4;
    const int udp = from->proto == IPPROTO_UDP;
    // The local minimal TCP header definition contains only the ports.
    const __u32 l4_check = l4 + (udp ? __builtin_offsetof(struct udphdr, check) : 16);
    const __u32 ip_check = sizeof(*eth) + __builtin_offsetof(struct iphdr, check);
    const __u32 ip_addrs = sizeof(*eth) + __builtin_offsetof(struct iphdr, saddr);
    const __u64 flags = udp ? BPF_F_MARK_MANGLED_0 : 0;
    if (skb->len < l4 + (udp ? sizeof(struct udphdr) : 20))
        return -1;

    // Update the pseudo-header separately from transport data. For GSO and
    // CHECKSUM_PARTIAL the kernel adjusts only the pseudo-header seed, leaving
    // the port checksum to the device. Keep disabled IPv4 UDP checksums zero.
    if (from->src != to->src || from->dst != to->dst) {
        __s64 diff = bpf_csum_diff((__be32 *)&from->src, 8, (__be32 *)&to->src, 8, 0);
        if (diff < 0 ||
            bpf_l3_csum_replace(skb, ip_check, 0, diff, 0) ||
            bpf_l4_csum_replace(skb, l4_check, 0, diff, flags | BPF_F_PSEUDO_HDR) ||
            bpf_skb_store_bytes(skb, ip_addrs, &to->src, 8, BPF_F_INVALIDATE_HASH))
            return -1;
    }

    const __be32 old_ports = bpf_htonl(((__u32)from->sport << 16) | from->dport);
    const __be32 new_ports = bpf_htonl(((__u32)to->sport << 16) | to->dport);
    if (old_ports != new_ports &&
        (bpf_l4_csum_replace(skb, l4_check, old_ports, new_ports, flags | 4) ||
         bpf_skb_store_bytes(skb, l4, &new_ports, 4, BPF_F_INVALIDATE_HASH)))
        return -1;

    // A rewritten local destination must enter the IPv4 stack as PACKET_HOST.
    if (skb->pkt_type != 0 && bpf_skb_change_type(skb, 0))
        return -1;
    return 0;
}

static __always_inline int route_host_service(struct __sk_buff *skb,
                                              const struct svc_tuple *to,
                                              __be32 node_ip)
{
    if (node_ip && to->dst == node_ip)
        return TC_ACT_OK;

    // OUTPUT would constrain the egress device to the input ifindex. Perform
    // a forwarding lookup instead. Zero tot_len lets the kernel check GSO
    // against the selected device MTU. Neighbour resolution can then run
    // asynchronously on a cold ARP cache, including on the VXLAN device.
    struct bpf_fib_lookup fib = {
        .family = 2, // AF_INET
        .ifindex = skb->ifindex,
        .l4_protocol = to->proto,
        .sport = bpf_htons(to->sport),
        .dport = bpf_htons(to->dport),
        .ipv4_src = to->src,
        .ipv4_dst = to->dst,
    };
    if (bpf_fib_lookup(skb, &fib, sizeof(fib), BPF_FIB_LOOKUP_SKIP_NEIGH) !=
            BPF_FIB_LKUP_RET_SUCCESS ||
        fib.family != 2 || fib.ifindex <= 1) // Never route recursively into lo.
        return TC_ACT_SHOT;
    return bpf_redirect_neigh(fib.ifindex, NULL, 0, 0);
}

#endif
