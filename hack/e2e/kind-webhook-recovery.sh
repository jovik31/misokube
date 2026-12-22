#!/usr/bin/env bash
# Deliberately stops admission on a disposable release lab. Run in isolation.
set -euo pipefail
umask 077
if [[ $# != 2 || $1 != --disposable || ! $2 =~ ^misokube-[a-z0-9-]+$ ]]; then
    echo 'Usage: kind-webhook-recovery.sh --disposable misokube-CLUSTER' >&2
    exit 2
fi
cluster=$2
context=kind-$cluster
platform=misokube-system
name=mk-admission-$(openssl rand -hex 5)
work=$(mktemp -d)
export KUBECONFIG=$work/config
k() { kubectl --context "$context" --request-timeout=12s "$@"; }
p() { k -n "$platform" "$@"; }
restore() {
    p scale deployment/orchestrator --replicas=2
    kubectl --context "$context" -n "$platform" rollout status deployment/orchestrator --timeout=150s
}
scaled=false
created=false
bound=false
rotate=
cleanup() {
    local failed=0
    if [[ -n "$rotate" ]]; then wait "$rotate" || failed=1; fi
    if "$scaled"; then restore || failed=1; fi
    p delete rolebinding,role "$name" --ignore-not-found || failed=1
    if "$bound"; then kubectl --context "$context" delete ns "$name" --timeout=90s || failed=1; fi
    if "$created"; then kubectl --context "$context" delete tenant "$name" --timeout=60s || failed=1; fi
    rm -rf -- "$work"
    return "$failed"
}
trap 'rm -rf -- "$work"' EXIT
kind get kubeconfig --name "$cluster" > "$KUBECONFIG"
[[ $(docker inspect -f '{{index .Config.Labels "io.x-k8s.kind.cluster"}}' "$cluster-control-plane") == "$cluster" ]]
[[ $(p get deploy orchestrator -o jsonpath='{.spec.replicas}/{.status.availableReplicas}') == 2/2 ]]
[[ $(k get mutatingwebhookconfiguration misokube-pod-admission \
    -o jsonpath='{.webhooks[0].failurePolicy}/{.webhooks[0].matchConditions[0].name}') == Fail/require-pod-admission ]]
[[ $(p get pdb misokube-webhook -o jsonpath='{.spec.minAvailable}') == 1 ]]
k get validatingadmissionpolicybinding misokube-platform-workloads -o name
trap cleanup EXIT
until_ok() {
    local deadline=$((SECONDS+90))
    until "$@"; do
        if (( SECONDS >= deadline )); then echo "Timed out waiting for $*" >&2; return 1; fi
        sleep 1
    done
}
# Require the expected layer and reason. A network error is never a policy denial.
refused() {
    local expected=$1 message
    shift
    if message=$("$@" 2>&1) || [[ "$message" != *"$expected"* ]]; then
        echo "Expected '$expected', received $message" >&2
        return 1
    fi
}
k create -f - <<EOF
apiVersion: misokube.com/v1
kind: Tenant
metadata:
  name: $name
spec:
  zones: 2
EOF
created=true
kubectl --context "$context" wait --for=condition=Assigned "tenant/$name" --timeout=90s
k create -f - <<EOF
apiVersion: v1
kind: Namespace
metadata:
  name: $name
  labels:
    misokube.com/managed: "true"
    misokube.com/tenant: $name
    pod-security.kubernetes.io/enforce: baseline
EOF
bound=true
pod=(run test --image=busybox:1.37.0 --restart=Never --dry-run=server)
valid() {
    local result
    result=$(k -n "$name" "${pod[@]}" -o json) || return 1
    python3 -c 'import json,sys
selector=json.load(sys.stdin)["spec"]["nodeSelector"]
if selector.get("misokube.com/tenant."+sys.argv[1])!="true": sys.exit("missing tenant assignment")' "$name" <<< "$result"
}
admission() {
    valid || return 1
    refused 'supplied tenant' k -n "$name" "${pod[@]}" --labels=misokube.com/tenant=forged
}
admission
k -n "$name" run stable --image=busybox:1.37.0 --restart=Never \
    --overrides='{"spec":{"terminationGracePeriodSeconds":1,"automountServiceAccountToken":false}}' --command -- sleep 900
kubectl --context "$context" -n "$name" wait --for=condition=Ready pod/stable --timeout=90s
# Give a temporary test principal only admission to the Kubernetes API verb.
# The additional native policy must reject its write before persistence.
p create role "$name" --verb=create --resource=replicasets.apps
p create rolebinding "$name" --role="$name" --user="$name"
rs=$(p get rs -l app=orchestrator -o json | python3 -c 'import json,sys
rs=next(item for item in json.load(sys.stdin)["items"] if item["spec"]["replicas"])
print(json.dumps({"apiVersion":"apps/v1","kind":"ReplicaSet","metadata":{"name":"admission-check"},"spec":rs["spec"]}))')
permission() { [[ $(p auth can-i create replicasets.apps --as="$name") == yes ]]; }
until_ok permission
refused 'misokube-platform-workloads' p create --as="$name" --dry-run=server -f - <<< "$rs"
echo 'The platform policy rejected a ReplicaSet writer without policy administration.'
budget() { [[ $(p get pdb misokube-webhook -o jsonpath='{.status.disruptionsAllowed}') == 1 ]]; }
until_ok budget
mapfile -t pods < <(p get pods -l app=orchestrator -o jsonpath='{range .items[?(@.status.phase=="Running")]}{.metadata.name}{"\n"}{end}')
[[ ${#pods[@]} == 2 ]]
evict() {
    k create --raw "/api/v1/namespaces/$platform/pods/$1/eviction" -f - <<EOF
{"apiVersion":"policy/v1","kind":"Eviction","metadata":{"name":"$1","namespace":"$platform"}}
EOF
}
evict "${pods[0]}"
refused 'disruption budget' evict "${pods[1]}"
admission
until_ok budget
echo 'The first voluntary eviction succeeded and the second was refused.'
# A direct scale-down bypasses the eviction budget. Keep the registration
# intact and prove that only real controller recovery can start a replica.
p get pods -l app=orchestrator -o json | python3 -c 'import json,sys
pod=next(item for item in json.load(sys.stdin)["items"] if not item["metadata"].get("deletionTimestamp"))
m=pod["metadata"]
obj={"apiVersion":"v1","kind":"Pod","metadata":{key:m[key] for key in ("labels","generateName","ownerReferences")},
     "spec":{"hostNetwork":True,"serviceAccountName":"orchestrator-service-account",
             "containers":[{"name":"orchestrator","command":["/orchestrator"],"image":pod["spec"]["containers"][0]["image"]}]}}
print(json.dumps(obj))' > "$work/replica"
p create --dry-run=server -f "$work/replica" >/dev/null
scaled=true
p scale deployment/orchestrator --replicas=0
empty() {
    local remaining
    remaining=$(p get pods -l app=orchestrator -o name) || return 1
    [[ -z "$remaining" ]] || return 1
    p get endpointslices -l kubernetes.io/service-name=misokube-webhook -o json | python3 -c 'import json,sys
slices=json.load(sys.stdin)["items"]
sys.exit(any(e.get("conditions",{}).get("ready") is not False for s in slices for e in (s.get("endpoints") or [])))'
}
until_ok empty
refused 'failed calling webhook "pods.misokube.com"' k -n "$name" "${pod[@]}"
refused 'failed calling webhook "pods.misokube.com"' k -n "$name" annotate pod/stable example.org/probe=test --dry-run=server
refused 'failed calling webhook "pods.misokube.com"' p create --dry-run=server -f "$work/replica"
echo 'With zero endpoints, valid tenant CREATE and UPDATE and a copied orchestrator Pod all failed closed.'
restore
scaled=false
until_ok budget
admission
echo 'Controller recovery restored admission without weakening or deleting the webhook.'
service=misokube-webhook.$platform.svc
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -noenc -days 2 -subj '/CN=MisoKube recovery lab' \
    -addext 'basicConstraints=critical,CA:TRUE' -addext 'keyUsage=critical,keyCertSign,cRLSign' \
    -keyout "$work/ca.key" -out "$work/ca.crt"
openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -noenc -subj "/CN=$service" \
    -keyout "$work/tls.key" -out "$work/request.csr"
printf 'subjectAltName=DNS:%s,DNS:%s.cluster.local\nextendedKeyUsage=serverAuth\n' "$service" "$service" > "$work/ext"
openssl x509 -req -in "$work/request.csr" -CA "$work/ca.crt" -CAkey "$work/ca.key" \
    -days 1 -extfile "$work/ext" -out "$work/tls.crt"
bash "$(dirname "$0")/../install/rotate-webhook-ca.sh" "$context" "$platform" \
    "$work/ca.crt" "$work/tls.crt" "$work/tls.key" &
rotate=$!
checks=0
while kill -0 "$rotate" 2>/dev/null; do
    admission
    checks=$((checks+1))
    sleep 1
done
wait "$rotate"
rotate=
(( checks > 0 ))
admission
echo "CA rotation completed with $checks successful pairs of allowed and denied probes."
