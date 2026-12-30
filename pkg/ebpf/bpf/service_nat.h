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
    SVC_POD_PREFIX = 20, SVC_INFRA,
};
enum svc_path { POD, HOST, EDGE, MASQ };
enum svc_outcome {
    ALLOW_REQUEST, DENY_TENANT, DENY_UNKNOWN, DENY_UNGRANTED, DENY_LEASE,
    DENY_BACKEND, DENY_REPLY, DENY_INTERFACE, DENY_STATE, DENY_EGRESS,
    ALLOW_REPLY, DENY_PACKET, OUTCOMES
};

struct svc_flow {
    struct svc_tuple wire;
    __u64 seen;
    __u32 generation, client_if, path;
    __u32 state;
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

#include "service_flow.h"
#include "service_quota.h"

static __always_inline int svc_member(void *rows, const struct svc_tuple *p, __u32 index, __u32 group)
{
    return svc_row(rows, 0, p->src, group, index, 0, 0) &&
           svc_row(rows, SVC_SOURCE, p->src, 0, index, 0, 0);
}

// Apply the same outbound exceptions at the source veth, on the uplink,
// and to translated replies. The caller verifies the source binding.
static __always_inline int svc_egress_allowed(void *rows, const struct svc_tuple *p,
                                               __u32 index, int valid)
{
    if (p->proto == IPPROTO_TCP && svc_row(rows, SVC_NODE, p->dst, 0, 0, 0, 0) &&
        (!valid || svc_row(rows, SVC_NODEPORT, 0, 0, 0, p->dport, 0)))
        return 0;
    if (svc_row(rows, SVC_LEGACY, p->src, 0, index, 0, 0))
        return 1;
    return valid && p->proto == IPPROTO_TCP &&
           svc_row(rows, SVC_API, p->src, p->dst, index, p->dport, 0);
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

#ifdef MISOKUBE_MASQUERADE
#include "service_masq.h"
#endif

static __always_inline int svc_reply(struct __sk_buff *skb, void *rows, const struct svc_tuple *pkt,
                                      __u32 hook, __be32 node)
{
    const struct svc_tuple *original = bpf_map_lookup_elem(&tc_svc_rev, pkt);
    if (!original) {
        // A missing reverse LRU entry must not turn a delayed reply into
        // ordinary direct traffic during the port's quiet period.
        if (bpf_map_lookup_elem(&tc_svc_ports, pkt))
            return svc_count(DENY_REPLY);
        return -1;
    }
    struct svc_tuple req = *original;
    struct svc_flow *flow = bpf_map_lookup_elem(&tc_svc_fwd, &req);
    struct svc_tuple wire = svc_reverse(pkt);
    if (!flow || !svc_same(&flow->wire, &wire) || svc_expired(flow) || !svc_live())
        return svc_count(DENY_REPLY);
    __u32 path = flow->path;
    if (path == MASQ) {
#ifdef MISOKUBE_MASQUERADE
        if (hook == FROM_EDGE)
            return masq_reply(skb, rows, pkt, &req, flow);
#endif
        return svc_count(DENY_REPLY);
    }
    const struct service_selector *grant = svc_grant(rows, &req, &wire, path);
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

    __u32 index = flow->client_if;
    if (path == POD) {
        const struct service_selector *front = svc_row(rows, 0, req.dst, 0, 0, req.dport, req.proto);
        struct veth_tenant *client = bpf_map_lookup_elem(&tc_podIDs, &req.src);
        if (!front || !svc_member(rows, &req, index, front->group) || !client ||
            client->veth_ifindex != index || (hook == TO_POD && skb->ifindex != index))
            return svc_count(DENY_REPLY);
    } else if (hook == TO_POD) {
        return svc_count(DENY_REPLY);
    }
    if (svc_touch(flow, svc_tcp_header(skb), 1))
        return svc_count(DENY_REPLY);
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
// Keep the bounded port search separate from the publication paths.
__noinline int svc_reserve_port(__u16 original, struct svc_flow *flow,
                                struct svc_reservation *pending, int infra)
{
    if (!flow || !pending)
        return -1;
    __u32 seed = bpf_get_prandom_u32() % 18000;
    pending->release = bpf_ktime_get_boot_ns() + SVC_QUIET;
    // A coprime stride samples the whole range instead of a contiguous
    // block when many clients connect to the same backend.
    for (__u32 i = 0; i < 64; ++i) {
        // Keep separate fallback ranges for trusted Pod and host traffic
        // even when a shared SNAT address and backend are saturated.
        __u32 n = seed + i * 7919;
        if (i >= 32 && (infra || flow->path == HOST))
            flow->wire.sport = (flow->path == HOST ? 29000 : 28000) + n % 1000;
        else
            flow->wire.sport = 10000 + n % 18000;
        if (flow->wire.sport == original)
            continue;
        struct svc_tuple rev = svc_reverse(&flow->wire);
        const struct svc_return *used = bpf_map_lookup_elem(&tc_svc_return, &rev);
        if (used && used->expires > bpf_ktime_get_boot_ns())
            continue;
        if (bpf_map_lookup_elem(&tc_svc_rev, &rev))
            continue;
        long err = bpf_map_update_elem(&tc_svc_ports, &rev, pending, BPF_NOEXIST);
        if (err == -17) // EEXIST
            continue;
        if (err) {
            svc_event(RESERVATION_FULL);
            return -1;
        }
        return 0;
    }
    svc_event(PORT_EXHAUSTED);
    return -1;
}

// Claim both keys before sending the first packet. A reservation is never
// stolen, even if an LRU entry goes missing during a competing allocation.
static __always_inline int svc_claim(struct svc_tuple *p, struct svc_flow *flow,
                                      struct svc_reservation *pending, const struct svc_charge *charge,
                                      int infra)
{
    if (svc_reserve_port(p->sport, flow, pending, infra))
        return -1;
    struct svc_tuple rev = svc_reverse(&flow->wire);
    if (charge && bpf_map_update_elem(&tc_svc_charge, &rev, charge, BPF_NOEXIST))
        goto failed;
    if (bpf_map_update_elem(&tc_svc_rev, &rev, p, BPF_NOEXIST))
        goto uncharge;
    // The original tuple's stripe is held. Publish only after both
    // claims succeed so pressure cannot tear down the previous flow.
    if (bpf_map_update_elem(&tc_svc_fwd, p, flow, BPF_ANY)) {
        bpf_map_delete_elem(&tc_svc_rev, &rev);
        goto uncharge;
    }
    struct svc_reservation *hold = bpf_map_lookup_elem(&tc_svc_ports, &rev);
    if (hold)
        hold->release = 0;
    return 0;

uncharge:
    if (charge)
        bpf_map_delete_elem(&tc_svc_charge, &rev);
failed:
    bpf_map_delete_elem(&tc_svc_ports, &rev);
    return -1;
}

// Charge a Pod's own tenant, including shared DNS, or the registered
// backend's tenant for an external NodePort. Host clients stay independent.
// A global BPF function lets the verifier check admission once, independent
// of the caller's selector, affinity and TCP state branches.
__noinline int svc_open(struct svc_tuple *p, struct svc_flow *next,
                        struct svc_reservation *pending, int infra)
{
    if (!p || !next || !pending)
        return -1;
    if (next->path == HOST)
        return svc_claim(p, next, pending, 0, 0);
    int pod_source = next->path == POD || next->path == MASQ;
    __be32 ip = pod_source ? p->src : next->wire.dst;
    const struct veth_tenant *owner = bpf_map_lookup_elem(&tc_podIDs, &ip);
    if (!owner || !owner->tenant[0] ||
        (pod_source && owner->veth_ifindex != next->client_if))
        return -1;
    struct svc_charge charge = {.original = *p, .active = 1};
    __builtin_memcpy(charge.tenant.name, owner->tenant, sizeof(charge.tenant.name));
    __u32 zero = 0;
    const struct svc_limits *limit = bpf_map_lookup_elem(&tc_svc_limits, &zero);
    if (!limit || !limit->flows || !limit->reservations)
        return -1;
    struct svc_usage *node = svc_account(&svc_node_key);
    struct svc_usage *q = svc_account(&charge.tenant);
    if (!node || !q)
        return -1;

    struct svc_charge *old = 0;
    const struct svc_flow *prior = bpf_map_lookup_elem(&tc_svc_fwd, p);
    if (prior) {
        struct svc_tuple rev = svc_reverse(&prior->wire);
        old = bpf_map_lookup_elem(&tc_svc_charge, &rev);
        if (old && (!old->active || !svc_same(&old->original, p)))
            old = 0;
    }
    int transfer = old && svc_same_owner(&old->tenant, &charge.tenant);
    __u32 extra = infra ? SVC_TENANT_EXTRA : 0;
    if (svc_admit(q, transfer, limit->flows + extra, limit->reservations + 2 * extra))
        return -1;
    // A replacement can change tenants, but always transfers its node
    // slot. The old port remains charged to both budgets during its hold.
    extra = infra ? SVC_NODE_EXTRA : 0;
    if (svc_admit(node, old != 0, SVC_NODE_FLOWS + extra, SVC_NODE_PORTS + 2 * extra)) {
        svc_refund(q, transfer);
        return -1;
    }
    if (svc_claim(p, next, pending, &charge, infra)) {
        svc_refund(node, old != 0);
        svc_refund(q, transfer);
        return -1;
    }
    if (old) {
        if (!transfer) {
            struct svc_usage *prior_q = bpf_map_lookup_elem(&tc_svc_quota, &old->tenant);
            if (prior_q)
                __sync_fetch_and_sub(&prior_q->flows, 1);
        }
        old->active = 0;
    }
    return 0;
}

static __always_inline int svc_current(void *rows, const struct svc_tuple *p,
        const struct svc_flow *flow, __u32 path, __u32 index, struct svc_tcp tcp)
{
    if (!flow || flow->path != path || flow->client_if != index ||
        svc_expired(flow) || (flow->state & SVC_RESET))
        return 0;
    struct svc_tuple rev = svc_reverse(&flow->wire);
    if (svc_initial_syn(tcp)) {
        const struct svc_reservation *r = bpf_map_lookup_elem(&tc_svc_ports, &rev);
        if (!r || !(flow->state & SVC_SYN) || r->isn != tcp.seq || (flow->state & SVC_BOTH_FIN))
            return 0;
    }
    const struct svc_tuple *owner = bpf_map_lookup_elem(&tc_svc_rev, &rev);
    if (!owner || !svc_same(owner, p))
        return 0;
#ifdef MISOKUBE_MASQUERADE
    if (path == MASQ)
        return masq_current(rows, p, flow);
#endif
    const struct service_selector *grant = svc_grant(rows, p, &flow->wire, path);
    return grant && grant->group == flow->generation;
}

// Services and outbound masquerading share the tuple lock, replay
// protection, tenant budget and port allocator.
static __always_inline struct svc_flow *svc_bind(void *rows, struct svc_tuple *p,
        struct svc_flow *next, struct svc_tcp tcp)
{
    struct svc_flow *flow;
    __u32 path = next->path, index = next->client_if;
    if (p->proto == IPPROTO_TCP)
        next->state = SVC_SYN;
    __u32 *lock = svc_try_lock(p);
    if (!lock) {
        svc_event(STATE_BUSY);
        return NULL;
    }
    // Recheck after serialization. A racing SYN retransmission or UDP
    // datagram can already have installed a usable mapping.
    flow = bpf_map_lookup_elem(&tc_svc_fwd, p);
    if (!svc_current(rows, p, flow, path, index, tcp)) {
        int replacing = flow != 0;
        struct svc_reservation pending = {.isn = tcp.seq, .ack = tcp.seq + 1};
        if (flow && (flow->state & SVC_SYN)) {
            struct svc_tuple rev = svc_reverse(&flow->wire);
            const struct svc_reservation *r = bpf_map_lookup_elem(&tc_svc_ports, &rev);
            if (r && !svc_expired(flow)) {
                // A replay of the preceding SYN cannot replace its successor.
                if (r->has_prior && r->prior_isn == tcp.seq && r->isn != tcp.seq) {
                    svc_unlock(lock);
                    return NULL;
                }
                pending.prior_isn = r->isn;
                pending.has_prior = 1;
            }
        }
        // Only policy-verified frontends and exact syncer API exceptions
        // may use headroom. Never classify by destination port alone.
        int infra = (path == POD && svc_row(rows, SVC_INFRA, p->dst, 0, 0, p->dport, p->proto)) ||
                    (path == MASQ && p->proto == IPPROTO_TCP &&
                     svc_row(rows, SVC_API, p->src, p->dst, index, p->dport, 0));
        struct svc_tuple previous = {};
        if (flow)
            previous = svc_reverse(&flow->wire);
        if (!svc_open(p, next, &pending, infra)) {
            // Drop the superseded reverse lookup immediately. tc_svc_ports
            // still rejects late replies for the whole quiet period.
            if (replacing) {
                // A stale forward entry can outlive a lost reverse entry
                // and its hold. The new claim may then reuse that tuple.
                struct svc_tuple current = svc_reverse(&next->wire);
                const struct svc_tuple *owner = bpf_map_lookup_elem(&tc_svc_rev, &previous);
                if (!svc_same(&previous, &current) && owner && svc_same(owner, p))
                    bpf_map_delete_elem(&tc_svc_rev, &previous);
            }
            svc_event(replacing ? REPLACED_FLOW : NEW_FLOW);
        }
    }
    svc_unlock(lock);
    flow = bpf_map_lookup_elem(&tc_svc_fwd, p);
    if (!flow || !svc_current(rows, p, flow, path, index, tcp))
        return NULL;
    return flow;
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
    struct svc_tcp tcp = svc_tcp_header(skb);
    if (!svc_current(rows, p, flow, path, index, tcp)) {
        // Only a new transport request may rebind. Never retarget data,
        // a FIN, or an ACK from an old TCP connection.
        if (p->proto == IPPROTO_TCP && !svc_initial_syn(tcp))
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
        flow = svc_bind(rows, p, &next, tcp);
        if (!flow)
            return svc_count(DENY_STATE);
    }
    struct svc_tuple wire = flow->wire;
    const struct service_selector *grant = svc_grant(rows, p, &wire, path);
    if (!grant || grant->group != flow->generation)
        return svc_count(DENY_BACKEND);
    struct veth_tenant *backend = bpf_map_lookup_elem(&tc_podIDs, &wire.dst);
    __u32 out_if = grant->count;
    if (backend ? backend->veth_ifindex != out_if : out_if != 0)
        return svc_count(DENY_INTERFACE);
    if (svc_touch(flow, tcp, 0))
        return svc_count(DENY_STATE);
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
