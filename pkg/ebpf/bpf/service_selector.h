#ifndef MISOKUBE_SERVICE_SELECTOR_H
#define MISOKUBE_SERVICE_SELECTOR_H

// Both variants use one-based slot numbers. The native programs resolve
// the slot in the same snapshot and retain the tuple in tc_svc_fwd.
// Only the legacy selector exports its result through an skb mark.
#define SERVICE_SLOT_SHIFT 16
#define SERVICE_SLOT_BITS 12
#define SERVICE_SLOT_MAX ((1U << SERVICE_SLOT_BITS) - 1)
#define SERVICE_SLOT_MASK (SERVICE_SLOT_MAX << SERVICE_SLOT_SHIFT)

// Frontends use (VIP, port, protocol) with group zero. Membership uses
// (source IP, ifindex, nonzero grant group). Keeping both in one snapshot
// prevents a packet from combining a new frontend with an old source list.
struct service_selector_key {
    __be32 ip;
    __u32 group;
    __u32 ifindex;
    __u16 port;
    __u8 protocol;
    __u8 kind;
};

struct service_selector {
    __u32 group;
    __u32 count;
};

struct service_selectors {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, 65536);
    __uint(map_flags, BPF_F_NO_PREALLOC);
    __uint(key_size, sizeof(struct service_selector_key));
    __uint(value_size, sizeof(struct service_selector));
};

struct {
    __uint(type, BPF_MAP_TYPE_ARRAY_OF_MAPS);
    __uint(max_entries, 1);
    __type(key, __u32);
    __array(values, struct service_selectors);
} tc_svc_select SEC(".maps");

static __always_inline void *active_service_selectors(void)
{
    const __u32 zero = 0;
    return bpf_map_lookup_elem(&tc_svc_select, &zero);
}

#ifdef MISOKUBE_POD_SELECTOR
#include "service_affinity.h"
#endif

static __always_inline int valid_service_packet(struct __sk_buff *skb,
                                                const struct iphdr *ip,
                                                void *data_end)
{
    __u32 ihl = ip->ihl * 4;
    __u32 total = bpf_ntohs(ip->tot_len);
    if (ip->version != 4 || (bpf_ntohs(ip->frag_off) & 0x3fff) ||
        total < ihl || total + sizeof(struct ethhdr) > skb->len)
        return 0;

    __u32 length = total - ihl;
    const __u8 *l4 = (const __u8 *)ip + ihl;
    if (ip->protocol == IPPROTO_TCP) {
        // common.h only needs the first four bytes for parse_l4.
        if ((const void *)(l4 + 20) > data_end)
            return 0;
        __u32 header = (l4[12] >> 4) * 4;
        return header >= 20 && header <= length;
    }
    if (ip->protocol == IPPROTO_UDP) {
        const struct udphdr *udp = (const struct udphdr *)l4;
        if ((const void *)(udp + 1) > data_end)
            return 0;
        return length >= sizeof(*udp) && bpf_ntohs(udp->len) == length;
    }
    return 0;
}

#if defined(MISOKUBE_POD_SELECTOR) && !defined(MISOKUBE_NATIVE)
static __always_inline void select_service_slot(struct __sk_buff *skb,
                                                 void *selectors,
                                                 const struct iphdr *ip,
                                                 void *data_end,
                                                 __u16 dst_port)
{
    struct service_selector_key frontend = {
        .ip = ip->daddr, .port = dst_port, .protocol = ip->protocol,
    };
    const struct service_selector *grant = bpf_map_lookup_elem(selectors, &frontend);
    if (!grant || !grant->group || !valid_service_packet(skb, ip, data_end))
        return;
    __u32 count = grant->count & SERVICE_SLOT_MAX;
    __u32 timeout = grant->count >> SERVICE_SLOT_BITS;
    if (!count || timeout > 86400)
        return;

    struct service_selector_key member = {
        .ip = ip->saddr, .group = grant->group, .ifindex = skb->ifindex,
    };
    if (!bpf_map_lookup_elem(selectors, &member))
        return;

    __u32 slot = 1 + bpf_get_hash_recalc(skb) % count;
    if (timeout)
        slot = affinity_slot(selectors, &frontend, &member, count, timeout, slot);
    skb->mark |= slot << SERVICE_SLOT_SHIFT;
}
#endif

#endif
