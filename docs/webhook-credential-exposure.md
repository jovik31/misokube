# Historical admission webhook key

A private key from an earlier MisoKube webhook is recoverable from the history of this branch. Its matching certificate is a CA certificate valid through 23 March 2035. Treat the key as publicly known. The operational question is whether a deployment still trusts its public key, including through a certificate reissued with the same key.

The current orchestrator generates a fresh CA and serving key at each startup. It publishes the new CA in the `misokube-pod-admission` mutating webhook configuration and uses the new serving key for TLS. This replaces trust in that registration. A legacy registration, another cluster or a separately managed trust store requires its own check. [Orchestrator startup](../cmd/orchestrator/run.go) · [Certificate generation](../internal/webhook/tls.go) · [Webhook registration](../internal/webhook/registration.go)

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

## Replace affected trust

1. Identify the controller or deployment manifest that owns each matching registration. Check whether the same CA was installed in any other trust store. A change made only to a generated registration can be overwritten by its controller.
2. Generate an independent CA **and** serving key. For the `misokube-pod-admission` registration managed by this version, starting the current orchestrator performs both the generation and registration update. Coordinate the rollout with the cluster owner. The provided single-replica Deployment uses `Recreate`, and matching Pod admission can be temporarily unavailable during startup. For a legacy webhook, update its TLS source and trust bundle together, retaining any unrelated required roots. [Deployment and Service](../config/cluster/local_daemon.yaml)
3. Remove trust in the exposed public key wherever it was found. Issuing another certificate with that key preserves the exposure. Rerun the check and verify that an admission request matching the webhook's selector succeeds. A server-side dry run for a Pod labelled with an assigned tenant should return the node selector `misokube.com/tenant.<tenant>=true` without creating the Pod. [Pod admission behavior](../internal/webhook/pod_validation.go)

In the disposable two-worker Service test cluster the inventory contained the MisoKube mutating webhook. Its explicit CA bundle returned `CLEAR`. A server-side dry run returned the expected tenant node selector. This result covers that test cluster's admission configuration.

## Prevent another publication

Git ignores conventional local kubeconfigs, webhook serving directories and the deployed tenant API Secret manifest. The root and tenant API Docker build contexts exclude Git history and local credential paths. A GitHub Actions workflow scans the commits introduced by pushes and pull requests with Gitleaks and redacts matches. This check runs after GitHub receives the objects. A developer can check staged changes before committing with `gitleaks git --staged --redact=100 --max-decode-depth=2`. [Git exclusions](../.gitignore) · [Root image build context](../.dockerignore) · [Tenant API build context](../tenant-api/tenant-api/.dockerignore) · [Credential scan](../.github/workflows/credential-scan.yml)

The historical key remains recoverable from published history and existing clones. Removing it from published Git references requires a coordinated history rewrite and follow-up for other copies. Rotation of any affected trust comes first. [GitHub guidance on removing sensitive data](https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/removing-sensitive-data-from-a-repository)
