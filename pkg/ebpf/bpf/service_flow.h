#ifndef MISOKUBE_SERVICE_FLOW_H
#define MISOKUBE_SERVICE_FLOW_H

// State occupies the former padding word of the 40-byte pinned flow.
// Keep the original path and tuple intact for surviving programs.
#define SVC_SYN       (1U << 0)
#define SVC_REPLY     (1U << 1)
#define SVC_FIN_REQ   (1U << 2)
#define SVC_FIN_RESP  (1U << 3)
#define SVC_RESET     (1U << 4)
#define SVC_BOTH_FIN  (SVC_FIN_REQ | SVC_FIN_RESP)
#define SVC_SECOND    1000000000ULL
#define SVC_QUIET     (120 * SVC_SECOND)

struct svc_reservation {
    __u64 release;
    __u32 isn, prior_isn, ack, has_prior;
};

// The reverse LRU can lose an entry independently. Reserve its wire tuple
// separately until a full quiet period after the pair is gone. Never evict
// another connection's reservation to admit a new one.
struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, 131072);
    __type(key, struct svc_tuple);
    __type(value, struct svc_reservation);
} tc_svc_ports SEC(".maps");

// Only creation, replacement and collection contend for a stripe. No
// spinning and no sleeping across a map operation. Ordinary packets and
// replies update the existing entry in place.
struct {
    __uint(type, BPF_MAP_TYPE_ARRAY);
    __uint(max_entries, 16384);
    __type(key, __u32);
    __type(value, __u32);
} tc_svc_busy SEC(".maps");

enum svc_event {
    NEW_FLOW, REPLACED_FLOW, PORT_EXHAUSTED, RESERVATION_FULL,
    FLOW_EXPIRED, PORT_RELEASED, STATE_BUSY, EVENTS
};
struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, EVENTS);
    __type(key, __u32);
    __type(value, __u64);
} tc_svc_life SEC(".maps");

static __always_inline void svc_event(__u32 reason)
{
    __u64 *count = bpf_map_lookup_elem(&tc_svc_life, &reason);
    if (count)
        (*count)++;
}

static __always_inline __u32 *svc_try_lock(const struct svc_tuple *p)
{
    __u32 h = p->src ^ p->dst ^ ((__u32)p->sport << 16) ^ p->dport ^ p->proto;
    h = (h * 2654435761U) >> 18;
    __u32 *lock = bpf_map_lookup_elem(&tc_svc_busy, &h);
    if (lock && __sync_val_compare_and_swap(lock, 0, 1) == 0)
        return lock;
    return 0;
}

static __always_inline void svc_unlock(__u32 *lock)
{
    __sync_lock_test_and_set(lock, 0);
}

static __always_inline __u64 svc_ttl(__u8 proto)
{
    return proto == IPPROTO_TCP ? 7200 * SVC_SECOND : 120 * SVC_SECOND;
}

static __always_inline __u64 svc_idle_limit(const struct svc_flow *f)
{
    __u32 state = f->state;
    if (state & SVC_RESET)
        return 5 * SVC_SECOND;
    if ((state & SVC_BOTH_FIN) == SVC_BOTH_FIN)
        return 30 * SVC_SECOND;
    if (state & SVC_BOTH_FIN)
        return 300 * SVC_SECOND;
    if ((state & (SVC_SYN | SVC_REPLY)) == SVC_SYN)
        return 60 * SVC_SECOND;
    return svc_ttl(f->wire.proto);
}

static __always_inline int svc_expired(const struct svc_flow *f)
{
    __u64 now = bpf_ktime_get_boot_ns(), last = f->seen;
    return !last || (now > last && now - last >= svc_idle_limit(f));
}

struct svc_tcp {
    __u32 seq, ack;
    __u8 flags;
};

static __always_inline struct svc_tcp svc_tcp_header(struct __sk_buff *skb)
{
    struct svc_tcp result = {};
    void *data = (void *)(long)skb->data;
    void *end = (void *)(long)skb->data_end;
    struct iphdr *ip = data + sizeof(struct ethhdr);
    if ((void *)(ip + 1) > end || ip->protocol != IPPROTO_TCP)
        return result;
    const __u8 *tcp = (const __u8 *)ip + ip->ihl * 4;
    if ((void *)(tcp + 14) <= end) {
        __be32 seq, ack;
        __builtin_memcpy(&seq, tcp + 4, sizeof(seq));
        __builtin_memcpy(&ack, tcp + 8, sizeof(ack));
        result.seq = bpf_ntohl(seq);
        result.ack = bpf_ntohl(ack);
        result.flags = tcp[13];
    }
    return result;
}

static __always_inline int svc_initial_syn(struct svc_tcp tcp)
{
    // SYN set, FIN/RST/ACK clear. ECN bits do not affect opening.
    return (tcp.flags & 0x17) == 0x02;
}

// A client can reuse the same original tuple while packets from the
// previous connection are still in flight. Track cumulative backend ACKs
// using TCP serial arithmetic. A stale close must not retire the new flow.
static __always_inline int svc_stale_close(const struct svc_flow *f, struct svc_tcp tcp, int reply)
{
    if (!(f->state & SVC_SYN) || !(reply ? tcp.flags & 0x10 : tcp.flags & 5))
        return 0;
    struct svc_tuple rev = svc_reverse(&f->wire);
    struct svc_reservation *r = bpf_map_lookup_elem(&tc_svc_ports, &rev);
    if (!r)
        return 1;
    __u32 ack = r->ack;
    if (reply) {
        if ((__s32)(tcp.ack - ack) > 0)
            __sync_val_compare_and_swap(&r->ack, ack, tcp.ack);
        return 0;
    }
    // A retransmitted FIN may already have been acknowledged.
    if ((tcp.flags & 5) == 1 && (f->state & SVC_FIN_REQ))
        return 0;
    return (__s32)(tcp.seq - ack) < 0;
}

// FIN is directional. Keep the opposite half and the final ACK alive.
// Concurrent close events must accumulate even on different CPUs.
static __always_inline int svc_touch(struct svc_flow *f, struct svc_tcp tcp, int reply)
{
    __u64 last = f->seen, now = bpf_ktime_get_boot_ns();
    if (!last || (f->state & SVC_RESET))
        return -1;
    if (svc_stale_close(f, tcp, reply))
        return -1;
    // Publish the refresh before shortening the idle timeout. Zero is
    // owned by a retiring writer. Another live refresh may safely win.
    if (__sync_val_compare_and_swap(&f->seen, last, now) == 0)
        return -1;
    if (f->wire.proto == IPPROTO_TCP) {
        __u32 events = 0;
        if (reply && !(f->state & SVC_REPLY))
            events |= SVC_REPLY;
        if (tcp.flags & 1)
            events |= reply ? SVC_FIN_RESP : SVC_FIN_REQ;
        if (tcp.flags & 4)
            events |= SVC_RESET;
        if (events)
            __sync_fetch_and_or(&f->state, events);
    }
    return 0;
}
#endif
