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

char _license[] SEC("license") = "GPL";
