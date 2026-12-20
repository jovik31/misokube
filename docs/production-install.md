# MisoKube installation

For an existing Kubernetes lab on VMs, the [Proxmox workflow](../hack/proxmox/README.md)
automates platform installation, tenant provisioning and Service tests.
It accepts a public release or images built with the private lab publisher.

The production manifest targets a fresh Linux amd64 host cluster or an upgrade
of MisoKube already installed in `misokube-system`. The legacy install in
`default` needs a migration before switching namespaces. Use a supported host
Kubernetes release with iptables kube-proxy, the MisoKube CNI as primary CNI,
working node metrics, and a default StorageClass for vCluster claims. Start
with a working control plane and an unconfigured primary CNI. Run the preflight
against the intended context. It checks node architecture, Pod and Service
CIDRs, kube-proxy mode, and existing registered vCluster API backends. On each
node the CNI installer checks kernel BTF and refuses a competing CNI config
before publishing its binary or configuration.

The NodeAgent and CNI run as root. Keep the host directory
`/var/run/misokube` root-owned and unwritable by group and others.
The agent binds `misokube.sock` there with mode `0600`. It refuses to
replace a live socket, symlink or regular file. Treat repeated CNI DEL
errors as incomplete cleanup and investigate the agent before draining
or removing the node.

Require effective Baseline or Restricted Pod Security Admission enforcement
for tenant workloads on the host. Review workloads in existing Namespaces
before enrollment. Restrict virtual API NodePorts to authorized clients and
VXLAN to the trusted worker underlay.
[Deployment trust boundary](vcluster-service-specification.md#deployment-trust-boundary) ·
[Security conditions to verify](threat-model.md#conditions-for-applying-the-claim) ·
[Deployment gates and operator checks](threat-model.md#deployment-gates)

Create the platform namespace and provision TLS and authentication material.
Use the platform trust check on the target cluster when migrating an existing
webhook installation. [Webhook trust and recovery](webhook-credential-exposure.md)

```bash
kubectl --context my-host apply -f config/production/namespace.yaml
kubectl --context my-host -n misokube-system create secret generic misokube-webhook-tls \
  --from-file=ca.crt=/secure/webhook/ca.crt \
  --from-file=tls.crt=/secure/webhook/tls.crt \
  --from-file=tls.key=/secure/webhook/tls.key
kubectl --context my-host -n misokube-system create secret tls tenant-api-tls \
  --cert=/secure/tenant-api/tls.crt --key=/secure/tenant-api/tls.key
kubectl --context my-host -n misokube-system create secret generic tenant-api-auth \
  --from-file=token=/secure/tenant-api/token
```

Use certificates for `misokube-webhook.misokube-system.svc` and
`tenant-api.misokube-system.svc` respectively. The webhook Secret uses the
issuer's public certificate in `ca.crt`.
Generate the Tenant API bearer token without a trailing newline since the
Secret supplies the exact token bytes.

Export the following values for the direct installer or the
[Helm targets](#install-with-helm). If you have the [release bundle](#public-docker-hub-releases),
export `MISOKUBE_IMAGES_FILE=/path/to/images.json` in place of the first
four variables. A conflicting image variable stops the installer. Always
set the three network variables for your cluster.

| Variable | Value |
| --- | --- |
| `MISOKUBE_DAEMON_IMAGE` | Registry image reference with `@sha256:` digest |
| `MISOKUBE_ORCHESTRATOR_IMAGE` | Registry image reference with `@sha256:` digest |
| `MISOKUBE_CNI_IMAGE` | Registry image reference with `@sha256:` digest |
| `MISOKUBE_TENANT_API_IMAGE` | Registry image reference with `@sha256:` digest |
| `MISOKUBE_POD_CIDR` | Host cluster's IPv4 Pod CIDR |
| `VCLUSTER_HOST_API_IP` | Host API's IPv4 address reachable from the syncer on TCP 6443 |
| `VCLUSTER_EXTERNAL_HOST` | DNS name or IPv4 address clients use for virtual API NodePorts |
| `MISOKUBE_IMAGE_PULL_SECRET` | Optional name of an existing registry Secret in `misokube-system` |
| `MISOKUBE_HELM_CHART` | Optional local path to a verified `.tgz` for the Helm targets. Omit to package the checkout. |

For private images, both installers attach the named pull Secret to
the DaemonSet and both Deployments. This also covers the CNI init container.
Use a registry account with pull access only. The variable holds a Secret
name and should never contain a token. Leave it unset for public pulls.

Run the renderer before applying to review the pinned workload images, admission
policies, RBAC and endpoints. The installer uses only the explicit context.
The `make install` alias also requires `PRODUCTION_CONTEXT` and pinned
images. Earlier standalone Tenant API targets imported an image into the
local container runtime and applied resources in `default`. Use the platform
installer or Helm to deploy all four components together.

```bash
make render-production > misokube.yaml
make preflight-production PRODUCTION_CONTEXT=my-host
make install-production PRODUCTION_CONTEXT=my-host
make verify-production PRODUCTION_CONTEXT=my-host
make enroll-tenant CONTEXT=my-host TENANT_API_NAMESPACE=misokube-system TENANT=demo
```

## Install with Helm

Start with the [host prerequisites and three platform Secrets](#misokube-installation)
above. Use a matching checkout and [verified release bundle](#install-a-published-build).
Replace the example paths, addresses and context. If you built your own images,
export the four digest variables above and omit the first two exports.
The targets need Bash, Make, Python 3, kubectl and Helm. CI uses Helm 4.3.1.

```bash
export MISOKUBE_IMAGES_FILE=/secure/release/images.json
export MISOKUBE_HELM_CHART=/secure/release/misokube-0.1.0.tgz
export MISOKUBE_POD_CIDR=10.244.0.0/16
export VCLUSTER_HOST_API_IP=10.80.1.10
export VCLUSTER_EXTERNAL_HOST=vclusters.example.org

make render-helm > misokube-helm.yaml
# Review the render, then select the host cluster explicitly.
make install-helm PRODUCTION_CONTEXT=my-host
make verify-production PRODUCTION_CONTEXT=my-host
```

`render-helm` works offline. `install-helm` validates the chart and inputs,
checks the host API and required Secret names, bootstraps the Namespace,
Tenant CRD and default Tenant, and waits for the Helm rollout. Use this same
path for upgrades. A failed readiness check needs operator investigation
before admitting tenants. The release owns cluster-wide resources. Use one
installation per host in `misokube-system` and plan a separate migration for
resources already managed by the direct installer.

### Native Helm commands

For site-specific values inside the checkout, create `config/local/` and
copy the [chart defaults](../charts/misokube/values.yaml) to
`config/local/values.yaml`. Git ignores this directory. Helm reads the file
only when you pass it with `-f`. Supply the four image digests and three network
values. Set `imagePullSecret` for private images. All Secret settings take
existing Secret names. For a public bundle, use its packaged chart and add
`-f images-values.json` after `-f config/local/values.yaml` for the verified digests.
For a source build, `make package-helm` assembles the shared RBAC, workloads,
admission policies and CRD into a self-contained package. The source chart
directory requires this build step.

```bash
MISOKUBE_POD_CIDR=10.244.0.0/16 make preflight-production PRODUCTION_CONTEXT=my-host
make bootstrap-production PRODUCTION_CONTEXT=my-host
make package-helm
helm --kube-context my-host upgrade --install misokube bin/helm/misokube-0.1.0.tgz \
  --namespace misokube-system --skip-crds --wait --timeout 5m -f config/local/values.yaml
make verify-production PRODUCTION_CONTEXT=my-host
```

Repeat the bootstrap step for CRD upgrades. [Helm CRD lifecycle](https://helm.sh/docs/chart_best_practices/custom_resource_definitions/)

### Verify the installation

The readiness check schedules an ephemeral tenant's Pods on two workers. It
checks that host admission denies a wildcard toleration in the tenant
Namespace, verifies stable tenant selectors and worker eligibility, and
tests direct Pod traffic, a ClusterIP and DNS. It then deletes the test
resources. Set `MISOKUBE_PROBE_IMAGE` if workers
need a mirrored BusyBox image. For uninterrupted admission rollouts, keep
three eligible nodes available for two host-networked replicas and one surge
replica. One elected replica writes Tenant placement and webhook registration.

## Inspect worker policy readiness

The NodeAgent uses the platform Namespace from the downward API. Its
`misokube-policy-heartbeats` Role allows get, create and update on Leases
in that Namespace. The leader lists Leases and patches the worker's
`misokube.com/policy-ready` label and the inverse
`misokube.com/policy-unavailable=true:NoSchedule` taint. Restrict write access to platform
identities. Keep node clocks synchronized. These Leases are independent
of the kubelet's own heartbeat.

```bash
kubectl get nodes -L misokube.com/vtep-ready,misokube.com/policy-ready
kubectl get nodes -o 'custom-columns=NAME:.metadata.name,TAINTS:.spec.taints'
kubectl -n misokube-system get leases -l misokube.com/policy-heartbeat=true \
  -o 'custom-columns=NODE:.metadata.ownerReferences[0].name,UID:.spec.holderIdentity,RENEWED:.spec.renewTime,TTL:.spec.leaseDurationSeconds'
kubectl -n misokube-system logs -l app=daemon -c daemon --prefix --since=10m --tail=-1
```

A healthy participating worker should have both labels set to `true` and
no policy taint. Compare its
Node UID with the Lease holder. An empty renewal time means the agent has
yet to publish policy. A 30-second-old heartbeat is ineligible. The leader
normally sweeps every two seconds. Check leader election, API connectivity,
time synchronization, RBAC and NodeAgent publication errors when the label
is missing. Never force it to true to unblock a rollout.

The DaemonSet runs `/daemon --check-ready`. It asks the running agent for
its local admission status over the Unix socket, checking the same deadline
and pinned direct policy as ADD. This internal request works with the
installed CNI 0.4.0 configuration. A successful probe still leaves live API
identity checks for each ADD.

A NoSchedule taint affects new placements for **all** Pods without a matching
toleration on that worker. The agent and orchestrator tolerate it for recovery.
The `misokube-worker-eligibility` admission policy denies tenant tolerations
for this key and wildcard tolerations covering NoSchedule at creation and
update. Use specific tolerations for unrelated infrastructure taints.

A failed policy refresh blocks new attachments and can interrupt existing
traffic on that worker. The agent retries automatically. Look for successful
policy publication, a new renewal time, the restored label and successful
Pod and Service controls before declaring recovery. A local CNI failure
after binding may leave the Pod waiting for its sandbox. Check the host Pod
events as well as scheduling. See
[worker recovery](vcluster-service-specification.md#worker-eligibility-and-attachment).

## Upgrade and recover

Save the current chart, pinned image references, and a storage-level backup of
each vCluster control-plane PVC before upgrading. Keep the Kubernetes API and
administrative node access available independently of Pod networking. After a
failed Helm upgrade, roll back to the last verified revision and rerun
`verify-production`. Confirm that every node runs the selected daemon image
before reopening tenant access. Rollback to an image predating direct leases
restores that image's behavior on any worker where its TC programs load.

When introducing worker readiness, roll out the RBAC, NodeAgents, leader
and webhook together. Check the Lease and both labels on every participating
worker before resuming provisioning. Review existing tenant tolerations
for the reserved key and wildcards. Recreate any Pods from experimental
builds that used the temporary policy-ready label as a required selector.
Kubelet can reject them on a slow reboot. The new selector contains the
stable tenant membership. Plan for a scheduling pause during a mixed
rollout. Reverting to an older agent also reverts its attachment and
revocation behavior.

The Tenant API image defaults to the checksum-pinned vCluster 0.37.8 chart.
To rehearse another version on kind, set both `VCLUSTER_CHART_VERSION` and
`VCLUSTER_CHART_SHA256` at build time and deploy the image digest with the
matching MisoKube RBAC manifests.

```bash
docker build -f tenant-api/tenant-api/deploy/Dockerfile \
  -t localhost:5005/misokube/tenant-api:vcluster-0.37.8 tenant-api/tenant-api
```

Each provisioning request installs or upgrades its named vCluster with the
bundled chart. The API checks the latest Helm revision before provisioning and
rejects downgrades, skipped minor versions, and in-place upgrades to the
fresh-deployment 0.38 line. Rolling back the platform Helm release restores
the Tenant API image. Before reopening provisioning after a rollback, verify
the selected image includes the version guard. A provisioning request against
an image older than the guard can downgrade a tenant. Recover an already
upgraded vCluster through its tested backup and restore procedure. Verify the
retained PVC, API Service and existing kubeconfig when rehearsing an in-place
upgrade. [Upgrade guide](https://www.vcluster.com/docs/vcluster/operate/upgrade/upgrade-version) · [0.38 release notes](https://www.vcluster.com/docs/vcluster/reference/release-notes/0-38)

On a worker that lost power, confirm it is fenced before deleting its Node
object. Verify the replacement worker has a new Node registration, a valid Pod
CIDR, a ready CNI and its own policy heartbeat. Check tenant assignments and the surviving nodes' routes
before resuming work. A node-local storage class requires a backup or restore
plan for permanently lost vCluster volumes.

Direct Pod TCP and UDP traverse host connection tracking after TC validates
the tenant pair. Size the host's conntrack table for direct connections as
well as Service and egress connections. Allow forwarding on the managed Pod
and VXLAN interfaces. Reserve packet-mark bit 29 for the TC handoff and
conntrack-mark bits 16–30 for Service flow steering and generation checks.

## Uninstall

1. Stop provisioning and back up tenant control-plane and workload data.
   Export any vClusters being relocated. Keep CRDs, tenant Namespaces and PVCs
   until their owners verify recovery. A bound Namespace keeps its Tenant
   finalizer in place.
2. Cordon and drain the nodes while the CNI daemon can still handle Pod DEL.
   Move platform workloads, including DNS and storage provisioners, as required
   by the target CNI. Confirm that MisoKube-owned veths are gone on every node.
3. Uninstall the chart or remove the recorded installer resources through the
   Kubernetes API. Remove the dynamically registered
   `misokube-pod-admission` webhook once dependent workloads are drained.
   Once the leader and agents have stopped, remove stale
   `misokube.com/policy-ready` labels, `misokube.com/policy-unavailable`
   NoSchedule taints and the platform Leases marked
   `misokube.com/policy-heartbeat=true`. These objects are created at
   runtime and can outlive a Helm uninstall while a Node remains registered.
4. On each drained node, run
   `sudo bash hack/install/cleanup-node.sh check <cluster-pod-cidr>`, then
   `sudo bash hack/install/cleanup-node.sh apply <cluster-pod-cidr>`.
   The command preserves the CNI binary and durable IPAM directory for recovery.
   Audit any matching unlabelled masquerade rules left by earlier releases
   before removing them. Install the replacement CNI and verify networking
   before uncordoning nodes.

The kind restore rehearsal demonstrates recovery of the vCluster control-plane
datastore using an offline archive of a disposable local-path PVC. On production
storage, use the provider's tested CSI/data backup procedure and restore
workload volumes separately. Retained databases and snapshots belong to the same
tenant principal. [vCluster backup scope](https://www.vcluster.com/docs/vcluster/operate/backup-restore/backup)

## Rehearse on kind with a local registry

Run the release rehearsal from a clean Git checkout with Docker Buildx, kind,
kubectl, Helm, OpenSSL and Python 3 available. Pass a new artifact directory.
The [tool installer](../.github/actions/cluster-tools/action.yml) pins client
versions used by CI. The [release workflow](../.github/workflows/release-rehearsal.yml) uses a disposable
[three-worker kind cluster](../config/cluster/kind_cluster_release.yaml).
Check `sysctl fs.inotify.max_user_instances` on the Docker host. CI raises
its disposable runner's limit to at least 1024. A shared WSL limit of 128 caused containerd
to fail creating its CNI configuration watcher on a repeated worker restart.
Check the containerd and kubelet journals for fsnotify errors if a worker
fails to restart. The MisoKube probe depends on a working container runtime.

```bash
mkdir -p artifacts
bash hack/e2e/kind-release.sh artifacts/release-rehearsal
```

The script uses a disposable BuildKit builder and a Git archive of the
checked-out commit. CI passes the checksummed build archives to the same
script. Both paths record the revision, image digests, Helm package and
test evidence. The full rehearsal runs the
full vCluster acceptance suite, the three-tenant traffic matrix, held-reply
and VIP reuse checks, both worker membership scenarios and a PVC restore.
[Release evidence](service-review-findings.md)

For the extra kind worker, the test mounts the running kernel's configuration
read-only when it exists in `/boot`. If kubeadm's only reported preflight
error is the missing kernel configuration module, the test logs the failure
and retries once with `--ignore-preflight-errors=SystemVerification`.
This skips that group of kubeadm checks for the disposable worker. It still
requires registration, readiness, the CNI socket, a fresh policy heartbeat
and the traffic checks. Keep normal preflight checks on production nodes.

For an existing disposable cluster, use `make kind-release-registry` to
configure the loopback image registry. The [acceptance suite](vcluster-service-specification.md#acceptance-checks)
can run against vClusters you already provisioned with the Tenant API.

## Continuous integration

Pushes and pull requests skip CI when every changed file is under `docs/`
or has the `.md` extension. Changes that also touch other files run the
usual checks. Merge queue checks and manual rehearsals always run.

The [CI workflow](../.github/workflows/ci.yml) calls separate workflows.
The first four run in parallel. Each later stage requires the preceding
checks to pass.

| Workflow | Checks |
| --- | --- |
| [Lint](../.github/workflows/lint.yml) | Go formatting, Staticcheck on handwritten packages, actionlint, Bash syntax, ShellCheck, Python compilation, Ruff, YAML parsing and duplicate keys, Clang for both eBPF variants and BuildKit Dockerfile checks |
| [Vet](../.github/workflows/vet.yml) | Go vet, module verification, tidy checks in both modules, regeneration and drift checks for Kubernetes clients |
| [Credential scan](../.github/workflows/credential-scan.yml) | Gitleaks on the source tree, introduced commits for Git events and checks for ignored credential paths |
| [Unit](../.github/workflows/unit.yml) | Both Go modules with the race detector and coverage summaries, offline tests for publication and worker joins |
| [Integration](../.github/workflows/integration.yml) | IPAM persistence, live eBPF, offline VM lab scripts, strict Helm lint, negative inputs and parity with the direct installer for private and public images |
| [Build](../.github/workflows/build.yml) | Four Linux amd64 archives, SHA-256 checksums and the commit used to build them |
| [End to end](../.github/workflows/e2e.yml) | Load those archives and verify real tenant traffic on kind |

Branch pushes outside `main` run through integration. Pull requests,
merge groups and pushes to `main` also build and run end-to-end tests.
The default is the smoke suite. Pull requests changing the release driver,
worker lifecycle, restore script or release workflow run the full suite.
Manual rehearsals always run the full suite. Only the manual workflow
can continue to [publication](#publish-a-tested-revision).

The unit suite excludes tests named `TestIntegration*`. CI runs the five
kernel integration tests separately with `bash hack/e2e/test-ebpf.sh` and
fails on a skipped case.
This tests local and remote Pod lifecycle, restart recovery and TC program
map sharing. Run trusted code on a disposable Linux amd64 Docker host.
The test container has its own network namespace and BPF filesystem and
receives the `NET_ADMIN`, `BPF` and `PERFMON` capabilities.
The test script compiles with `misokube_test_bpffs` to mount the private
filesystem at `/run/test-bpffs` on runners that restrict writes under `/sys`.
Regular builds and the live kind test use the node path `/sys/fs/bpf`.

The smoke suite pushes the loaded images to a loopback registry and exercises
`make install-helm` on a fresh three-worker cluster. It checks admission,
provisions two vClusters through the Tenant API and runs S1, S2, S3, S5,
S6 and D1. These cover local and remote ClusterIPs, direct Pod traffic and
tenant DNS. Cross-tenant TCP and UDP probes check both the client response
and backend delivery, with successful same-tenant probes before and after.
DNS probes separately check resolution and lack of cross-tenant replies.

To reproduce the checks, use a clean commit and the tools listed above.
The offline chart test also requires PyYAML. The lint workflow lists tool
versions. Use new output directories.

```bash
mkdir -p artifacts
make fmt-check lint lint-scripts lint-bpf lint-dockerfiles
make verify-modules vet unit
go test -race -count=1 -run '^TestIntegration' ./internal/nodeipam
bash hack/e2e/test-ebpf.sh
bash hack/install/test-chart.sh artifacts/checked-chart
bash hack/e2e/kind-release.sh --smoke artifacts/ci-smoke
```

The CI run provides `misokube-helm-<sha>` with the chart, source revision
and checksums, and `misokube-smoke-<sha>` with traffic results when available.
Use trusted runs and check `source-commit` and `sha256sum --check SHA256SUMS`
before using a chart with your own pinned images. The chart artifact contains
no published image references. For public deployments, download the matching
[release bundle](#install-a-published-build). CI needs no deployment secrets.
An administrator can require the checks in the target branch's ruleset.
[Repository workflow](../.github/workflows/ci.yml) ·
[GitHub status checks](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-rulesets/available-rules-for-rulesets#require-status-checks-to-pass-before-merging)

## Public Docker Hub releases

The release repository is `docker.io/jovik31/misokube`. Each release has
four images for Linux amd64. The daemon includes the eBPF programs compiled
from the same source revision, the CNI image supplies the host binary, the
orchestrator handles assignment and admission, and the Tenant API image
includes the pinned vCluster chart. Tags use `<component>-<image-id>`,
where the ID is the full 64 hexadecimal digits of the tested Docker
image ID. Deploy using the manifest digests from the verified bundle.
A bare repository name or
`latest` cannot identify a complete release.

The [image builder](../hack/e2e/release-images.sh) sets
[`SOURCE_DATE_EPOCH`](https://docs.docker.com/build/ci/github-actions/reproducible-builds/)
and [rewrites layer timestamps](https://github.com/moby/buildkit/blob/master/docs/build-repro.md).
The image ID includes runtime configuration and uncompressed layer identities.
Changing only a commit or run number leaves the tags unchanged. A change to
an installed package can still produce a new image from unchanged Go code.

### Install a published build

1. Select the approved **Release rehearsal** run for the commit being deployed.
   Download its `misokube-public-<git-sha>-<attempt>` artifact. The other
   rehearsal artifact points to a loopback registry and works only in the lab.
   If a public bundle is unavailable, obtain a verified copy from the
   maintainer or [build private images](../hack/proxmox/README.md#publish-four-images-to-private-docker-hub).
2. Extract into a fresh directory, check `source-commit` against the approved
   commit and run `sha256sum --check SHA256SUMS` there. The checksum detects
   file changes. Establish who produced the bundle through the trusted GitHub
   run independently. Keep a copy with your release records.
3. Use the matching checkout and set `MISOKUBE_IMAGES_FILE` for direct
   installation or use the [Helm instructions](#install-with-helm) with the
   included chart and `images-values.json`. Use `--public` for the
   [VM lab](../hack/proxmox/README.md#install-and-run-the-complete-demo).
   No Docker Hub credential is required for public pulls. The platform
   still needs TLS and the Tenant API provisioning token.

To check the four references from the bundle directory on a machine with Docker,
run the following command. The cluster nodes must also have registry access.

```bash
python3 - <<'PY'
import json
import subprocess
from pathlib import Path

images = json.loads(Path("images-values.json").read_text())["images"]
for name in ("daemon", "orchestrator", "cni", "tenantAPI"):
    subprocess.run(["docker", "pull", "--platform", "linux/amd64", images[name]], check=True)
PY
```

### Publish a tested revision

1. Create or verify the [public repository](https://docs.docker.com/docker-hub/repos/manage/access/)
   `jovik31/misokube` under the intended Docker Hub account. The publisher
   refuses to proceed unless the anonymous Docker Hub API confirms the name,
   owner and public visibility.
2. Sign in to Docker as `jovik31`. Open **Account settings → Personal access
   tokens → Generate new token**. Use a descriptive name, an expiry and
   **Read & Write** permissions. Leave delete access disabled.
   [Docker token guide](https://docs.docker.com/security/access-tokens/personal-access-tokens/)
3. In the repository's [Settings → Environments](https://github.com/jovik31/misokube/settings/environments),
   create or select `dockerhub-public`. Under **Deployment branches and tags**
   choose **Selected branches and tags** and allow only the branch `main`.
   Configure required reviewers where available. Under **Environment secrets**
   choose **Add secret**, enter `DOCKERHUB_TOKEN`, paste the token as the value
   and save. Only the publish step reads it. Keep the token out of Git,
   workflow inputs, Helm values and cluster Secrets. The repository ignores
   local paths including `.secrets/`, `.docker/`, `DOCKERHUB_TOKEN` and
   `dockerhub-token.txt`. Ignore rules protect filenames only. Revoke and
   replace any token that was committed or logged.
   [GitHub environment secrets](https://docs.github.com/en/actions/how-tos/write-workflows/choose-what-workflows-do/use-secrets#creating-secrets-for-an-environment)
4. From GitHub Actions, dispatch **Release rehearsal** on `main` with
   **publish** selected. The default runs the rehearsal alone. Pull requests
   and pushes cannot start this publishing workflow.
5. After all checks pass, the comparison job queries the public tags without
   the publisher token. It pulls existing images by digest and checks their
   IDs against the rehearsal. A mismatched ID or registry error stops the
   run. Only an HTTP 404 on a content tag marks that component as new.
   If all four already exist, the protected job is skipped. The summary
   lists the verified digests and no new public bundle is issued.
6. If any component is new, the protected job loads the original archives,
   checks all four IDs against the rehearsal, repeats the public lookup
   and pushes only missing tags. It verifies anonymous digest access and
   the IDs of newly uploaded images before packaging all four references
   with the tested chart. A failed push can leave partial tags. Investigate
   the failure and rerun to reuse verified tags. Deploy only the bundle
   from a successful run. These checks do not sign or attest the build.
