#!/usr/bin/env bash
set -euo pipefail
umask 077

if [[ $# != 5 || -z "$1" || -z "$2" ]]; then
    printf '%s\n' 'Usage: rotate-webhook-ca.sh CONTEXT NAMESPACE NEW_CA NEW_CERT NEW_KEY' >&2
    exit 2
fi

context=$1
namespace=$2
ca=$3
certificate=$4
key=$5
service="misokube-webhook.$namespace.svc"
k() { kubectl --context "$context" -n "$namespace" "$@"; }
secret=$(k get deployment orchestrator -o 'jsonpath={.spec.template.spec.volumes[?(@.name=="webhook-tls")].secret.secretName}')
if [[ -z "$secret" ]]; then
    printf '%s\n' 'The orchestrator Deployment has no mounted webhook TLS Secret.' >&2
    exit 1
fi
workspace=$(mktemp -d)
trap 'rm -rf -- "$workspace"' EXIT

openssl verify -purpose sslserver -verify_hostname "$service" -CAfile "$ca" -untrusted "$certificate" "$certificate"
openssl x509 -in "$certificate" -pubkey -noout > "$workspace/cert.pub"
openssl pkey -in "$key" -pubout > "$workspace/key.pub"
cmp "$workspace/cert.pub" "$workspace/key.pub"

ready=$(k get deployment orchestrator -o 'jsonpath={.status.readyReplicas}')
if [[ ! "$ready" =~ ^[0-9]+$ ]] || (( ready < 2 )); then
    printf '%s\n' 'CA rotation requires at least two ready admission replicas.' >&2
    exit 1
fi

k get secret "$secret" -o 'jsonpath={.data.ca\.crt}' | base64 -d > "$workspace/current.ca"
test -s "$workspace/current.ca"
{
    cat "$workspace/current.ca"
    printf '\n'
    cat "$ca"
} > "$workspace/overlap.ca"

set_bundle() {
    local bundle=$1
    shift
    local version
    version=$(k get secret "$secret" -o 'jsonpath={.metadata.resourceVersion}')
    python3 - "$version" "$bundle" "$@" > "$workspace/patch.json" <<'PY'
import base64
import json
import sys
from pathlib import Path

data = {name: base64.b64encode(Path(file).read_bytes()).decode()
        for name, file in zip(("ca.crt", "tls.crt", "tls.key"), sys.argv[2:])}
print(json.dumps({"metadata": {"resourceVersion": sys.argv[1]}, "data": data}))
PY
    k patch secret "$secret" --type=merge --patch-file "$workspace/patch.json"
}

roll_and_verify() {
    local bundle=$1 expected actual
    expected=$(base64 -w0 "$bundle")
    k rollout restart deployment/orchestrator
    k rollout status deployment/orchestrator --timeout=180s
    # The current leader publishes the CA after its TLS listener is ready.
    for ((attempt=0; attempt<30; attempt++)); do
        actual=$(k get mutatingwebhookconfiguration misokube-pod-admission \
            -o 'jsonpath={range .webhooks[*]}{.clientConfig.caBundle}{"\n"}{end}')
        if [[ "$actual" == "$expected"$'\n'"$expected" ]]; then
            return 0
        fi
        sleep 2
    done
    printf '%s\n' 'Admission registration did not converge. Keep the current trust overlap and inspect the rollout.' >&2
    return 1
}

printf '%s\n' 'Publishing overlapping admission CA trust'
set_bundle "$workspace/overlap.ca"
roll_and_verify "$workspace/overlap.ca"
printf '%s\n' 'Switching all admission replicas to the new leaf'
set_bundle "$workspace/overlap.ca" "$certificate" "$key"
roll_and_verify "$workspace/overlap.ca"
printf '%s\n' 'Removing the previous admission CA trust'
set_bundle "$ca"
roll_and_verify "$ca"
