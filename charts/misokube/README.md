# MisoKube Helm chart

Install one release in `misokube-system` on a prepared Linux amd64 host cluster.
MisoKube installs the primary CNI and cluster-wide admission policies. Start with
an unconfigured CNI, IPv4 Pod CIDRs, kernel BTF and iptables kube-proxy. Arrange
metrics and a default StorageClass for tenant provisioning.

Follow the [operator guide](https://github.com/jovik31/misokube/blob/main/docs/production-install.md#install-with-helm)
in the matching checkout for the three required Secrets, network settings,
preflight, Tenant CRD and default Tenant. Use `make package-helm` to assemble a
chart from source. The build pulls canonical manifests from the checkout.

With the host prerequisites and environment variables configured, set
`MISOKUBE_HELM_CHART` to the verified package path and run
`make install-helm PRODUCTION_CONTEXT=my-host`. Run `make verify-production
PRODUCTION_CONTEXT=my-host` before enrolling tenants.

For native Helm, use the packaged chart with `--namespace misokube-system
--skip-crds` after bootstrap. Supply the four image digests in `images` and set
`network.podCIDR`, `network.hostAPIIPv4` and `network.vclusterExternalHost`.
The optional `imagePullSecret` and entries under `secrets` are names of existing
Kubernetes Secrets. Keep credential values outside Helm.
