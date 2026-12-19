#!/usr/bin/env bash
set -euo pipefail
umask 077

context=$1
mode=${2:-ensure}
case "$context" in
    kind-*) ;;
    *) echo "Use a disposable kind context" >&2; exit 1 ;;
esac
case "$mode" in
    ensure|rotate) ;;
    *) echo "Expected ensure or rotate" >&2; exit 1 ;;
esac
k() { kubectl --context "$context" -n default "$@"; }
tls_secret=misokube-webhook-tls
issuer_secret=misokube-kind-webhook-issuer
exists=$(k get secret "$tls_secret" --ignore-not-found -o name)
if [[ -n "$exists" && "$mode" == ensure ]]; then
    exit 0
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
if [[ -z "$(k get secret "$issuer_secret" --ignore-not-found -o name)" ]]; then
    if [[ -n "$exists" ]]; then
        echo "Rotate this Secret using its configured issuer" >&2
        exit 1
    fi
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -noenc \
        -days 365 -subj '/CN=MIsoKube kind webhook CA' -addext 'basicConstraints=critical,CA:TRUE' \
        -addext 'keyUsage=critical,keyCertSign,cRLSign' -keyout "$work/ca.key" -out "$work/ca.crt"
    k create secret generic "$issuer_secret" --from-file=ca.key="$work/ca.key" --from-file=ca.crt="$work/ca.crt"
fi
k get secret "$issuer_secret" -o jsonpath='{.data.ca\.key}' | base64 -d > "$work/ca.key"
k get secret "$issuer_secret" -o jsonpath='{.data.ca\.crt}' | base64 -d > "$work/ca.crt"
service=misokube-webhook.default.svc
openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -noenc \
    -subj "/CN=$service" -keyout "$work/tls.key" -out "$work/request.csr"
printf 'subjectAltName=DNS:%s,DNS:%s.cluster.local\nextendedKeyUsage=serverAuth\n' "$service" "$service" > "$work/extensions"
openssl x509 -req -in "$work/request.csr" -CA "$work/ca.crt" -CAkey "$work/ca.key" \
    -days 30 -extfile "$work/extensions" -out "$work/tls.crt"

if [[ -z "$exists" ]]; then
    k create secret generic "$tls_secret" --type=kubernetes.io/tls \
        --from-file=ca.crt="$work/ca.crt" --from-file=tls.crt="$work/tls.crt" --from-file=tls.key="$work/tls.key"
else
    # Keep the CA from the existing Secret. The loader only accepts a renewed
    # certificate under the trust bundle that was registered at startup.
    k get secret "$tls_secret" -o jsonpath='{.data.ca\.crt}' | base64 -d > "$work/current-ca.crt"
    cmp "$work/current-ca.crt" "$work/ca.crt"
    python3 - "$work" > "$work/patch.json" <<'PY'
import base64
import json
import sys
from pathlib import Path

root = Path(sys.argv[1])
print(json.dumps({"data": {name: base64.b64encode((root / name).read_bytes()).decode()
                            for name in ("tls.crt", "tls.key")}}))
PY
    k patch secret "$tls_secret" --type=merge --patch-file "$work/patch.json"
fi
