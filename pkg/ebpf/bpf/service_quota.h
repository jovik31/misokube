#ifndef MISOKUBE_SERVICE_QUOTA_H
#define MISOKUBE_SERVICE_QUOTA_H

// Use the full, zero-padded tc_podIDs identity. Selector groups are
// snapshot-local and cannot identify the owner of a retired translation.
struct svc_tenant {
    __u32 name[16];
};

struct svc_charge {
    struct svc_tenant tenant;
    struct svc_tuple original;
    __u32 active;
};

struct svc_usage {
    __u64 flows, reservations, flow_drops, reservation_drops;
};

struct svc_limits {
    __u32 flows, reservations;
};

// Ordinary tenant traffic may consume 7/8 of the shared maps. Verified
// infrastructure can use the next 1/16. Leave the remainder for host
// traffic and in-flight replacements. Keep in sync with service_quota.go.
#define SVC_NODE_FLOWS       57344
#define SVC_NODE_PORTS      114688
#define SVC_NODE_EXTRA        4096
#define SVC_TENANT_EXTRA       256

// An empty tenant is never a valid translation owner. Use this account for
// the sum of all tenant charges, including unexpired port holds.
static const struct svc_tenant svc_node_key = {};

struct {
    __uint(type, BPF_MAP_TYPE_ARRAY);
    __uint(max_entries, 1);
    __type(key, __u32);
    __type(value, struct svc_limits);
} tc_svc_limits SEC(".maps");

// Both maps are non-evicting. No LRU eviction may silently return capacity
// while the translated port is still reserved.
struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, 131072);
    __uint(map_flags, BPF_F_NO_PREALLOC);
    __type(key, struct svc_tenant);
    __type(value, struct svc_usage);
} tc_svc_quota SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, 131072);
    __uint(map_flags, BPF_F_NO_PREALLOC);
    __type(key, struct svc_tuple);
    __type(value, struct svc_charge);
} tc_svc_charge SEC(".maps");

#ifdef MISOKUBE_POD_SELECTOR
// Clang 14 can emit an external memcmp call for a 64-byte identity.
static __always_inline int svc_same_owner(const struct svc_tenant *a, const struct svc_tenant *b)
{
#pragma unroll
    for (int i = 0; i < 16; i++) {
        if (a->name[i] != b->name[i])
            return 0;
    }
    return 1;
}

static __always_inline struct svc_usage *svc_account(const struct svc_tenant *tenant)
{
    struct svc_usage *q = bpf_map_lookup_elem(&tc_svc_quota, tenant);
    if (q)
        return q;
    struct svc_usage empty = {};
    bpf_map_update_elem(&tc_svc_quota, tenant, &empty, BPF_NOEXIST);
    return bpf_map_lookup_elem(&tc_svc_quota, tenant);
}

// Different tuples for the same tenant can race on different CPUs. Test
// the prior count returned by the atomic add and undo failed admissions.
static __always_inline int svc_admit(struct svc_usage *q, int transfer,
                                    __u32 flows, __u32 reservations)
{
    // At the ceiling a replacement can reuse its own slot. Above it,
    // ordinary traffic must not convert reserved capacity to a new flow.
    if (transfer ? q->flows > flows : __sync_fetch_and_add(&q->flows, 1) >= flows) {
        if (!transfer)
            __sync_fetch_and_sub(&q->flows, 1);
        __sync_fetch_and_add(&q->flow_drops, 1);
        return -1;
    }
    if (__sync_fetch_and_add(&q->reservations, 1) >= reservations) {
        __sync_fetch_and_sub(&q->reservations, 1);
        if (!transfer)
            __sync_fetch_and_sub(&q->flows, 1);
        __sync_fetch_and_add(&q->reservation_drops, 1);
        return -1;
    }
    return 0;
}

static __always_inline void svc_refund(struct svc_usage *q, int transfer)
{
    __sync_fetch_and_sub(&q->reservations, 1);
    if (!transfer)
        __sync_fetch_and_sub(&q->flows, 1);
}
#endif
#endif
