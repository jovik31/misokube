#ifndef MISOKUBE_SERVICE_ENTRY_H
#define MISOKUBE_SERVICE_ENTRY_H

#include "service_nat.h"

// Only host-initiated packets may create a return grant for a restricted
// Pod. A direct Pod route still goes through both tenant identity checks.
static __always_inline int svc_remember(const struct svc_tuple *p, __u32 index)
{
    struct svc_tuple reply = svc_reverse(p);
    struct svc_return value = {
        .expires = bpf_ktime_get_boot_ns() + svc_ttl(p->proto), .ifindex = index,
    };
    return bpf_map_update_elem(&tc_svc_return, &reply, &value, BPF_ANY);
}

// A negative result means the unmodified packet still needs ordinary
// Pod-to-Pod or VXLAN processing. Never fall through after an skb write.
static __always_inline int svc_ingress(struct __sk_buff *skb, __u32 hook)
{
    void *data = (void *)(long)skb->data;
    void *end = (void *)(long)skb->data_end;
    struct ethhdr *eth = data;
    if ((void *)(eth+1) > end)
        return TC_ACT_SHOT;
    if (eth->h_proto != bpf_htons(ETH_P_IP))
        return eth->h_proto == bpf_htons(ETH_P_ARP) || hook == FROM_HOST || hook == FROM_EDGE ?
            TC_ACT_OK : TC_ACT_SHOT;
    struct iphdr *ip = (void *)(eth + 1);
    if ((void *)(ip+1) > end || ip->ihl < 5 || ip->version != 4)
        return TC_ACT_SHOT;
    struct svc_tuple p = {.src=ip->saddr, .dst=ip->daddr, .proto=ip->protocol};
    struct veth_tenant *src = bpf_map_lookup_elem(&tc_podIDs, &p.src);
    struct veth_tenant *dst = bpf_map_lookup_elem(&tc_podIDs, &p.dst);
#ifdef MISOKUBE_NATIVE_POD
    if (hook == FROM_POD && (!src || src->veth_ifindex != skb->ifindex ||
                             !same_service_tenant(my_tenant, src->tenant)))
        return svc_count(DENY_INTERFACE);
#endif
    void *rows = active_service_selectors();
    if (!rows)
        return hook == FROM_EDGE || hook == FROM_HOST ? TC_ACT_OK : TC_ACT_SHOT;
    const struct service_selector *local = svc_row(rows, SVC_LOCAL, 0, 0, 0, 0, 0);
    if (!local)
        return hook == FROM_EDGE || hook == FROM_HOST ? TC_ACT_OK : TC_ACT_SHOT;

    int vip = svc_vip(rows, p.dst);
    int valid = !parse_l4(end, ip, &p.sport, &p.dport) && p.sport && p.dport &&
                valid_service_packet(skb, ip, end);
    if (valid) {
        int action = svc_reply(skb, rows, &p, hook, local->group);
        if (action >= 0)
            return action;
    }
    if (hook == TO_POD) {
        if (!dst || dst->veth_ifindex != skb->ifindex)
            return svc_count(DENY_INTERFACE);
#ifdef MISOKUBE_NATIVE_POD
        // Direct forwarding via Linux must have passed the veth or tunnel
        // ingress check. Managed Service delivery uses redirect_peer.
        if (src && (!(skb->mark & POD_FORWARD_MARK) ||
                    !same_service_tenant(my_tenant, src->tenant) ||
                    !is_current_direct_pair(ip, my_tenant)))
            return svc_count(DENY_INTERFACE);
#endif
        if (valid && !src && !svc_vip(rows, p.src) && svc_live())
            svc_remember(&p, skb->ifindex);
        return TC_ACT_OK;
    }
    if (hook == FROM_TUNNEL)
        return vip ? TC_ACT_SHOT : -1;
#ifdef MISOKUBE_POD_SELECTOR
    if (hook == FROM_EDGE) {
        if (vip)
            return TC_ACT_SHOT;
        if (p.proto != IPPROTO_TCP || p.dst != local->group)
            return TC_ACT_OK;
        if (!svc_row(rows, SVC_EDGE, p.dst, 0, 0, p.dport, p.proto)) {
            // A withdrawn NodePort must never fall through to a host socket
            // while its original connection is still tracked.
            const struct svc_flow *prior = bpf_map_lookup_elem(&tc_svc_fwd, &p);
            if (prior && prior->path == EDGE && !svc_expired(prior))
                return svc_count(DENY_BACKEND);
            return TC_ACT_OK;
        }
        if (!valid || src || svc_vip(rows, p.src))
            return svc_count(DENY_PACKET);
        return svc_request(skb, rows, &p, EDGE, local);
    }
    if (vip) {
        if (!valid || (hook == FROM_HOST && p.src != local->group))
            return svc_count(DENY_PACKET);
        return svc_request(skb, rows, &p, hook == FROM_HOST ? HOST : POD, local);
    }
    if (hook == FROM_HOST)
        return TC_ACT_OK;

    if (!svc_live() || !svc_row(rows, SVC_SOURCE, p.src, 0, skb->ifindex, 0, 0))
        return svc_count(DENY_LEASE);
    if (dst) {
        if (valid)
            svc_remember(&p, 0);
        return -1;
    }
    if (valid) {
        const struct svc_return *ret = bpf_map_lookup_elem(&tc_svc_return, &p);
        if (ret && ret->ifindex == skb->ifindex && ret->expires > bpf_ktime_get_boot_ns())
            return TC_ACT_OK;
    }
    if (p.proto == IPPROTO_TCP && svc_row(rows, SVC_NODE, p.dst, 0, 0, 0, 0) &&
        (!valid || svc_row(rows, SVC_NODEPORT, 0, 0, 0, p.dport, 0)))
        return svc_count(DENY_EGRESS);
    if (svc_row(rows, SVC_LEGACY, p.src, 0, skb->ifindex, 0, 0))
        return TC_ACT_OK;
    if (valid && p.proto == IPPROTO_TCP &&
        svc_row(rows, SVC_API, p.src, p.dst, skb->ifindex, p.dport, 0))
        return TC_ACT_OK;
#endif
    return svc_count(DENY_EGRESS);
}

#endif
