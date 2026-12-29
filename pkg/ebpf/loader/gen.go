package loader

// Generate Go bindings from MIsoKube BPF C programs using bpf2go.
//
// Run from the repository root:
//
//     go generate ./pkg/ebpf/loader
//
// Prerequisites:
//   - clang
//   - the Linux/BPF headers required by the programs
//
// The generated Go bindings and object files live in this package.

//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -no-strip -cc clang -target amd64 -type iface_config -type pkt_stats -type veth_tenant tcFirewall ../bpf/tc_router.c -- -I../bpf -Wall -O2 -g
//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -no-strip -cc clang -target amd64 -type iface_config -type pkt_stats -type veth_tenant nodeRouter ../bpf/node_router.c -- -I../bpf -Wall -O2 -g
//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -no-strip -cc clang -target amd64 tcFirewallService ../bpf/tc_router.c -- -I../bpf -DMISOKUBE_SERVICE_REPLIES -Wall -O2 -g
//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -no-strip -cc clang -target amd64 nodeRouterService ../bpf/node_router.c -- -I../bpf -DMISOKUBE_SERVICE_REPLIES -Wall -O2 -g
//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -no-strip -cc clang -target amd64 tcNative ../bpf/tc_router.c -- -I../bpf -mcpu=v3 -DMISOKUBE_NATIVE -DMISOKUBE_SERVICE_REPLIES -Wall -O2 -g
//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -no-strip -cc clang -target amd64 nodeNative ../bpf/node_router.c -- -I../bpf -mcpu=v3 -DMISOKUBE_NATIVE -DMISOKUBE_SERVICE_REPLIES -Wall -O2 -g
//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -no-strip -cc clang -target amd64 hostNative ../bpf/service_host.c -- -I../bpf -mcpu=v3 -DMISOKUBE_NATIVE -Wall -O2 -g
