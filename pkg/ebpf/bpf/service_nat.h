#ifndef MISOKUBE_SERVICE_NAT_H
#define MISOKUBE_SERVICE_NAT_H

// A packet holds one selector snapshot from source validation through NAT.
// All ports are host order. IP addresses are in network byte order.
struct svc_tuple {
    __be32 src, dst;
    __u16 sport, dport;
    __u8 proto;
    __u8 pad[3];
};

#include "service_rewrite.h"

enum svc_row {
    SVC_PREFIX = 4, SVC_LOCAL, SVC_SOURCE, SVC_VIP, SVC_LEGACY, SVC_API,
    SVC_NODE, SVC_NODEPORT, SVC_HOST, SVC_EDGE, SVC_SLOT = 14, SVC_GRANT = 17,
};
enum svc_path { POD, HOST, EDGE };
enum svc_outcome {
    ALLOW_REQUEST, DENY_TENANT, DENY_UNKNOWN, DENY_UNGRANTED, DENY_LEASE,
    DENY_BACKEND, DENY_REPLY, DENY_INTERFACE, DENY_STATE, DENY_EGRESS,
    ALLOW_REPLY, DENY_PACKET, OUTCOMES
};

struct svc_flow {
    struct svc_tuple wire;
    __u64 seen;
    __u32 generation, client_if, path;
    __u32 pad;
};

struct svc_return {
    __u64 expires;
    __u32 ifindex;
    __u32 pad;
};

#define SVC_MAP(name, k, v) struct { \
    __uint(type, BPF_MAP_TYPE_LRU_HASH); \
    __uint(max_entries, 65536); \
    __type(key, k); __type(value, v); \
} name SEC(".maps")

SVC_MAP(tc_svc_fwd, struct svc_tuple, struct svc_flow);
SVC_MAP(tc_svc_rev, struct svc_tuple, struct svc_tuple);
SVC_MAP(tc_svc_return, struct svc_tuple, struct svc_return);

struct {
    __uint(type, BPF_MAP_TYPE_ARRAY);
    __uint(max_entries, 1);
    __type(key, __u32);
    __type(value, __u64);
} tc_svc_lease SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, OUTCOMES);
    __type(key, __u32);
    __type(value, __u64);
} tc_svc_stats SEC(".maps");

static __always_inline int svc_count(__u32 reason)
{
    __u64 *count = bpf_map_lookup_elem(&tc_svc_stats, &reason);
    if (count)
        (*count)++;
    return TC_ACT_SHOT;
}

static __always_inline int svc_live(void)
{
    __u32 zero = 0;
    const __u64 *expires = bpf_map_lookup_elem(&tc_svc_lease, &zero);
    return expires && bpf_ktime_get_boot_ns() < *expires;
}

static __always_inline const struct service_selector *svc_row(void *rows, __u8 kind,
        __be32 ip, __u32 group, __u32 index, __u16 port, __u8 proto)
{
    struct service_selector_key k = {
        .ip = ip, .group = group, .ifindex = index, .port = port, .protocol = proto, .kind = kind,
    };
    return bpf_map_lookup_elem(rows, &k);
}

static __always_inline int svc_vip(void *rows, __be32 ip)
{
    const struct service_selector *cidr = svc_row(rows, SVC_PREFIX, 0, 0, 0, 0, 0);
    return cidr && (ip & cidr->count) == cidr->group;
}

static __always_inline struct svc_tuple svc_reverse(const struct svc_tuple *p)
{
    return (struct svc_tuple){
        .src=p->dst, .dst=p->src, .sport=p->dport, .dport=p->sport, .proto=p->proto,
    };
}

static __always_inline int svc_same(const struct svc_tuple *a, const struct svc_tuple *b)
{
    return a->src == b->src && a->dst == b->dst &&
           a->sport == b->sport && a->dport == b->dport && a->proto == b->proto;
}

static __always_inline __u64 svc_ttl(__u8 proto)
{
    return proto == IPPROTO_TCP ? 7200000000000ULL : 120000000000ULL;
}

static __always_inline int svc_expired(const struct svc_flow *f)
{
    __u64 now = bpf_ktime_get_boot_ns();
    return now > f->seen && now - f->seen > svc_ttl(f->wire.proto);
}

static __always_inline int svc_member(void *rows, const struct svc_tuple *p, __u32 index, __u32 group)
{
    return svc_row(rows, 0, p->src, group, index, 0, 0) &&
           svc_row(rows, SVC_SOURCE, p->src, 0, index, 0, 0);
}

static __always_inline int svc_deny_vip(void *rows, const struct svc_tuple *p, __u32 index)
{
    const struct service_selector *vip = svc_row(rows, SVC_VIP, p->dst, 0, 0, 0, 0);
    if (!vip)
        return svc_count(DENY_UNKNOWN);
    const struct service_selector *client = svc_row(rows, SVC_SOURCE, p->src, 0, index, 0, 0);
    if (client && client->group && vip->group && client->group != vip->group)
        return svc_count(DENY_TENANT);
    return svc_count(DENY_UNGRANTED);
}

static __always_inline __u8 svc_kind(__u32 path)
{
    return path == HOST ? SVC_HOST : (path == EDGE ? SVC_EDGE : 0);
}

// A persistent mapping is only a translation hint. A grant is specific
// to the original VIP and port, protocol, current backend and allocation.
static __always_inline const struct service_selector *svc_grant(void *rows, const struct svc_tuple *p,
        const struct svc_tuple *wire, __u32 path)
{
    return svc_row(rows, SVC_GRANT + path, p->dst, wire->dst, wire->dport, p->dport, p->proto);
}

// Ingress on a Pod veth, VXLAN, the underlay or loopback can carry a
// response. Host-originated replies to a local Pod also reach veth egress.
enum svc_hook { FROM_POD, FROM_TUNNEL, FROM_EDGE, FROM_HOST, TO_POD };

static __always_inline int svc_reply(struct __sk_buff *skb, void *rows, const struct svc_tuple *pkt,
                                      __u32 hook, __be32 node)
{
    const struct svc_tuple *original = bpf_map_lookup_elem(&tc_svc_rev, pkt);
    if (!original)
        return -1;
    struct svc_tuple req = *original;
    struct svc_flow *flow = bpf_map_lookup_elem(&tc_svc_fwd, &req);
    struct svc_tuple wire = svc_reverse(pkt);
    if (!flow || !svc_same(&flow->wire, &wire) || svc_expired(flow) || !svc_live())
        return svc_count(DENY_REPLY);
    const struct service_selector *grant = svc_grant(rows, &req, &wire, flow->path);
    if (!grant || grant->group != flow->generation)
        return svc_count(DENY_REPLY);

    struct veth_tenant *backend = bpf_map_lookup_elem(&tc_podIDs, &pkt->src);
    if (hook == FROM_POD) {
        if (!backend || backend->veth_ifindex != skb->ifindex || grant->count != skb->ifindex)
            return svc_count(DENY_INTERFACE);
    } else if (hook == FROM_TUNNEL) {
        if (!backend || backend->veth_ifindex != (__u32)-1 || grant->count != (__u32)-1)
            return svc_count(DENY_INTERFACE);
    } else if (backend || grant->count || (hook == FROM_EDGE && pkt->src == node)) {
        return svc_count(DENY_INTERFACE);
    }

    __u32 path = flow->path, index = flow->client_if;
    if (path == POD) {
        const struct service_selector *front = svc_row(rows, 0, req.dst, 0, 0, req.dport, req.proto);
        struct veth_tenant *client = bpf_map_lookup_elem(&tc_podIDs, &req.src);
        if (!front || !svc_member(rows, &req, index, front->group) || !client ||
            client->veth_ifindex != index || (hook == TO_POD && skb->ifindex != index))
            return svc_count(DENY_REPLY);
    } else if (hook == TO_POD) {
        return svc_count(DENY_REPLY);
    }
    flow->seen = bpf_ktime_get_boot_ns();
    struct svc_tuple out = svc_reverse(&req);
    if (rewrite_service(skb, pkt, &out))
        return svc_count(DENY_PACKET);
    svc_count(ALLOW_REPLY);
    if (path == EDGE)
        return route_host_service(skb, &out, node);
    if (path == POD && hook != TO_POD)
        return bpf_redirect_peer(index, 0);
    // The host's reverse route to a VIP is lo. Reinstate it as the input
    // device after verification, including on unnumbered CNI interfaces,
    // so reverse path filtering can stay enabled.
    if (path == HOST && hook != FROM_HOST) {
        // eth_type_trans classifies a veth or underlay MAC as OTHERHOST
        // on lo. Its link-layer address is all zeroes.
        __u8 loopback[ETH_ALEN] = {};
        if (bpf_skb_store_bytes(skb, 0, loopback, sizeof(loopback), 0))
            return svc_count(DENY_PACKET);
        return bpf_redirect(1, BPF_F_INGRESS);
    }
    return TC_ACT_OK;
}

#ifdef MISOKUBE_POD_SELECTOR
// After eviction or expiry an established TCP segment must never acquire
// a fresh translation to a potentially different backend.
static __always_inline int svc_initial_syn(struct __sk_buff *skb)
{
    void *data = (void *)(long)skb->data;
    void *end = (void *)(long)skb->data_end;
    struct iphdr *ip = data + sizeof(struct ethhdr);
    if ((void *)(ip + 1) > end)
        return 0;
    const __u8 *tcp = (const __u8 *)ip + ip->ihl * 4;
    // SYN set, FIN/RST/ACK clear.
    return (void *)(tcp + 14) <= end && (tcp[13] & 0x17) == 0x02;
}

// Claim a distinct return tuple before publishing the forward mapping.
// The direct route retains its original source port even if it is opened
// second. A reverse lookup always verifies both halves before translating.
static __noinline int svc_claim(struct svc_tuple *p, struct svc_flow *flow)
{
    __u32 seed = bpf_get_prandom_u32();
    for (__u32 i = 0; i < 16; ++i) {
        flow->wire.sport = 10000 + (seed+i) % 20000;
        if (flow->wire.sport == p->sport)
            continue;
        struct svc_tuple rev = svc_reverse(&flow->wire);
        const struct svc_return *used = bpf_map_lookup_elem(&tc_svc_return, &rev);
        if (used && used->expires > bpf_ktime_get_boot_ns())
            continue;
        const struct svc_tuple *old = bpf_map_lookup_elem(&tc_svc_rev, &rev);
        if (old) {
            struct svc_tuple other = *old;
            const struct svc_flow *prior = bpf_map_lookup_elem(&tc_svc_fwd, &other);
            if (prior && svc_same(&prior->wire, &flow->wire) && !svc_expired(prior))
                continue;
            bpf_map_delete_elem(&tc_svc_rev, &rev);
        }
        if (bpf_map_update_elem(&tc_svc_rev, &rev, p, BPF_NOEXIST))
            continue;
        if (!bpf_map_update_elem(&tc_svc_fwd, p, flow, BPF_NOEXIST))
            return 0;
        bpf_map_delete_elem(&tc_svc_rev, &rev);
        break;
    }
    return -1;
}

static __always_inline int svc_request(struct __sk_buff *skb, void *rows, struct svc_tuple *p,
                                        __u32 path, const struct service_selector *local)
{
    if (!svc_live())
        return svc_count(DENY_LEASE);
    struct service_selector_key frontend = {
        .ip = p->dst, .port = p->dport, .protocol = p->proto, .kind = svc_kind(path),
    };
    const struct service_selector *front = bpf_map_lookup_elem(rows, &frontend);
    __u32 index = path == POD ? skb->ifindex : 0;
    if (!front || (path == POD && !svc_member(rows, p, index, front->group)))
        return svc_deny_vip(rows, p, index);
    __u32 count = front->count & SERVICE_SLOT_MAX;
    if (!count)
        return svc_count(DENY_BACKEND);
    struct svc_flow *flow = bpf_map_lookup_elem(&tc_svc_fwd, p);
    if (flow && svc_expired(flow)) {
        bpf_map_delete_elem(&tc_svc_fwd, p);
        flow = 0;
    }
    if (!flow) {
        if (p->proto == IPPROTO_TCP && !svc_initial_syn(skb))
            return svc_count(DENY_STATE);
        __u32 slot = 1 + bpf_get_hash_recalc(skb) % count;
        __u32 timeout = front->count >> SERVICE_SLOT_BITS;
        if (path == POD && timeout) {
            struct service_selector_key member = {.ip=p->src, .group=front->group, .ifindex=index};
            slot = affinity_slot(rows, &frontend, &member, count, timeout, slot);
        }
        const struct service_selector *target = svc_row(rows, SVC_SLOT + path, p->dst,
                                                          slot, 0, p->dport, p->proto);
        if (!target || !slot)
            return svc_count(DENY_BACKEND);
        struct svc_flow next = {
            .wire = {.src = p->src, .dst = target->group, .dport = target->count, .proto=p->proto},
            .client_if = index, .path = path, .seen = bpf_ktime_get_boot_ns(),
        };
        struct veth_tenant *backend = bpf_map_lookup_elem(&tc_podIDs, &next.wire.dst);
        if (path == EDGE || path == HOST || next.wire.dst == p->src || !backend) {
            next.wire.src = backend && backend->veth_ifindex == (__u32)-1 ? local->count : local->group;
            // Host API calls from local CoreDNS need a routable Pod source
            // when the endpoint runs on this node.
            if (path == POD && next.wire.dst == local->group)
                next.wire.src = p->src;
        }
        const struct service_selector *grant = svc_grant(rows, p, &next.wire, path);
        if (!grant || !next.wire.src)
            return svc_count(DENY_BACKEND);
        if (backend ? backend->veth_ifindex != grant->count : grant->count != 0)
            return svc_count(DENY_INTERFACE);
        next.generation = grant->group;
        svc_claim(p, &next);
        flow = bpf_map_lookup_elem(&tc_svc_fwd, p);
        if (!flow)
            return svc_count(DENY_STATE);
    }
    if (flow->path != path || flow->client_if != index)
        return svc_count(DENY_STATE);
    struct svc_tuple wire = flow->wire, rev = svc_reverse(&wire);
    const struct svc_tuple *owner = bpf_map_lookup_elem(&tc_svc_rev, &rev);
    if (!owner || !svc_same(owner, p))
        return svc_count(DENY_STATE);
    const struct service_selector *grant = svc_grant(rows, p, &wire, path);
    if (!grant || grant->group != flow->generation)
        return svc_count(DENY_BACKEND);
    struct veth_tenant *backend = bpf_map_lookup_elem(&tc_podIDs, &wire.dst);
    __u32 out_if = grant->count;
    if (backend ? backend->veth_ifindex != out_if : out_if != 0)
        return svc_count(DENY_INTERFACE);
    flow->seen = bpf_ktime_get_boot_ns();
    if (rewrite_service(skb, p, &wire))
        return svc_count(DENY_PACKET);
    svc_count(ALLOW_REQUEST);
    if (out_if && out_if != (__u32)-1)
        return bpf_redirect_peer(out_if, 0);
    if (path != POD || wire.src != p->src)
        return route_host_service(skb, &wire, local->group);
    return TC_ACT_OK;
}
#endif
#endif
