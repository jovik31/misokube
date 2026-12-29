#ifndef MISOKUBE_SERVICE_AFFINITY_H
#define MISOKUBE_SERVICE_AFFINITY_H

// These row kinds are part of the same immutable snapshot as each grant.
// The two 32-bit words in the key or value carry one stable 64-bit ID.
#define SELECTOR_ALLOCATION 1
#define SELECTOR_SLOT_BACKEND 2
#define SELECTOR_BACKEND_SLOT 3

struct affinity_key {
    __u64 allocation;
    __be32 source;
    __be32 vip;
    __u32 ifindex;
    __u16 port;
    __u8 protocol;
    __u8 pad;
};

struct affinity_binding {
    __u64 backend;
    __u64 last_seen;
    __u64 timeout;
};

struct {
    __uint(type, BPF_MAP_TYPE_LRU_HASH);
    __uint(max_entries, 65536);
    __type(key, struct affinity_key);
    __type(value, struct affinity_binding);
} tc_svc_affinity SEC(".maps");

static __always_inline __u64 selector_id(void *selectors,
                                          const struct service_selector_key *key)
{
    const struct service_selector *value = bpf_map_lookup_elem(selectors, key);
    return value ? ((__u64)value->count << 32) | value->group : 0;
}

// A binding only suggests a backend. Re-resolve its slot in the current
// snapshot, even if a different backend now occupies its former slot.
static __always_inline __u32 bound_slot(void *selectors,
                                        const struct service_selector_key *frontend,
                                        struct affinity_binding *binding,
                                        __u32 count, __u64 now, __u64 timeout)
{
    if (!binding || !binding->backend)
        return 0;
    // A concurrent hit may already have written a slightly newer timestamp.
    // Do not turn that into an expired binding through unsigned subtraction.
    __u64 last_seen = binding->last_seen;
    __u64 idle = now > last_seen ? now - last_seen : 0;
    // Honor reductions immediately and never revive an expired binding
    // when the new timeout is longer.
    if (idle >= timeout || idle >= binding->timeout)
        return 0;
    struct service_selector_key key = *frontend;
    key.kind = SELECTOR_BACKEND_SLOT;
    key.group = (__u32)binding->backend;
    key.ifindex = binding->backend >> 32;
    const struct service_selector *row = bpf_map_lookup_elem(selectors, &key);
    if (!row || !row->count || row->count > count)
        return 0;
    if (now > last_seen)
        binding->last_seen = now;
    binding->timeout = timeout;
    return row->count;
}

// Called only after source, attachment, protocol and grant validation.
static __always_inline __u32 affinity_slot(void *selectors,
                                          const struct service_selector_key *frontend,
                                          const struct service_selector_key *member,
                                          __u32 count, __u32 seconds, __u32 selected)
{
    struct service_selector_key row = *frontend;
    row.kind = SELECTOR_ALLOCATION;
    struct affinity_key key = {
        .allocation = selector_id(selectors, &row),
        .source = member->ip, .ifindex = member->ifindex,
        .vip = frontend->ip, .port = frontend->port, .protocol = frontend->protocol,
    };
    if (!key.allocation)
        return 0;

    __u64 timeout = (__u64)seconds * 1000000000ULL;
    struct affinity_binding *binding = bpf_map_lookup_elem(&tc_svc_affinity, &key);
    __u64 now = bpf_ktime_get_boot_ns();
    __u32 slot = bound_slot(selectors, frontend, binding, count, now, timeout);
    if (slot)
        return slot;

    row.kind = SELECTOR_SLOT_BACKEND;
    row.group = selected;
    struct affinity_binding next = {
        .backend = selector_id(selectors, &row), .last_seen = now, .timeout = timeout,
    };
    if (!next.backend)
        return 0;
    if (!bpf_map_update_elem(&tc_svc_affinity, &key, &next, binding ? BPF_ANY : BPF_NOEXIST))
        return selected;

    // Two first packets can arrive concurrently. Honor the winning insert
    // only if its backend is eligible in this packet's snapshot.
    binding = bpf_map_lookup_elem(&tc_svc_affinity, &key);
    return bound_slot(selectors, frontend, binding, count, bpf_ktime_get_boot_ns(), timeout);
}

#endif
