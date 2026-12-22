#!/usr/bin/env bash
# Disrupts a worker's tunnel and restarts its agent. Use only a disposable
# three-worker release lab, with no concurrent installers or workload tests.
set -euo pipefail
if [[ $# != 2 || $1 != --disposable || ! $2 =~ ^misokube-[a-z0-9-]+$ ]]; then
    echo 'Usage: kind-hardening.sh --disposable misokube-CLUSTER' >&2
    exit 2
fi
cluster=$2
node=${cluster}-worker2
platform=misokube-system
vxlan=misokube-vxlan0
image=${MISOKUBE_PROBE_IMAGE:-busybox:1.37.0}
probe=mk-hardening-$(openssl rand -hex 5)
work=$(mktemp -d)
export KUBECONFIG=$work/config
created=false
bound=false
held=false
k() { kubectl --context "kind-$cluster" --request-timeout=30s "$@"; }
release_hold() {
    k -n "$probe" patch pod client --type=json -p='[{"op":"test","path":"/metadata/finalizers/0","value":"example.org/hold"},{"op":"remove","path":"/metadata/finalizers/0"}]'
}
cleanup() {
    local failed=0
    if "$held"; then release_hold || failed=1; fi
    if "$bound"; then k delete ns "$probe" --timeout=90s || failed=1; fi
    if "$created"; then k delete tenant "$probe" --ignore-not-found --timeout=45s || failed=1; fi
    rm -rf -- "$work"
    return "$failed"
}
trap cleanup EXIT
kind get kubeconfig --name "$cluster" > "$KUBECONFIG"
[[ $(docker inspect -f '{{index .Config.Labels "io.x-k8s.kind.cluster"}}' "$node") == "$cluster" ]]
[[ $(docker inspect -f '{{index .Config.Labels "io.x-k8s.kind.role"}}' "$node") == worker ]]
[[ $(k get nodes -l '!node-role.kubernetes.io/control-plane' -o name | wc -l) == 3 ]]
node_uid=$(k get node "$node" -o jsonpath='{.metadata.uid}')
lease="misokube-policy-$node_uid"
daemon() {
    k -n "$platform" get pods -l app=daemon --field-selector "spec.nodeName=$node" -o jsonpath='{.items[*].metadata.name}'
}
renewal() { k -n "$platform" get lease "$lease" -o jsonpath='{.spec.renewTime}'; }
program() {
    docker exec "$node" tc filter show dev "$vxlan" ingress | awk '/misokube_node_ingress direct-action/{for(i=1;i<NF;i++) if($i=="id") print $(i+1)}'
}
ifindex() { docker exec "$node" cat "/sys/class/net/$vxlan/ifindex"; }
epoch() {
    k -n "$platform" logs "$agent" -c daemon | sed -n 's/.*verified node routing.*epoch=\([0-9]*\).*/\1/p' | tail -1
}
check_traffic() {
    local addr
    for addr in "$ip" "$vip"; do
        [[ $(k -n "$probe" exec client -- wget -qO- -T 2 "http://$addr:8080") == "$probe" ]] || return 1
    done
}
wait_for() {
    local end=$((SECONDS + 90))
    until "$@"; do
        if (( SECONDS >= end )); then echo "Timed out waiting for $*" >&2; return 1; fi
        sleep 1
    done
}
healthy() {
    local renewed
    renewed=$(renewal) || return 1
    [[ -n "$renewed" && "$renewed" != "$last" ]] &&
        [[ $(program) =~ ^[0-9]+$ ]] &&
        k -n "$platform" exec "$agent" -c daemon -- /daemon --check-ready &&
        check_traffic
}
agent=$(daemon)
[[ "$agent" =~ ^daemon-[a-z0-9]+$ && $(program) =~ ^[0-9]+$ && $(epoch) =~ ^[0-9]+$ ]]
k create -f - <<EOF
apiVersion: misokube.com/v1
kind: Tenant
metadata:
  name: $probe
spec:
  zones: 3
EOF
created=true
k wait --for=condition=Assigned "tenant/$probe" --timeout=90s
uid=$(k get tenant "$probe" -o jsonpath='{.metadata.uid}')
k create -f - <<EOF
apiVersion: v1
kind: Namespace
metadata:
  name: $probe
  labels:
    misokube.com/managed: "true"
    misokube.com/tenant: $probe
    pod-security.kubernetes.io/enforce: baseline
EOF
bound=true
k -n "$probe" run echo --image="$image" --restart=Never --labels=app=echo \
    --overrides "$(printf '{"spec":{"automountServiceAccountToken":false,"nodeSelector":{"kubernetes.io/hostname":"%s"}}}' "$node")" \
    --command -- sh -ec "echo '$probe' > /tmp/index.html; exec httpd -f -p 8080 -h /tmp"
k -n "$probe" run client --image="$image" --restart=Never \
    --overrides "$(printf '{"metadata":{"finalizers":["example.org/hold"]},"spec":{"automountServiceAccountToken":false,"nodeSelector":{"kubernetes.io/hostname":"%s"}}}' "$cluster-worker")" \
    --command -- sleep 900
held=true
k -n "$probe" create service clusterip echo --tcp=8080:8080
k -n "$probe" wait --for=condition=Ready pod/client pod/echo --timeout=120s
[[ $(k -n "$probe" get pod echo -o jsonpath='{.spec.nodeName}') == "$node" ]]
[[ $(k -n "$probe" get pod client -o jsonpath='{.spec.nodeName}') == "$cluster-worker" ]]
ip=$(k -n "$probe" get pod echo -o jsonpath='{.status.podIP}')
vip=$(k -n "$probe" get service echo -o jsonpath='{.spec.clusterIP}')
last=
wait_for healthy

# Probe the 1.1 handler directly, leaving the installed 0.4.0 config intact.
# Use all sandbox IDs as a superset, and require a clean starting inventory.
run_gc() {
    docker exec -i -e CNI_COMMAND=GC -e CNI_PATH=/opt/cni/bin "$node" /opt/cni/bin/tenantcni
}
[[ $(docker exec "$node" /opt/cni/bin/tenantcni --list-orphans) == '{"owners":[]}' ]]
docker exec "$node" crictl --runtime-endpoint unix:///run/containerd/containerd.sock pods -o json |
    python3 -c 'import json,sys
items=json.load(sys.stdin)["items"]
assert items
print(json.dumps({"name":"tenantcni","type":"tenantcni","cniVersion":"1.1.0",
    "cni.dev/valid-attachments":[{"containerID":s["id"],"ifname":"eth0"} for s in items]}))' > "$work/gc.json"
run_gc < "$work/gc.json"
if result=$(echo '{"name":"tenantcni","type":"tenantcni","cniVersion":"1.1.0","cni.dev/valid-attachments":[]}' | run_gc 2>&1) ||
    [[ "$result" != *"incomplete GC inventory"* ]]; then
    echo "Missing expected GC rejection. Received $result" >&2
    exit 1
fi
check_traffic
echo 'GC accepted the live inventory, refused incomplete evidence and preserved traffic.'

# Remove only the return route for our client. A quiet Node informer
# must not prevent the periodic audit from discovering this kernel drift.
peer_cidr=$(k get node "$cluster-worker" -o jsonpath='{.spec.podCIDR}')
[[ "$peer_cidr" =~ ^[0-9.]+/[0-9]+$ ]]
peer_route() { docker exec "$node" ip -o route show dev "$vxlan" exact "$peer_cidr"; }
expected_route=$(peer_route)
[[ "$expected_route" == "$peer_cidr via "* && "$expected_route" != *$'\n'* ]]
before=$(epoch)
tc_id=$(program)
last=$(renewal)
docker exec "$node" ip route del "$peer_cidr" dev "$vxlan"
restored() { [[ $(peer_route) == "$expected_route" ]]; }
wait_for restored
wait_for healthy
[[ $(epoch) == "$before" && $(program) == "$tc_id" ]]
echo 'Restored a missing peer route without replacing the TC program or changing the routing epoch.'

advanced() { [[ $(epoch) -gt "$before" ]]; }
# Exercise the exact socket used by kubelet. Run inside one docker exec
# so STATUS observes the loss before the agent finishes a repair.
break_route() {
    docker exec -i "$node" sh -es -- "$1" "$vxlan" "$probe" <<'WORKER'
failure=$1
dev=$2
plugin=/opt/cni/bin/tenantcni
export CNI_PATH=/opt/cni/bin
config='{"name":"tenantcni","type":"tenantcni","cniVersion":"1.1.0"}'
status() { echo "$config" | CNI_COMMAND=STATUS "$plugin"; }
status >/dev/null
if [ "$failure" = filter ]; then
    tc filter del dev "$dev" ingress protocol all pref 1 handle 0x1 bpf
else
    ip link del dev "$dev"
fi
if result=$(status 2>&1); then
    echo 'STATUS succeeded immediately after tunnel disruption' >&2
    exit 1
fi
case "$result" in
    *"worker policy is unavailable or stale"*) ;;
    *) echo "Unexpected STATUS failure $result" >&2; exit 1 ;;
esac
# An idempotent DEL for a nonexistent sandbox needs no live routing.
echo "$config" | CNI_CONTAINERID="$3" CNI_IFNAME=eth0 CNI_COMMAND=DEL "$plugin"
echo 'CNI STATUS refused readiness and DEL remained available.'
WORKER
}
for failure in filter link; do
    before=$(epoch)
    index=$(ifindex)
    last=$(renewal)
    [[ -n "$last" && "$before" =~ ^[0-9]+$ && $(program) =~ ^[0-9]+$ ]]
    break_route "$failure"
    wait_for advanced
    wait_for healthy
    after=$(ifindex)
    [[ "$after" =~ ^[0-9]+$ && $(daemon) == "$agent" ]]
    [[ $(k -n "$platform" get pod "$agent" -o jsonpath='{.status.containerStatuses[0].restartCount}') == 0 ]]
    if [[ $failure == filter ]]; then [[ "$index" == "$after" ]]; else [[ "$index" != "$after" ]]; fi
    echo "Recovered $failure loss on $node, ifindex $index -> $after, epoch $before -> $(epoch), TC program $(program)."
done
last=$(renewal)
old=$agent
k -n "$platform" delete pod "$old" --timeout=60s
replacement() { agent=$(daemon) && [[ "$agent" =~ ^daemon-[a-z0-9]+$ && "$agent" != "$old" ]]; }
wait_for replacement
k -n "$platform" wait --for=condition=Ready "pod/$agent" --timeout=120s
wait_for healthy
echo 'The replacement agent restored both Pod and Service traffic.'

k delete tenant "$probe" --wait=false
[[ -n $(k get tenant "$probe" -o jsonpath='{.metadata.deletionTimestamp}') ]]
deny() {
    local error
    if error=$(k -n "$probe" "$@" --dry-run=server 2>&1) ||
        [[ "$error" != *"pods.misokube.com"*"denied the request"*"tenant is not assigned"* ]]; then
        echo "Missing expected admission denial. Received $error" >&2
        exit 1
    fi
}
deny run after-delete --image="$image"
deny annotate pod/client example.org/check=blocked
k -n "$probe" delete pod client --wait=false
release_hold
held=false
k delete ns "$probe" --timeout=90s
bound=false
k wait --for=delete "tenant/$probe" --timeout=60s
created=false
k create -f - <<EOF
apiVersion: misokube.com/v1
kind: Tenant
metadata:
  name: $probe
spec:
  zones: 3
EOF
created=true
k wait --for=condition=Assigned "tenant/$probe" --timeout=90s
replacement_uid=$(k get tenant "$probe" -o jsonpath='{.metadata.uid}')
[[ -n "$replacement_uid" && "$uid" != "$replacement_uid" ]]
echo 'Termination blocked new work, allowed finalizer cleanup and permitted fresh assignment under a new UID.'
