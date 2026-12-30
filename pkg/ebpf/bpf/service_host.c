#include "common.h"
#define MISOKUBE_POD_SELECTOR
#define MISOKUBE_MASQUERADE
#include "service_selector.h"

struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, 4096);
    __type(key, __be32);
    __type(value, struct veth_tenant);
} tc_podIDs SEC(".maps");

#include "service_entry.h"

SEC("tc/ingress")
int tc_host_ingress(struct __sk_buff *skb)
{
    return svc_ingress(skb, FROM_HOST);
}

SEC("tc/ingress")
int tc_edge_ingress(struct __sk_buff *skb)
{
    return svc_ingress(skb, FROM_EDGE);
}

// Linux has already selected an uplink and applied forwarding policy and
// TTL handling. Only traffic from an authorized local Pod is eligible.
SEC("tc/egress")
int tc_edge_egress(struct __sk_buff *skb)
{
    void *data = (void *)(long)skb->data;
    void *end = (void *)(long)skb->data_end;
    const struct ethhdr *eth = data;
    struct iphdr *ip = data + sizeof(*eth);
    if ((void *)(ip + 1) > end || eth->h_proto != bpf_htons(ETH_P_IP))
        return TC_ACT_OK;
    struct svc_tuple p = {.src=ip->saddr, .dst=ip->daddr, .proto=ip->protocol};
    void *rows = active_service_selectors();
    const struct service_selector *cidr = rows ? svc_row(rows, SVC_POD_PREFIX, 0, 0, 0, 0, 0) : NULL;
    if (!cidr)
        return bpf_map_lookup_elem(&tc_podIDs, &p.src) ? TC_ACT_SHOT : TC_ACT_OK;
    if (!cidr->count || (p.src & cidr->count) != cidr->group ||
        (p.dst & cidr->count) == cidr->group)
        return TC_ACT_OK;
    const struct service_selector *local = svc_row(rows, SVC_LOCAL, 0, 0, 0, 0, 0);
    if (!local || !svc_live())
        return svc_count(DENY_LEASE);
    if (p.src == local->count)
        return TC_ACT_OK; // Node-owned VXLAN address.
    __u32 index = skb->ingress_ifindex;
    const struct veth_tenant *client = bpf_map_lookup_elem(&tc_podIDs, &p.src);
    if (!index || !client || client->veth_ifindex != index)
        return svc_count(DENY_INTERFACE);
    if (ip->version != 4 || ip->ihl < 5)
        return svc_count(DENY_PACKET);
    if (p.proto == IPPROTO_ICMP) {
        if (!masq_echo(skb, ip, end, &p, 0))
            return svc_count(DENY_PACKET);
    } else {
        if (parse_l4(end, ip, &p.sport, &p.dport) || !p.sport || !p.dport ||
            !valid_service_packet(skb, ip, end))
            return svc_count(DENY_PACKET);
        // Replies to a direct, inbound request retain the Pod's address.
        const struct svc_return *ret = bpf_map_lookup_elem(&tc_svc_return, &p);
        if (ret && ret->ifindex == index && ret->expires > bpf_ktime_get_boot_ns())
            return TC_ACT_OK;
    }
    const struct service_selector *source = masq_grant(rows, &p, index);
    if (!source)
        return svc_count(DENY_EGRESS);
    struct svc_tcp tcp = svc_tcp_header(skb);
    struct svc_flow *flow = bpf_map_lookup_elem(&tc_svc_fwd, &p);
    if (!svc_current(rows, &p, flow, MASQ, index, tcp)) {
        if (p.proto == IPPROTO_TCP && !svc_initial_syn(tcp))
            return svc_count(DENY_STATE);
        struct svc_flow next = {
            .wire = {.src=local->group, .dst=p.dst, .dport=p.dport, .proto=p.proto},
            .seen=bpf_ktime_get_boot_ns(), .path=MASQ, .client_if=index, .generation=source->count,
        };
        flow = svc_bind(rows, &p, &next, tcp);
        if (!flow)
            return svc_count(DENY_STATE);
    }
    struct svc_tuple wire = flow->wire;
    if (svc_touch(flow, tcp, 0) || masq_rewrite(skb, &p, &wire, 0))
        return svc_count(DENY_PACKET);
    return TC_ACT_OK;
}

// A forward LRU entry without its matching reply is unusable, even
// when the TCP idle timer would otherwise keep it for hours.
static __always_inline int collectable(const struct svc_tuple *key, const struct svc_flow *flow)
{
    if (svc_expired(flow))
        return 1;
    struct svc_tuple rev = svc_reverse(&flow->wire);
    const struct svc_tuple *owner = bpf_map_lookup_elem(&tc_svc_rev, &rev);
    return !owner || !svc_same(owner, key);
}

// Invoked only by the agent, never attached to a link. The map walk and
// compare-and-delete happen in the kernel. A userspace lookup followed by
// deletion could remove a replacement inserted under the very same key.
static long collect_flow(void *map, const struct svc_tuple *key,
                         struct svc_flow *candidate, void *ctx)
{
    if (!collectable(key, candidate))
        return 0;
    __u32 *lock = svc_try_lock(key);
    if (!lock)
        return 0;
    struct svc_flow *current = bpf_map_lookup_elem(&tc_svc_fwd, key);
    if (current) {
        __u64 last = current->seen;
        if (collectable(key, current) &&
            __sync_val_compare_and_swap(&current->seen, last, 0) == last &&
            !bpf_map_delete_elem(&tc_svc_fwd, key))
            svc_event(FLOW_EXPIRED);
    }
    svc_unlock(lock);
    return 0;
}

static long collect_port(void *map, const struct svc_tuple *key,
                         struct svc_reservation *r, void *ctx)
{
    __u64 now = bpf_ktime_get_boot_ns();
    if (r->release && now < r->release)
        return 0;
    const struct svc_tuple *owner = bpf_map_lookup_elem(&tc_svc_rev, key);
    if (owner) {
        const struct svc_flow *flow = bpf_map_lookup_elem(&tc_svc_fwd, owner);
        struct svc_tuple wire = svc_reverse(key);
        if (flow && svc_same(&flow->wire, &wire))
            return 0;
    }
    // Both independent LRU evictions and explicit replacement retire a
    // mapping. No new claim may use this key until its reservation is gone.
    // The port hold alone is sufficient to block delayed replies. Keep
    // retiring tuples out of the smaller reverse LRU during heavy churn.
    if (owner)
        bpf_map_delete_elem(&tc_svc_rev, key);
    struct svc_charge *charge = bpf_map_lookup_elem(&tc_svc_charge, key);
    struct svc_usage *node = bpf_map_lookup_elem(&tc_svc_quota, &svc_node_key);
    if (charge && charge->active) {
        __u32 *lock = svc_try_lock(&charge->original);
        if (!lock)
            return 0;
        // A concurrent replacement might have transferred this slot.
        if (charge->active) {
            struct svc_usage *q = bpf_map_lookup_elem(&tc_svc_quota, &charge->tenant);
            if (q)
                __sync_fetch_and_sub(&q->flows, 1);
            if (node)
                __sync_fetch_and_sub(&node->flows, 1);
            charge->active = 0;
        }
        svc_unlock(lock);
    }
    if (!r->release) {
        r->release = now + SVC_QUIET;
        return 0;
    }
    if (charge) {
        struct svc_usage *q = bpf_map_lookup_elem(&tc_svc_quota, &charge->tenant);
        if (bpf_map_delete_elem(&tc_svc_charge, key))
            return 0;
        if (q)
            __sync_fetch_and_sub(&q->reservations, 1);
        if (node)
            __sync_fetch_and_sub(&node->reservations, 1);
    }
    if (!bpf_map_delete_elem(&tc_svc_ports, key))
        svc_event(PORT_RELEASED);
    return 0;
}

SEC("tc")
int tc_svc_gc(struct __sk_buff *skb)
{
    if (bpf_for_each_map_elem(&tc_svc_fwd, collect_flow, 0, 0) < 0 ||
        bpf_for_each_map_elem(&tc_svc_ports, collect_port, 0, 0) < 0)
        return TC_ACT_SHOT;
    return TC_ACT_OK;
}

char _license[] SEC("license") = "GPL";
