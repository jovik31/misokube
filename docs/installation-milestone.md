# Installation milestone

**Goal**  A cluster administrator with an eligible Kubernetes host, Helm and a kubeconfig can install one versioned MisoKube release with a single [site file](../charts/misokube/site.example.yaml). The operator can verify the installation without downloading the project.

## Target experience

The commands below describe the acceptance test for the milestone. They require a future qualified release. Until then, follow the [standalone installation guide](../charts/misokube/README.md) with a verified release bundle.

```bash
helm install misokube oci://registry-1.docker.io/jovik31/misokube \
  --version "$VERSION" --kube-context "$HOST" \
  -n misokube-system --create-namespace -f site.yaml --wait
helm test misokube --kube-context "$HOST" -n misokube-system --logs
```

The host still needs compatible Linux kernels, an unconfigured primary CNI, IPv4 Pod ranges and iptables kube-proxy. Arrange storage and metrics for tenant provisioning. Prevent enrollment until the checks pass.

## Delivery plan

| Work | Acceptance criterion | State |
| --- | --- | --- |
| Package the OCI chart | Embed four tested image digests and configure networking with one site file. | Installed by version from a loopback OCI registry with real images. Public digest verification remains open. |
| Bootstrap a fresh cluster | Check host compatibility before changing networking. Install the CRD and default Tenant in order. | Tested on kind with the default CNI disabled. The platform namespace must permit privileged workloads. |
| Manage credentials | Preserve operator-managed installations and support automatic issuance. | Tested automatic creation, upgrade reuse and live leaf renewal. Private keys and the token were absent from the four inspected Helm revisions. CA replacement remains an operator procedure. |
| Verify the installation | Check running digests, admission configuration and worker readiness. Exercise Pod, Service, DNS and isolation paths separately. | Read-only `helm test` passed. Separate host and two-vCluster probes passed before and after upgrade. |
| Qualify upgrades and publish | Test recovery, tenant data retention and the complete release suite. Pull anonymously from Docker Hub and verify the exact published digest. | Local upgrades passed. Full release qualification and publication remain pending. |

The setup Pod uses host networking and the configured API address before the CNI exists. It checks node architecture, Pod and Service address ranges, and kube-proxy. On first installation it rejects nodes that are already Ready. Each node's installer also checks BTF and competing CNI files. Helm installs the CRD before setup, so a failed preflight can leave a CRD and namespace. A deliberately incorrect Pod CIDR stopped the lab installation before any managed credentials or platform workloads appeared. Inspect the failed hook before retrying.

The Helm test has no Secret access or permission to create tenants. It waits up to one minute for old replicas to terminate and the complete rollout to pass verification. The release rehearsal provisions tenants separately so the test hook never needs an operator token. The local two-worker run covered S1, S2, S3, S5, S6, S11, D1 and D4. It does not qualify every kernel or replace the three-worker lifecycle suite.

## Maintainer workflow

[Docker Hub supports Helm charts](https://docs.docker.com/docker-hub/repos/manage/hub-images/oci-artifacts/). Use the existing public `jovik31/misokube` repository. The four images already have component-prefixed tags. Reserve semantic versions for charts. [Helm derives the repository and tag](https://helm.sh/docs/topics/registries/) from the chart name and version.

For a matching checkout and a complete public release, prepare the OCI package locally with Python 3.10+, PyYAML and Helm. Use a new version such as `X.Y.Z` or `X.Y.Z-rc.N`. Obtain the checksum pin from the protected release job independently of the download.

```bash
python3 -B hack/install/package_oci.py \
  --release "$BUNDLE_DIRECTORY" --pin "$MISOKUBE_RELEASE_SHA256" \
  --version "$VERSION" --output bin/oci
```

The packager verifies the original checksums, revision, installer metadata and image references. It rejects a package whose render differs from the original chart with those four pins. The build has no registry credentials and performs no upload. The existing public release bundle and its checksum stay intact.

The [release workflow](../.github/workflows/release-rehearsal.yml) accepts a new chart version on a manual publication request from `main`. Leave the version empty to publish only changed images. A versioned request runs the full rehearsal even when all images can be reused. It checks the public tag before publishing images and again before uploading the chart. The checks are not an atomic registry lock. Reserve chart tags for this publisher.

The protected job packages the tested chart with the four public image digests. It logs Helm into Docker Hub with a temporary credential directory, then checks the tag and compares an anonymous pull by digest to the uploaded bytes. A separate job installs that digest on a fresh three-worker cluster with no publisher credentials, runs `helm test`, starts the lab metrics add-on and verifies cross-worker Pod, Service, DNS and admission behavior.

Only announce a version after the verification job succeeds. If the upload succeeded but verification failed, the tag can already be public. Inspect the digest and rerun the verification job. Never repurpose the same tag for a different build.
