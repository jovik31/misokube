#ifndef MISOKUBE_SERVICE_REPLY_H
#define MISOKUBE_SERVICE_REPLY_H

// Keep this bit in sync with serviceConntrackMark in the NodeAgent guard.
#define SERVICE_CONNTRACK_MARK (1U << 30)
#define SERVICE_CONNTRACK_REPLY 1
#define DNS_BACKEND_MAX_ENTRIES 4096

struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, DNS_BACKEND_MAX_ENTRIES);
    __type(key, __be32);
    __type(value, __u8);
} tc_dns_backends SEC(".maps");

static __always_inline int is_dns_backend(__be32 ip)
{
    return bpf_map_lookup_elem(&tc_dns_backends, &ip) != NULL;
}

static __always_inline int is_dns_port(const struct iphdr *ip, __u16 port)
{
    return port == 53 && (ip->protocol == IPPROTO_TCP || ip->protocol == IPPROTO_UDP) &&
           !(bpf_ntohs(ip->frag_off) & 0x3fff);
}

static __always_inline int is_service_default_tenant(const volatile char *tenant)
{
    return tenant[0] == 'd' && tenant[1] == 'e' && tenant[2] == 'f' &&
           tenant[3] == 'a' && tenant[4] == 'u' && tenant[5] == 'l' &&
           tenant[6] == 't' && tenant[7] == '\0';
}

static __always_inline int same_service_tenant(const volatile char *a,
                                                const volatile char *b)
{
    for (int i = 0; i < 64; i++) {
        char c = a[i];
        if (c != b[i])
            return 0;
        if (!c)
            return 1;
    }
    return 1;
}

static __always_inline int drop_service_traffic(struct pkt_stats *stats)
{
    if (stats)
        stats->dropped++;
    return TC_ACT_SHOT;
}

struct nf_conn {
    __u32 mark;
} __attribute__((preserve_access_index));

struct bpf_ct_opts {
    __s32 netns_id;
    __s32 error;
    __u8 l4proto;
    __u8 dir;
    __u8 reserved[2];
};

extern struct nf_conn *bpf_skb_ct_lookup(struct __sk_buff *skb,
                                         struct bpf_sock_tuple *tuple,
                                         __u32 tuple_size,
                                         struct bpf_ct_opts *opts,
                                         __u32 opts_size) __ksym;
extern void bpf_ct_release(struct nf_conn *ct) __ksym;

static __always_inline int is_authorized_service_reply(struct __sk_buff *skb,
                                                        struct iphdr *ip,
                                                        __u16 src_port, __u16 dst_port)
{
    if (ip->protocol != IPPROTO_TCP && ip->protocol != IPPROTO_UDP)
        return 0;
    if (!src_port || !dst_port || (bpf_ntohs(ip->frag_off) & 0x3fff))
        return 0;

    struct bpf_sock_tuple tuple = {
        .ipv4 = {
            .saddr = ip->saddr,
            .daddr = ip->daddr,
            .sport = bpf_htons(src_port),
            .dport = bpf_htons(dst_port),
        },
    };
    struct bpf_ct_opts opts = {
        .netns_id = -1,
        .l4proto = ip->protocol,
    };
    struct nf_conn *ct = bpf_skb_ct_lookup(skb, &tuple, sizeof(tuple.ipv4),
                                           &opts, sizeof(opts));
    if (!ct)
        return 0;

    int authorized = opts.dir == SERVICE_CONNTRACK_REPLY && (ct->mark & SERVICE_CONNTRACK_MARK);
    bpf_ct_release(ct);
    return authorized;
}

#endif
