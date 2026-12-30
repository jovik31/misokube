#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 2 || ( "$1" != check && "$1" != apply ) || -z "$2" ]]; then
    printf '%s\n' 'Usage: cleanup-node.sh check|apply IPV4_POD_CIDR' >&2
    exit 2
fi

mode=$1
cidr=$(python3 -c 'import ipaddress,sys; print(ipaddress.IPv4Network(sys.argv[1]))' "$2")
config=/etc/cni/net.d/10-tenantcni.conf
pins=/sys/fs/bpf/misokube/tc

links=$(ip -o link show group 19787)
if [[ -n "$links" ]]; then
    printf '%s\n' 'CNI-managed veths are still present. Finish draining this node first.' >&2
    exit 1
fi
sockets=$(ss -Hxl)
if grep -Eq '/var/run/misokube/misokube.sock([[:space:]]|$)' <<< "$sockets"; then
    printf '%s\n' 'The MisoKube daemon socket is still listening. Stop the DaemonSet before cleanup.' >&2
    exit 1
fi
if [[ -e "$config" || -L "$config" ]]; then
    [[ -f "$config" && ! -L "$config" ]]
    python3 -c 'import json,sys; c=json.load(open(sys.argv[1])); sys.exit((c.get("name"),c.get("type")) != ("tenantcni","tenantcni"))' "$config"
fi
# Native Service routing and egress use TC hooks, a route and pinned maps.
# Only kube-proxy deployments manage iptables and nftables rules.
legacy=false
if [[ ! -e "$pins/tc_svc_lease" ]]; then
    legacy=true
    iptables -w 5 -t nat -S >/dev/null
    tables=$(nft list tables)
fi
printf '%s\n' "Node has no managed veths or listening MisoKube daemon. Cleanup targets $config, misokube-vxlan0, MisoKube Service routes and filters, and policy maps."
# Match the markers in pkg/ebpf/loader/service_hooks.go. Never remove the
# shared clsact qdisc or flush a route table, even on a drained node.
python3 - "$mode" <<'PY'
import json
import subprocess
import sys

def inspect(*args):
    return json.loads(subprocess.check_output(args))

remove = []
for route in inspect("ip", "-j", "-4", "route", "show", "table", "main", "proto", "197"):
    if (route.get("dev") == "lo" and route.get("type", "unicast") == "unicast"
            and route.get("scope") == "link" and route.get("metric") == 19787
            and route.get("prefsrc") and route.get("dst") not in (None, "default")
            and any(m.get("mtu") == 1450 for m in route.get("metrics", []))):
        remove.append(["ip", "-4", "route", "del", "unicast", route["dst"], "dev", "lo",
                       "scope", "link", "src", route["prefsrc"], "proto", "197", "metric", "19787", "mtu", "1450"])

for link in inspect("ip", "-j", "link", "show"):
    dev = link["ifname"]
    hooks = [("ingress", "misokube_svc_host", "tc_host_ingress")] if dev == "lo" else [
        ("ingress", "misokube_svc_edge", "tc_edge_ingress"),
        ("egress", "misokube_svc_masq", "tc_edge_egress"),
    ]
    for direction, name, program in hooks:
        for filt in inspect("tc", "-j", "filter", "show", "dev", dev, direction):
            opts = filt.get("options", {})
            if (filt.get("kind") == "bpf" and filt.get("protocol") == "ip" and filt.get("chain", 0) == 0
                    and filt.get("pref") == 19787 and opts.get("handle") == "0x4d4b"
                    and opts.get("bpf_name") == name and opts.get("direct-action")
                    and opts.get("prog", {}).get("name") == program):
                remove.append(["tc", "filter", "del", "dev", dev, direction, "protocol", "ip",
                               "pref", "19787", "handle", "0x4d4b", "bpf"])

if sys.argv[1] == "apply":
    for command in remove:
        subprocess.run(command, check=True)
PY
if [[ "$mode" == check ]]; then exit 0; fi

if ip link show dev misokube-vxlan0 >/dev/null 2>&1; then
    ip -d -j link show dev misokube-vxlan0 | python3 -c 'import json,sys; x=json.load(sys.stdin)[0]["linkinfo"]; sys.exit(x.get("info_kind")!="vxlan" or x.get("info_data",{}).get("id") != 100)'
    ip link delete dev misokube-vxlan0
fi
if [[ "$legacy" == true ]]; then
    if grep -Fxq 'table ip misokube_service' <<< "$tables"; then
        nft delete table ip misokube_service
    fi
    rule=(-s "$cidr" '!' -d "$cidr" -m comment --comment misokube-pod-egress -j MASQUERADE)
    if iptables -w 5 -t nat -C POSTROUTING "${rule[@]}" 2>/dev/null; then
        iptables -w 5 -t nat -D POSTROUTING "${rule[@]}"
    fi
fi
rm -f -- "$config" "$pins/tc_podIDs" "$pins/tc_vxlan_ifindex" "$pins/tc_dns_backends" "$pins/tc_direct_ids" \
    "$pins/tc_svc_select" "$pins/tc_svc_affinity" "$pins/tc_svc_fwd" "$pins/tc_svc_rev" \
    "$pins/tc_svc_stats" "$pins/tc_svc_lease" "$pins/tc_svc_return" \
    "$pins/tc_svc_ports" "$pins/tc_svc_busy" "$pins/tc_svc_life" \
    "$pins/tc_svc_limits" "$pins/tc_svc_quota" "$pins/tc_svc_charge"
