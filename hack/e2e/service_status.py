"""Read evidence from the NodeAgent's pinned eBPF Service maps in kind labs."""

import ipaddress
import json
import re


CRICTL = ("crictl", "--runtime-endpoint", "unix:///run/containerd/containerd.sock")
COUNTERS = ("authorize_service_request", "drop_tenant_mismatch", "drop_unknown_vip",
            "flow_created", "flow_replaced", "flow_expired", "flow_update_busy",
            "port_released", "port_probes_exhausted", "port_reservation_failed")
TCP_STATES = ("opening", "active", "client-fin", "server-fin", "closing", "reset")


def proxy_free(daemonset):
    containers = daemonset["spec"]["template"]["spec"]["containers"]
    agent, = (container for container in containers if container["name"] == "daemon")
    modes = [env.get("value") for env in agent.get("env", []) if env["name"] == "MISOKUBE_KUBE_PROXY_MODE"]
    if modes not in ([], ["none"], ["iptables"], ["nftables"], ["auto"]):
        raise ValueError(f"unexpected NodeAgent proxy mode {modes}")
    return modes == ["none"]


def agent_container(pod):
    agent, = (c for c in pod["status"]["containerStatuses"] if c["name"] == "daemon")
    match = re.fullmatch(r"containerd://([0-9a-f]{64})", agent["containerID"])
    if not match or "running" not in agent["state"]:
        raise ValueError("expected a running kind NodeAgent container")
    return match[1]


def parse_status(raw):
    # Missing maps, failed reads and uninitialized snapshots must never
    # count as withdrawal of a Service or a worker's source permissions.
    status = json.loads(raw)
    if (status["mode"] != "ebpf" or type(status["mapID"]) is not int or status["mapID"] <= 0
            or type(status["leaseActive"]) is not bool or type(status["leaseSeconds"]) is not int
            or not 1 <= status["leaseSeconds"] <= 90):
        raise ValueError("expected pinned eBPF Service maps with a bounded lease")
    if (not isinstance(status["generations"], dict) or not isinstance(status["sources"], list)
            or not isinstance(status["hostFrontends"], list) or not isinstance(status["flows"], list)
            or not isinstance(status["counters"], dict)):
        raise ValueError("incomplete eBPF Service snapshot")
    for ip in (*status["generations"], *status["sources"]):
        if not isinstance(ip, str) or str(ipaddress.IPv4Address(ip)) != ip:
            raise ValueError(f"unexpected eBPF Service address {ip!r}")
    if any(type(g) is not int or g <= 0 for g in status["generations"].values()):
        raise ValueError("invalid eBPF Service generation")
    limits, quotas = status["tenantLimits"], status["tenantQuotas"]
    if (not isinstance(limits, dict) or type(limits["flowLimit"]) is not int
            or type(limits["reservationLimit"]) is not int or not isinstance(quotas, dict)
            or not 1 <= limits["flowLimit"] < 65536
            or not limits["flowLimit"] <= limits["reservationLimit"] < 131072):
        raise ValueError("invalid eBPF Service tenant limits")
    for tenant, usage in quotas.items():
        # A lower setting after a rollout may leave existing usage above it.
        if (not tenant or not isinstance(usage, dict)
                or any(type(usage[k]) is not int or usage[k] != limits[k] for k in ("flowLimit", "reservationLimit"))
                or any(type(usage[k]) is not int or usage[k] < 0
                       for k in ("flows", "reservations", "flowDrops", "reservationDrops"))):
            raise ValueError(f"invalid eBPF Service usage for {tenant!r}")
    for name in COUNTERS:
        value = status["counters"][name]
        if type(value) is not int or value < 0:
            raise ValueError(f"invalid eBPF Service counter {name}")
    for flow in status["flows"]:
        if not isinstance(flow, dict) or flow.get("protocol") not in ("tcp", "udp"):
            raise ValueError("invalid eBPF Service flow")
        if flow["protocol"] == "tcp" and flow.get("tcpState") not in TCP_STATES:
            raise ValueError("invalid eBPF Service TCP state")
        if flow["protocol"] == "udp" and "tcpState" in flow:
            raise ValueError("unexpected TCP state on a UDP flow")
    return status
