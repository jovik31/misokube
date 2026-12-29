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
iptables -w 5 -t nat -S >/dev/null
tables=$(nft list tables)
printf '%s\n' "Node has no managed veths or listening MisoKube daemon. Cleanup targets $config, misokube-vxlan0 and the MisoKube policy maps."
if [[ "$mode" == check ]]; then exit 0; fi

if ip link show dev misokube-vxlan0 >/dev/null 2>&1; then
    ip -d -j link show dev misokube-vxlan0 | python3 -c 'import json,sys; x=json.load(sys.stdin)[0]["linkinfo"]; sys.exit(x.get("info_kind")!="vxlan" or x.get("info_data",{}).get("id") != 100)'
    ip link delete dev misokube-vxlan0
fi
if grep -Fxq 'table ip misokube_service' <<< "$tables"; then
    nft delete table ip misokube_service
fi
rule=(-s "$cidr" '!' -d "$cidr" -m comment --comment misokube-pod-egress -j MASQUERADE)
if iptables -w 5 -t nat -C POSTROUTING "${rule[@]}" 2>/dev/null; then
    iptables -w 5 -t nat -D POSTROUTING "${rule[@]}"
fi
rm -f -- "$config" "$pins/tc_podIDs" "$pins/tc_vxlan_ifindex" "$pins/tc_dns_backends" "$pins/tc_direct_ids" "$pins/tc_svc_select" "$pins/tc_svc_affinity"
