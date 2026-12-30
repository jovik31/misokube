#include "common.h"
#define MISOKUBE_POD_SELECTOR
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

// Invoked only by the agent, never attached to a link. The map walk and
// compare-and-delete happen in the kernel. A userspace lookup followed by
// deletion could remove a replacement inserted under the very same key.
static long collect_flow(void *map, const struct svc_tuple *key,
                         struct svc_flow *candidate, void *ctx)
{
    if (!svc_expired(candidate))
        return 0;
    __u32 *lock = svc_try_lock(key);
    if (!lock)
        return 0;
    struct svc_flow *current = bpf_map_lookup_elem(&tc_svc_fwd, key);
    if (current) {
        __u64 last = current->seen;
        if (svc_expired(current) &&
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
    struct svc_charge *charge = bpf_map_lookup_elem(&tc_svc_charge, key);
    if (charge && charge->active) {
        __u32 *lock = svc_try_lock(&charge->original);
        if (!lock)
            return 0;
        svc_retire_charge(charge);
        svc_unlock(lock);
    }
    if (!r->release) {
        r->release = now + SVC_QUIET;
        return 0;
    }
    bpf_map_delete_elem(&tc_svc_rev, key);
    if (charge) {
        struct svc_usage *q = bpf_map_lookup_elem(&tc_svc_quota, &charge->tenant);
        if (bpf_map_delete_elem(&tc_svc_charge, key))
            return 0;
        if (q)
            __sync_fetch_and_sub(&q->reservations, 1);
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
