# Routing costs and performance checks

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

Two changes reduce the amount of work on a direct packet.

* The [TC programs](../pkg/ebpf/bpf/service_reply.h) compare the complete
  64-byte, zero-padded tenant fields in at most eight word comparisons.
  Equal names cost the same number of comparisons regardless of length.
  A difference anywhere, including in the padding, breaks equality.
  The map format, lease lookups and expiry checks stay the same.
* The [worker guard](../internal/servicepolicy/guard.go) checks the source
  lease and separates replies before sending original, translated traffic
  to the Service grant rules. A direct request skips that scan. The number
  of rules it visits in MisoKube's authorization chain is independent of
  the number of grants. This says nothing about total packet-processing
  time, host firewall rules, kube-proxy or the cost of a translated request.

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

## Compare a Pod IP with its Service

Use the [paper workload](../hack/e2e/kind-paper-performance.py) on an
idle, disposable kind cluster with the platform installed, two or more
Ready workers, the metrics API and cgroup v2. Each worker needs
`fortio/fortio:1.69.3` and an image that runs `iperf3` as UID 65534.
For example, build and preload a local image with iperf3 from Debian 12.

```bash
docker build -t misokube-iperf:lab - <<'EOF'
FROM debian:bookworm-slim
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends iperf3
EOF
kind load docker-image misokube-iperf:lab --name misokube-lab
python3 hack/e2e/kind-paper-performance.py --disposable misokube-lab \
  --iperf-image misokube-iperf:lab --output artifacts/paper-run
```

Use a new output directory. Add `--smoke` for a short functional check.
Add `--direct-tcp-only` to time just the Pod IP TCP workload. This mode
still checks both HTTP paths, requires Fortio and validates the direct
conntrack mark. Omit both flags for the full comparison.
With containerd versions that reject `kind load`, import the saved image
into the `k8s.io` namespace on each lab worker with `ctr images import`.

The script creates a temporary Tenant and two Pods on distinct workers.
Each Pod has its own single-backend ClusterIP. It alternates destination
order in both directions. The client uses numeric IP addresses. The script
checks the selected Pod UID, echo response and connection mark during
setup, then verifies the pair and restart counts again after the tests.

| Workload | Warm-up per direction and path | Three timed repetitions per direction and path |
| --- | --- | --- |
| iperf3 TCP | 5 s | 20 s each, six parallel streams, receiver Gbit/s |
| Fortio HTTP | 3 s | 15 s each, 100 requests/s, 64-byte echo, four persistent clients |

Inspect `results.json` and the raw tool output. Six run means per path
describe one active pair. Percentiles summarize individual runs. The
worker CPU figure adds the two kind node cgroup counters over the sampled
interior of each run, in CPU cores. It includes other worker processes
and misses host work outside those cgroups. A VM CPU percentage uses a
different denominator.

Record the image digest, iperf3 version and sender and receiver CPU
percentages alongside throughput. These percentages refer to the iperf3
processes and can exceed 100%. [iperf3 started using one thread per
stream in 3.16](https://software.es.net/iperf/faq.html). Holding `-P 6`
constant across that change can multiply the CPU budget of the traffic
generator. Compare revisions using the same client and server binaries,
kernel, MTUs, offload settings, placement and background load. Report
results from different tool versions separately.

Both paths cross the same VXLAN tunnel. ClusterIP adds Service selection,
NAT and grant enforcement. Persistent flows amortize connection setup.
Overlapping measurements cannot establish equivalence or predict the
cost of short connections, DNS, backend churn or many active tenants.

## Reproduce the measurements

Use the same host, kernel and Go toolchain for both revisions. Keep other
builds and test traffic idle. Run the kernel test and benchmarks only on a
disposable Linux amd64 Docker host with the
[integration test prerequisites](production-install.md#continuous-integration).

```bash
go test -run='^$' -bench '^BenchmarkReconcileRemoteNodes$' -benchmem \
  -benchtime=250ms -count=5 -cpu=1 ./internal/noderouting
bash hack/e2e/test-ebpf.sh
bash hack/e2e/test-ebpf.sh --bench
bash hack/e2e/test-ebpf.sh --forwarding
```

The forwarding benchmark exercises the Service-aware Pod and VXLAN TC
programs on a same-tenant TCP packet with private kernel maps. It varies
the name length across 1, 16 and 63 bytes. Compare the median
`ns/packet` for each hook and length. The kernel reports this time for
one program invocation. Go's `ns/op` includes the syscall and a batch of
1,024 invocations. This isolates TC program cost from encapsulation,
Linux forwarding, nftables and application CPU. The benchmark cannot
predict end-to-end throughput. The packet tests also require drops for
interface mismatches, unequal names, missing identities and expiry.

The routing benchmark counts calls against simulated tables with
constant-time writes. It excludes netlink syscalls. The peer benchmark
uses a real kernel hash map in a separate container. Each benchmark
includes 3, 32, 128 and 512 peers. Compare medians within each scenario.
The map capacity test exercises 4,096 entries. None of these sizes is
evidence for the same number of live Kubernetes workers.

To stress concurrent direct policy renewal separately, run
`bash hack/e2e/test-ebpf.sh --direct-policy`. This optional test adds
`SYS_ADMIN` to open kernel maps by ID on hosts that require it. Use a
disposable machine with trusted code. The regular kernel suite and the
benchmarks retain their existing capabilities. The test repeatedly
publishes fresh snapshots while four readers check readiness. It also
requires explicit withdrawal and an expired deadline to block readiness.

For a live comparison, use a dedicated kind lab with at least two workers,
the platform in `misokube-system`, host API metrics access and
`python:3.12-alpine` available on the workers. Use the same CNI plugin
with the `duration_us` log field for both runs. Set the cluster name and a
fresh output file each time. Wait for rollout and policy readiness.

```bash
python3 hack/e2e/kind-performance.py --disposable misokube-lab \
  --idle-seconds 40 --rounds 8 --output before.json
```

The script creates and removes a temporary Tenant and Namespace. The
idle window samples NodeAgent process CPU and resident memory on all kind
nodes. API GET and LIST counts include **all** clients. The two-worker
TCP test alternates direct Pod IP and ClusterIP access, checks a unique
server greeting, validates each 64-byte echo and checks a digest for each
32 MiB upload. This measures application behavior including Python and
hashing overhead. It does not isolate eBPF instruction cost or physical
network capacity.

ADD time covers a successful plugin request to the agent, including
authorization and attachment. The script correlates each sample with a
live sandbox. It reports warm-up separately. Read the Pod pair readiness
times and best-effort sandbox failure event count too. Kubelet retries
can delay readiness without increasing successful ADD times. Compare
several runs and inspect outliers before making a capacity claim.

Run [disruptive recovery checks](production-install.md#continuous-integration)
separately. Include delayed TCP and UDP reply withdrawal, direct and
Service isolation, and established TCP across backend replacement when
evaluating any change to packet processing.
