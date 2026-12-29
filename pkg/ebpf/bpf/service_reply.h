#ifndef MISOKUBE_SERVICE_REPLY_H
#define MISOKUBE_SERVICE_REPLY_H

// Keep this bit in sync with serviceConntrackMark in the NodeAgent guard.
#define SERVICE_CONNTRACK_MARK (1U << 30)
#define SERVICE_CONNTRACK_REPLY 1
// Keep this packet mark in sync with podForwardMark in the NodeAgent guard.
#define POD_FORWARD_MARK (1U << 29)
#define DNS_BACKEND_MAX_ENTRIES 4096

static __always_inline int is_tcp_or_udp(const struct iphdr *ip)
{
    return ip->protocol == IPPROTO_TCP || ip->protocol == IPPROTO_UDP;
}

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
    return port == 53 && is_tcp_or_udp(ip) &&
           !(bpf_ntohs(ip->frag_off) & 0x3fff);
}

static __always_inline int is_service_default_tenant(const volatile char *tenant)
{
    return tenant[0] == 'd' && tenant[1] == 'e' && tenant[2] == 'f' &&
           tenant[3] == 'a' && tenant[4] == 'u' && tenant[5] == 'l' &&
           tenant[6] == 't' && tenant[7] == '\0';
}

struct direct_identity {
    char tenant[64];
    __u64 expires;
};

// The loader zero-pads every name to 64 bytes. Compare the entire identity,
// including padding, on every packet. Both map fields start at offset zero
// in aligned BPF map values. my_tenant is aligned explicitly in tc_router.
typedef __u64 tenant_word __attribute__((may_alias));
_Static_assert(__builtin_offsetof(struct veth_tenant, tenant) == 0 &&
               __builtin_offsetof(struct direct_identity, tenant) == 0 &&
               sizeof(((struct veth_tenant *)0)->tenant) == 64 &&
               sizeof(((struct direct_identity *)0)->tenant) == 64,
               "tenant identity layout changed");

static __always_inline int same_service_tenant(const volatile char *a,
                                               const volatile char *b)
{
    const volatile tenant_word *left = (const volatile tenant_word *)a;
    const volatile tenant_word *right = (const volatile tenant_word *)b;
#pragma unroll
    for (int i = 0; i < 64 / sizeof(tenant_word); i++) {
        if (left[i] != right[i])
            return 0;
    }
    return 1;
}

struct direct_identities {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, 4096);
    __type(key, __be32);
    __uint(value_size, sizeof(struct direct_identity));
};

struct {
    __uint(type, BPF_MAP_TYPE_ARRAY_OF_MAPS);
    __uint(max_entries, 1);
    __type(key, __u32);
    __array(values, struct direct_identities);
} tc_direct_ids SEC(".maps");

static __always_inline int is_current_direct_pair(struct iphdr *ip,
                                                  const volatile char *tenant)
{
    const __u32 zero = 0;
    void *identities = bpf_map_lookup_elem(&tc_direct_ids, &zero);
    if (!identities)
        return 0;
    const struct direct_identity *src = bpf_map_lookup_elem(identities, &ip->saddr);
    const struct direct_identity *dst = bpf_map_lookup_elem(identities, &ip->daddr);
    __u64 now = bpf_ktime_get_boot_ns();
    return src && dst && now < src->expires && now < dst->expires &&
           same_service_tenant(src->tenant, tenant) && same_service_tenant(dst->tenant, tenant);
}

static __always_inline int drop_service_traffic(struct pkt_stats *stats)
{
    if (stats)
        stats->dropped++;
    return TC_ACT_SHOT;
}

#ifndef MISOKUBE_NATIVE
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

static __always_inline int is_marked_reply(struct __sk_buff *skb,
                                           struct iphdr *ip,
                                           __u16 src_port, __u16 dst_port,
                                           __u32 mask, __u32 mark)
{
    if (!is_tcp_or_udp(ip))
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

    int authorized = opts.dir == SERVICE_CONNTRACK_REPLY && (ct->mark & mask) == mark;
    bpf_ct_release(ct);
    return authorized;
}

static __always_inline int is_authorized_service_reply(struct __sk_buff *skb,
                                                        struct iphdr *ip,
                                                        __u16 src_port, __u16 dst_port)
{
    return is_marked_reply(skb, ip, src_port, dst_port,
                           SERVICE_CONNTRACK_MARK, SERVICE_CONNTRACK_MARK);
}

#endif

#endif
