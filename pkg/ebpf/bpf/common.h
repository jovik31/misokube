#ifndef __COMMON_H__
#define __COMMON_H__

// ============================================================================
// Shared types and constants for MisoKube TC programs.
// ============================================================================

#include <linux/bpf.h>
#include <linux/stddef.h>
#include <linux/if_ether.h>
#include <linux/ip.h>
#include <linux/tcp.h>
#include <linux/udp.h>
#include <linux/icmp.h>
#include <linux/in.h>
#include <linux/pkt_cls.h>
#include <bpf/bpf_helpers.h>
#include <bpf/bpf_endian.h>

#define DIR_INGRESS 0

// Hash map that stores the tenant name and veth interface for each pod
struct veth_tenant {
    char tenant[64]; // Null-terminated tenant name (zero-padded)
    __u32 veth_ifindex; // This is the node side interface of the veth pair. If this pod is in a different node the index is -1
};

#ifndef MISOKUBE_SERVICE_REPLIES
static __always_inline int tenant_is_default(const volatile char *tenant)
{
    return tenant[0] == 'd' && tenant[1] == 'e' &&
           tenant[2] == 'f' && tenant[3] == 'a' &&
           tenant[4] == 'u' && tenant[5] == 'l' &&
           tenant[6] == 't' && tenant[7] == '\0';
}

// Without Service policy, the default tenant is shared infrastructure.
// Other endpoints must carry the same tenant identifier.
static __always_inline int tenant_allows_peer(const volatile char *src, const volatile char *dst)
{
    if (tenant_is_default(src) || tenant_is_default(dst))
        return 1;

    for (int i = 0; i < 64; i++) {
        if (src[i] != dst[i])
            return 0;
        if (src[i] == '\0')
            return 1;
    }
    return 0;
}
#endif

// Per-interface firewall config
struct iface_config {
    __u32 default_action;   // Default action when no rule matches
    __u32 flags;            // Bitmask: bit 0 = conntrack enabled
};

// Packet stats (per-CPU counters for a given interface)
struct pkt_stats {
    __u64 rx_packets;
    __u64 rx_bytes;
    __u64 tx_packets;
    __u64 tx_bytes;
    __u64 dropped;
};

// Parse the L4 header and extract ports
static __always_inline int parse_l4(void *data_end,
                                     struct iphdr *iph,
                                     __u16 *src_port, __u16 *dst_port) {
    __u32 iph_len = iph->ihl * 4;
    void *l4 = (void *)iph + iph_len;

    switch (iph->protocol) {
    case IPPROTO_TCP: {
        struct tcphdr *tcp = l4;
        if ((void *)(tcp + 1) > data_end)
            return -1;
        *src_port = bpf_ntohs(tcp->source);
        *dst_port = bpf_ntohs(tcp->dest);
        return 0;
    }
    case IPPROTO_UDP: {
        struct udphdr *udp = l4;
        if ((void *)(udp + 1) > data_end)
            return -1;
        *src_port = bpf_ntohs(udp->source);
        *dst_port = bpf_ntohs(udp->dest);
        return 0;
    }
    case IPPROTO_ICMP: {
        struct icmphdr *icmp = l4;
        if ((void *)(icmp + 1) > data_end)
            return -1;
        *src_port = 0;
        *dst_port = 0;
        return 0;
    }
    default:
        *src_port = 0;
        *dst_port = 0;
        return 0;
    }
}

#endif /* __COMMON_H__ */
