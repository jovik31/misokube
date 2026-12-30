#ifndef MISOKUBE_SERVICE_MASQ_H
#define MISOKUBE_SERVICE_MASQ_H

// Echo requests and replies carry the same identifier. Model it as a
// source port on the request and a destination port on the reply. Zero
// is a valid original identifier. Do not treat ICMP errors as Echo.
static __always_inline int masq_echo(struct __sk_buff *skb, const struct iphdr *ip,
                                     void *end, struct svc_tuple *p, int reply)
{
    __u32 ihl = ip->ihl * 4;
    __u32 length = bpf_ntohs(ip->tot_len);
    const __u8 *echo = (const __u8 *)ip + ihl;
    if (p->proto != IPPROTO_ICMP || (ip->frag_off & bpf_htons(0x3fff)) ||
        length < ihl + 8 || length + sizeof(struct ethhdr) > skb->len ||
        (void *)(echo + 8) > end || echo[0] != (reply ? 0 : 8) || echo[1])
        return 0;
    __be16 id;
    __builtin_memcpy(&id, echo + 4, sizeof(id));
    if (reply)
        p->dport = bpf_ntohs(id);
    else
        p->sport = bpf_ntohs(id);
    return 1;
}

// Unlike TCP and UDP, Echo has no pseudo-header. Only the identifier
// contributes to the ICMP checksum. The sequence number stays unchanged.
static __always_inline int masq_rewrite(struct __sk_buff *skb, const struct svc_tuple *from,
                                        const struct svc_tuple *to, int reply)
{
    if (from->proto != IPPROTO_ICMP)
        return rewrite_service(skb, from, to);
    void *data = (void *)(long)skb->data;
    void *end = (void *)(long)skb->data_end;
    const struct iphdr *ip = data + sizeof(struct ethhdr);
    if ((void *)(ip + 1) > end)
        return -1;
    __u32 icmp = sizeof(struct ethhdr) + ip->ihl * 4;
    __u32 check = sizeof(struct ethhdr) + __builtin_offsetof(struct iphdr, check);
    __u32 addr = sizeof(struct ethhdr) + (reply ? __builtin_offsetof(struct iphdr, daddr)
                                                : __builtin_offsetof(struct iphdr, saddr));
    __be32 old_ip = reply ? from->dst : from->src;
    __be32 new_ip = reply ? to->dst : to->src;
    __be16 old_id = bpf_htons(reply ? from->dport : from->sport);
    __be16 new_id = bpf_htons(reply ? to->dport : to->sport);
    return bpf_l3_csum_replace(skb, check, old_ip, new_ip, 4) ||
           bpf_l4_csum_replace(skb, icmp + 2, old_id, new_id, 2) ||
           bpf_skb_store_bytes(skb, addr, &new_ip, 4, BPF_F_INVALIDATE_HASH) ||
           bpf_skb_store_bytes(skb, icmp + 4, &new_id, 2, BPF_F_INVALIDATE_HASH);
}

// Reauthorize both directions from the current snapshot. The lookup is
// independent of the order in which tenants appear in an update.
static __always_inline const struct service_selector *masq_grant(void *rows,
        const struct svc_tuple *p, __u32 index)
{
    const struct service_selector *source = svc_row(rows, SVC_SOURCE, p->src, 0, index, 0, 0);
    if (!source || svc_vip(rows, p->dst) || !svc_egress_allowed(rows, p, index, 1))
        return NULL;
    return source;
}

static __always_inline int masq_current(void *rows, const struct svc_tuple *req,
                                        const struct svc_flow *flow)
{
    const struct service_selector *local = svc_row(rows, SVC_LOCAL, 0, 0, 0, 0, 0);
    const struct service_selector *cidr = svc_row(rows, SVC_POD_PREFIX, 0, 0, 0, 0, 0);
    if (!local || !cidr || !cidr->count || (req->src & cidr->count) != cidr->group ||
        (req->dst & cidr->count) == cidr->group || req->dst == local->group ||
        flow->wire.src != local->group || flow->wire.dst != req->dst ||
        flow->wire.dport != req->dport || flow->wire.proto != req->proto)
        return 0;
    const struct service_selector *src = masq_grant(rows, req, flow->client_if);
    if (!src || src->count != flow->generation)
        return 0;
    const struct veth_tenant *client = bpf_map_lookup_elem(&tc_podIDs, &req->src);
    if (!client || client->veth_ifindex != flow->client_if)
        return 0;
    struct svc_tuple rev = svc_reverse(&flow->wire);
    const struct svc_charge *charge = bpf_map_lookup_elem(&tc_svc_charge, &rev);
    return charge && charge->active && svc_same(&charge->original, req) &&
           svc_same_owner(&charge->tenant, (const struct svc_tenant *)client->tenant);
}

static __always_inline int masq_reply(struct __sk_buff *skb, void *rows, const struct svc_tuple *pkt,
                                      const struct svc_tuple *req, struct svc_flow *flow)
{
    if (!masq_current(rows, req, flow) || svc_touch(flow, svc_tcp_header(skb), 1))
        return svc_count(DENY_REPLY);
    struct svc_tuple out = svc_reverse(req);
    if (masq_rewrite(skb, pkt, &out, 1))
        return svc_count(DENY_PACKET);
    return bpf_redirect_peer(flow->client_if, 0);
}
#endif
