# Historical admission webhook key

A private key from an earlier MisoKube webhook is recoverable from the history of this branch. Its matching certificate is a CA certificate valid through 23 March 2035. Treat the key as publicly known. The operational question is whether a deployment still trusts its public key, including through a certificate reissued with the same key.

The orchestrator uses the `misokube-webhook-tls` Secret mounted by the
Deployment. Supply `tls.crt`, `tls.key` and the public issuer bundle `ca.crt`.
The serving certificate needs the webhook Service DNS name in its SAN. Keep
the CA signing key with the issuer. The orchestrator starts the TLS listener
before publishing the trust bundle to `misokube-pod-admission`. It loads
renewed serving certificates from the mounted Secret under the existing
bundle. For a CA transition use
`bash hack/install/rotate-webhook-ca.sh CONTEXT NAMESPACE NEW_CA NEW_CERT NEW_KEY`.
The command publishes both public roots, rolls both admission replicas on the
new leaf, then removes the old public root. Check the serving certificate and
registration after rotation, and keep the overlapping bundle available if a
rollout stops partway.
[TLS loader](../internal/webhook/reload_tls.go) ·
[Webhook service TLS](https://kubernetes.io/docs/reference/access-authn-authz/extensible-admission-controllers/#service-reference)

`make kind-webhook-tls` issues a local certificate for disposable kind
deployments. Run `bash hack/e2e/kind-webhook-tls.sh "$CONTEXT" rotate` to
exercise renewal under the same lab CA.

## Check an installation

Run these commands from the repository root in Bash with `CONTEXT` set to the intended kubectl context. The checker needs read access to the mutating and validating webhook configurations. It compares the SHA-256 fingerprint of the public key in every explicit CA certificate, including bundles with multiple certificates. It prints registration names and results. [Trust checker](../hack/check-webhook-trust/main.go) · [Kubernetes webhook TLS configuration](https://kubernetes.io/docs/reference/access-authn-authz/extensible-admission-controllers/#service-reference)

```bash
set -o pipefail
mkdir -p bin
go build -o bin/check-webhook-trust ./hack/check-webhook-trust
kubectl --context="${CONTEXT:?set the intended kubectl context}" \
  get mutatingwebhookconfigurations,validatingwebhookconfigurations -o json |
  bin/check-webhook-trust
```

| Result | Meaning and action |
| --- | --- |
| `CLEAR` (exit 0) | The expected MisoKube registration was present and every supplied explicit bundle was readable and free of the exposed public key. |
| `MATCH` (exit 1) | At least one bundle contained the key. Replace the affected trust as described below. Review any `UNKNOWN` entries from the same run as well. |
| `UNKNOWN` (exit 2 when there is no match) | The check was incomplete. Investigate missing registrations, unreadable bundles or missing permissions. A webhook with an omitted CA bundle uses the API server's system roots, which require separate inspection. |

Check the [registration](../internal/webhook/registration.go) separately.
The trust checker only inspects the supplied bundles for the historical key.

```bash
kubectl --context "$CONTEXT" get mutatingwebhookconfiguration misokube-pod-admission -o yaml
```

Expect one `pods.misokube.com` webhook with `failurePolicy: Fail` for
core `v1` Pod CREATE and UPDATE. No Namespace or object selector should
limit the rule. In `misokube-system` compare the single
`require-pod-admission` match condition with the [registration](../internal/webhook/registration.go)
and verify the [platform policy and binding](../config/admission/platform.yaml).
The condition allows trusted controllers to recreate the orchestrator
and, in proxy-free mode, the NodeAgent that routes to the webhook.
Verify the `misokube-webhook` Service, its Namespace and
the issuer bundle against the intended deployment. Other Pod writes can
still block cluster-wide. Follow the [recovery procedure](production-install.md#upgrade-and-recover)
if the replicas are unavailable.

## Replace affected trust

1. Identify the controller or deployment manifest that owns each matching registration. Check whether the same CA was installed in any other trust store. A change made only to a generated registration can be overwritten by its controller.
2. Generate an independent CA **and** serving key. Use the CA rotation command to roll the MisoKube admission replicas. Keep three eligible nodes available so a new host-networked replica can start before either serving replica is removed. For a legacy webhook, update its TLS source and trust bundle together, retaining any unrelated required roots. [Deployment and Service](../config/cluster/local_daemon.yaml)
3. Remove trust in the exposed public key wherever it was found. Issuing another certificate with that key preserves the exposure. Rerun the trust and registration checks.
4. Verify [Pod admission](../internal/webhook/pod_validation.go) with server-side dry runs in an [enrolled host Namespace](production-install.md#enroll-and-migrate-tenant-namespaces) with an assigned tenant. A compliant Pod creation should return the selector `misokube.com/tenant.<tenant>=true`. An update adding a `misokube.com/tenant` label to an existing Pod should be denied by the webhook, even for the bound tenant. Confirm the denial reason. A timeout or TLS failure leaves admission unverified.

In the disposable two-worker Service test cluster the inventory contained the MisoKube mutating webhook. Its explicit CA bundle returned `CLEAR`. A server-side dry run for a Pod in a Namespace bound to the tenant returned the expected tenant node selector. This result covers that cluster's admission configuration at the time. The revised UPDATE check needs separate verification.

## Prevent another publication

Git ignores conventional local kubeconfigs, webhook serving directories and the deployed tenant API Secret manifest. The root and tenant API Docker build contexts exclude Git history and local credential paths. A GitHub Actions workflow scans the commits introduced by pushes and pull requests with Gitleaks and redacts matches. This check runs after GitHub receives the objects. A developer can check staged changes before committing with `gitleaks git --staged --redact=100 --max-decode-depth=2`. [Git exclusions](../.gitignore) · [Root image build context](../.dockerignore) · [Tenant API build context](../tenant-api/tenant-api/.dockerignore) · [Credential scan](../.github/workflows/security.yml)

The historical key remains recoverable from published history and existing clones. Removing it from published Git references requires a coordinated history rewrite and follow-up for other copies. Rotation of any affected trust comes first. [GitHub guidance on removing sensitive data](https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/removing-sensitive-data-from-a-repository)
