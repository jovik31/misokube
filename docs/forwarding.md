# Packet authorization and worker routing

## What happens on a stream

Linux connection tracking keeps the NAT binding for a Service flow.
MisoKube also uses connection marks to associate a flow with a Service
generation. This saves work on later packets. The binding alone cannot
authorize the next packet. A grant can disappear while both sockets
remain open, a backend can change, or a worker can stop renewing policy.
UDP traffic can reuse a tuple without a connection handshake.

The [packet paths](vcluster-service-specification.md#control-plane-and-packet-path)
still apply the relevant TC and nftables checks on each packet. There is
no per-packet API call, peer scan or tunnel repair. A future flow cache
would need a cheap way to validate identity, direction, generation and
expiry on hits, including return traffic. A new flow must never inherit
an expired grant. Generic [Linux flowtable offload](https://docs.kernel.org/networking/nf_flowtable.html)
can skip later Netfilter hooks. Enabling it on managed paths would require
separate enforcement and revocation tests.

Two checks apply to direct traffic.

* The [TC programs](../pkg/ebpf/bpf/service_reply.h) compare the complete
  64-byte, zero-padded tenant fields in at most eight word comparisons.
  Equal names cost the same number of comparisons regardless of length.
  A difference anywhere, including in the padding, breaks equality.
  The map format, lease lookups and expiry checks stay the same.
* The [worker guard](../internal/servicepolicy/guard.go) checks the source
  lease and separates replies before sending original, translated traffic
  to the Service grant rules. A direct request skips those rules. The number
  of rules it visits in MisoKube's authorization chain is independent of
  the number of grants. This says nothing about total packet-processing
  time, host firewall rules, kube-proxy or the cost of a translated request.

For translated requests and marked replies, the guard looks up the original
ClusterIP in `request_grants` or `reply_grants`. Each verdict selects the
candidate grants for that VIP. Each candidate checks its own source set and
the complete original and translated tuples. A match still requires the
current allocation generation and applicable interface checks. A missing
entry or no matching grant leads to a drop. Empty snapshots omit both maps
and keep the terminal drops. The index works with either kube-proxy mode.

When a group grants a single VIP and no other group grants that VIP, it
shares four sets and a pair of chains with other groups of this kind.
Both request and reply source keys include the original VIP. A source
authorized for one VIP cannot combine with a backend from another.
Overlapping grants keep their source and backend sets paired separately.
Groups with multiple VIPs keep one source list per group to avoid copying
every source for every VIP. See the [benchmark and lab](nftables-kube-proxy.md).

## What happens on a worker

| Trigger | Work |
| --- | --- |
| CNI ADD, STATUS and policy readiness | Check the live VXLAN device, redirect target and attached TC program. Require a routing audit less than six seconds old. ADD also checks live workload ownership and a continuous policy interval. |
| Node creation, deletion, relevant identity, address, PodCIDR or tunnel change, and local link events | Queue a routing reconciliation. Unrelated Node status changes no longer enqueue one. |
| Two-second routing timer | Reconcile even if no informer event arrived. A successful current epoch requires peer identity verification before and after reconciliation. Initial setup and recovery verify the new state before advertising readiness. |
| Peer set changes | Remove obsolete eBPF identities before granting replacements. A failed forwarding table read must not defer those revocations. Repair changed rows and verify the resulting tables. |
| Missing local enforcement or unexpected peer identity | Invalidate the routing epoch. Require a fresh verified epoch and policy publication before new attachments. DEL remains available. |

[Routing](../internal/noderouting/routing.go) validates the desired peer
set, then compares actual route, neighbor and forwarding database (FDB)
snapshots. Matching rows require no writes. For each changed peer the
agent installs the FDB entry, neighbor and route in that order. It removes
obsolete entries in reverse order. A changed pass reads all three tables
again. Incomplete reads and failed verification prevent readiness.

The comparison covers managed IPv4 destination prefixes, gateways,
on-link flags, preferred source and MTU overrides, neighbor IP/MAC,
permanence, FDB MAC, destination address and VNI. It cannot detect every
per-row override, including a destination port omitted by the netlink
decoder. The VXLAN device is dedicated to MisoKube. External writers and
a compromised host remain outside the [trust assumptions](threat-model.md).

The [peer map](../pkg/ebpf/loader/peer_vteps.go) uses batches of up to
128 entries, with iteration when batch lookup is unsupported. Scanning
the tables costs O(N) per worker for N peers. Sorting desired nodes
costs up to O(N log N). The scans alone cost O(N²) across a full mesh. ADD and
STATUS avoid scanning the peer map, but may wait for the routing lock.
Peer-only drift can remain undetected until an audit. Six seconds is a
local freshness limit. Network-wide revocation has separate timing.

The [direct Pod policy](../pkg/ebpf/loader/direct_identities.go) uses a
separate map. The agent builds a replacement snapshot before taking a
writer lock for the swap. A readiness reader holds a shared lock while
opening the active map by ID and checking its deadline. This prevents
the writer from retiring the map between the two lookup syscalls.
Readers may wait briefly during publication. This process-local lock
does not serialize packets or coordinate independent agent processes.
