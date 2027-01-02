# Include shared make fragments.
include $(wildcard make/*.mk)

.DEFAULT_GOAL := help

## -----------------------------------------------------------------------------
## Local MisoKube / kind configuration
## -----------------------------------------------------------------------------

KIND_CLUSTER_NAME ?= misokube-cluster
KIND_CONTEXT      ?= kind-$(KIND_CLUSTER_NAME)
KIND_CONFIG       ?= config/cluster/kind_cluster_deployment.yaml

KIND_NFTABLES_NAME ?= misokube-nftables
NFTABLES_KUBECONFIG := $(LOCALBIN)/$(KIND_NFTABLES_NAME).kubeconfig

KIND_NODE_IMG        ?= kind-node-nettool:v1.36.4
KIND_NODE_DOCKERFILE ?= hack/e2e/kind-node/Dockerfile

# Preserve per-node images from a custom KIND_CONFIG unless explicitly overridden.
ifneq ($(origin KIND_NODE_IMG),file)
KIND_IMAGE_FLAG := --image "$(KIND_NODE_IMG)"
endif

# Local runtime image tags. These must match config/cluster/local_daemon.yaml.
DAEMON_COMPONENT       ?= daemon
DAEMON_IMG             ?= localhost/misokube/daemon:dev

ORCHESTRATOR_COMPONENT ?= orchestrator
ORCHESTRATOR_IMG       ?= localhost/misokube/orchestrator:dev

CNI_COMPONENT          ?= cni
CNI_IMG                ?= localhost/misokube/cni:dev

# Optional local kind binaries.
KIND_BUILD_DIR ?= $(LOCALBIN)/kind
KIND_GOOS      ?= linux
KIND_GOARCH    ?= amd64

RBAC_ORCHESTRATOR_DIR ?= config/rbac/orchestrator
RBAC_DAEMON_DIR       ?= config/rbac/daemon
CRD_DIR               ?= config/crd/bases
ADMISSION_DIR         ?= config/admission

LOCAL_DEPLOYMENT      ?= config/cluster/local_daemon.yaml
WEBHOOK_CONFIGURATION ?= misokube-pod-admission

# Local E2E fixtures and test runner.
E2E_TENANT_A ?= hack/e2e/fixtures/tenant-a.yaml
E2E_TENANT_B ?= hack/e2e/fixtures/tenant-b.yaml
E2E_PODS     ?= hack/e2e/fixtures/pods.yaml
E2E_TEST     ?= hack/e2e/connectivity.sh
E2E_TIMEOUT  ?= 180s


##@ Help

.PHONY: help
help: ## Show available make targets
	@awk ' \
		/^##@/ { \
			section = substr($$0, 5); \
			printf "\n%s\n", section; \
		} \
		/^[a-zA-Z0-9_-]+:.*? ##/ { \
			split($$0,a,":"); \
			target = a[1]; \
			desc = $$0; sub(/^.*## /, "", desc); \
			printf "  %-30s %s\n", target, desc; \
		} \
	' $(MAKEFILE_LIST)


##@ eBPF

.PHONY: bpf-generate
bpf-generate: ## Generate Go bindings for TC eBPF programs
	$(GO) generate ./pkg/ebpf/loader


##@ Standard Docker builds

DOCKERFILE ?= Dockerfile

.PHONY: build-orchestrator
build-orchestrator: ## Build orchestrator with the repository Dockerfile
	$(DOCKER) build \
		--build-arg BINARY=$(ORCHESTRATOR_COMPONENT) \
		-f $(DOCKERFILE) \
		-t $(ORCHESTRATOR_IMG) .

.PHONY: build-daemon
build-daemon: ## Build daemon and eBPF programs inside Docker
	$(DOCKER) build \
		--build-arg BINARY=$(DAEMON_COMPONENT) \
		-f $(DOCKERFILE) \
		-t $(DAEMON_IMG) .

.PHONY: build-cni
build-cni: ## Build CNI installer image with the repository Dockerfile
	$(DOCKER) build \
		--build-arg BINARY=$(CNI_COMPONENT) \
		-f $(DOCKERFILE) \
		-t $(CNI_IMG) .

##@ Local kind images

# Optional host builds for debugging. Cluster images use the release Dockerfile.

.PHONY: kind-build-daemon-binary
kind-build-daemon-binary: bpf-generate ## Build the Linux daemon binary for kind
	@mkdir -p $(KIND_BUILD_DIR)/daemon
	CGO_ENABLED=0 GOOS=$(KIND_GOOS) GOARCH=$(KIND_GOARCH) \
		$(GO) build -o $(KIND_BUILD_DIR)/daemon/daemon ./cmd/daemon

.PHONY: kind-build-orchestrator-binary
kind-build-orchestrator-binary: ## Build the Linux orchestrator binary for kind
	@mkdir -p $(KIND_BUILD_DIR)/orchestrator
	CGO_ENABLED=0 GOOS=$(KIND_GOOS) GOARCH=$(KIND_GOARCH) \
		$(GO) build -o $(KIND_BUILD_DIR)/orchestrator/orchestrator ./cmd/orchestrator

.PHONY: kind-build-cni-binary
kind-build-cni-binary: ## Build the Linux CNI binary for kind
	@mkdir -p $(KIND_BUILD_DIR)/cni
	CGO_ENABLED=0 GOOS=$(KIND_GOOS) GOARCH=$(KIND_GOARCH) \
		$(GO) build -o $(KIND_BUILD_DIR)/cni/cni ./cmd/cni

.PHONY: kind-build-daemon-image kind-build-orchestrator-image kind-build-cni-image
kind-build-daemon-image: build-daemon
kind-build-orchestrator-image: build-orchestrator
kind-build-cni-image: build-cni

.PHONY: kind-build-images
kind-build-images: kind-build-daemon-image kind-build-orchestrator-image kind-build-cni-image ## Build all images required by local MisoKube E2E


##@ Kubernetes deployment

.PHONY: install
install: install-production ## Install MisoKube using PRODUCTION_CONTEXT and pinned images

.PHONY: render-production
render-production: ## Render production manifests from the configured image digests and addresses
	@bash hack/install/production.sh render

.PHONY: install-production
install-production: ## Apply the configured production manifests to PRODUCTION_CONTEXT
	@bash hack/install/production.sh apply "$(PRODUCTION_CONTEXT)"

.PHONY: preflight-production
preflight-production: ## Check the cluster API and Pod CIDRs before installing
	@bash hack/install/preflight.sh "$(PRODUCTION_CONTEXT)" "$$MISOKUBE_POD_CIDR"

.PHONY: verify-production
verify-production: ## Exercise admission, DNS, Service and cross-worker Pod traffic
	@bash hack/install/verify-production.sh "$(PRODUCTION_CONTEXT)"

.PHONY: bootstrap-production
bootstrap-production: ## Apply the platform namespace, Tenant CRD, and default Tenant
	@bash hack/install/production.sh bootstrap "$(PRODUCTION_CONTEXT)"

.PHONY: package-helm
package-helm: ## Package the MisoKube chart under bin/helm
	@bash hack/install/package-chart.sh bin/helm

.PHONY: render-helm
render-helm: ## Render the chart offline using the production image and network settings
	@bash hack/install/production.sh render-helm

.PHONY: install-helm
install-helm: ## Preflight, bootstrap and install or upgrade MisoKube in PRODUCTION_CONTEXT
	@bash hack/install/production.sh install-helm "$(PRODUCTION_CONTEXT)"


##@ kind cluster

build_kind_node = $(DOCKER) build -f "$(KIND_NODE_DOCKERFILE)" -t "$(KIND_NODE_IMG)" "$(dir $(KIND_NODE_DOCKERFILE))"

.PHONY: kind-node-image
kind-node-image: ## Build the custom kind node image with networking/eBPF tools
	$(build_kind_node)

.PHONY: kind-cluster
kind-cluster: ## Create a local cluster with MISOKUBE_KUBE_PROXY_MODE=nftables (default), iptables or none
	@set -eu; \
	clusters=$$(kind get clusters); \
	if grep -Fxq -- "$(KIND_CLUSTER_NAME)" <<< "$$clusters"; then \
		echo "kind cluster $(KIND_CLUSTER_NAME) already exists, leaving it unchanged"; \
		exit 0; \
	fi; \
	profile="$(KIND_CONFIG)"; \
	if [[ -n "$${MISOKUBE_KUBE_PROXY_MODE:-}" ]]; then \
		profile=$$(mktemp); trap 'rm -f -- "$$profile"' EXIT; \
		python3 hack/e2e/kind-proxy-config.py "$(KIND_CONFIG)" > "$$profile"; \
	fi; \
	$(build_kind_node); \
	kind create cluster --name "$(KIND_CLUSTER_NAME)" --config "$$profile" $(KIND_IMAGE_FLAG)

.PHONY: kind-cluster-check
kind-cluster-check: ## Fail if the main MisoKube kind cluster does not exist
	@kind get clusters | grep -qx '$(KIND_CLUSTER_NAME)' || { \
		echo "kind cluster $(KIND_CLUSTER_NAME) does not exist"; \
		echo "run: make kind-cluster"; \
		exit 1; \
	}

KIND_REGISTRY_PORT ?= 5005

.PHONY: kind-release-registry
kind-release-registry: kind-cluster-check ## Attach the local Docker registry to the selected kind cluster
	@bash hack/e2e/kind-release-registry.sh "$(KIND_CLUSTER_NAME)" "$(KIND_REGISTRY_PORT)"

.PHONY: kind-cluster-delete
kind-cluster-delete: ## Delete the main MisoKube kind cluster
	kind delete cluster --name $(KIND_CLUSTER_NAME)

# Reject a bad override before either explicit recreation target deletes anything.
.PHONY: kind-validate-proxy-mode
kind-validate-proxy-mode:
	@if [[ -n "$${MISOKUBE_KUBE_PROXY_MODE:-}" ]]; then \
		python3 hack/e2e/kind-proxy-config.py "$(KIND_CONFIG)" >/dev/null; \
	fi

.PHONY: kind-cluster-reset
kind-cluster-reset: kind-validate-proxy-mode ## Recreate the main MisoKube kind cluster
	-$(MAKE) kind-cluster-delete
	$(MAKE) kind-cluster


##@ Load images into kind

.PHONY: kind-load-daemon-image
kind-load-daemon-image: kind-cluster-check kind-build-daemon-image ## Build and load daemon image into every kind node
	kind load docker-image $(DAEMON_IMG) --name $(KIND_CLUSTER_NAME)

.PHONY: kind-load-orchestrator-image
kind-load-orchestrator-image: kind-cluster-check kind-build-orchestrator-image ## Build and load orchestrator image into every kind node
	kind load docker-image $(ORCHESTRATOR_IMG) --name $(KIND_CLUSTER_NAME)

.PHONY: kind-load-cni-image
kind-load-cni-image: kind-cluster-check kind-build-cni-image ## Build and load CNI installer image into every kind node
	kind load docker-image $(CNI_IMG) --name $(KIND_CLUSTER_NAME)

.PHONY: kind-load-images
kind-load-images: kind-load-daemon-image kind-load-orchestrator-image kind-load-cni-image ## Build and load all local E2E images into every kind node


##@ Local kind deployment

.PHONY: kind-install-manifests
kind-install-manifests: manifests kind-cluster-check ## Install MisoKube CRDs, RBAC and admission policy into the kind cluster
	kubectl --context $(KIND_CONTEXT) apply -f $(CRD_DIR)
	kubectl --context $(KIND_CONTEXT) apply -f $(RBAC_DAEMON_DIR)
	kubectl --context $(KIND_CONTEXT) apply -f $(RBAC_ORCHESTRATOR_DIR)
	kubectl --context $(KIND_CONTEXT) apply -f $(ADMISSION_DIR)

.PHONY: kind-webhook-tls
kind-webhook-tls: kind-cluster-check ## Issue the disposable kind cluster webhook certificate
	bash hack/e2e/kind-webhook-tls.sh "$(KIND_CONTEXT)"

.PHONY: kind-apply
kind-apply: kind-validate-proxy-mode ## Apply daemon + orchestrator local E2E manifest
ifeq ($(MISOKUBE_KUBE_PROXY_MODE),none)
kind-apply: kind-cluster-check
	python3 hack/e2e/kind-runtime.py --preflight "$(KIND_CONTEXT)" "$(LOCAL_DEPLOYMENT)"
	$(MAKE) kind-install-manifests kind-webhook-tls
	@set -eu; runtime=$$(mktemp); trap 'rm -f -- "$$runtime"' EXIT; \
	python3 hack/e2e/kind-runtime.py "$(KIND_CONTEXT)" "$(LOCAL_DEPLOYMENT)" > "$$runtime"; \
	bash hack/e2e/kind-storage-api.sh "$(KIND_CONTEXT)"; \
	kubectl --context "$(KIND_CONTEXT)" apply -f "$$runtime"
else
kind-apply: kind-install-manifests kind-webhook-tls
	bash hack/e2e/kind-storage-api.sh "$(KIND_CONTEXT)"
	kubectl --context $(KIND_CONTEXT) apply -f $(LOCAL_DEPLOYMENT)
endif

.PHONY: kind-rollout
kind-rollout: kind-cluster-check ## Restart daemon/orchestrator so newly loaded local images are used
	kubectl --context $(KIND_CONTEXT) rollout restart daemonset/daemon
	kubectl --context $(KIND_CONTEXT) rollout restart deployment/orchestrator
	kubectl --context $(KIND_CONTEXT) rollout status daemonset/daemon --timeout=180s
	kubectl --context $(KIND_CONTEXT) rollout status deployment/orchestrator --timeout=180s

.PHONY: kind-deploy
kind-deploy: ## Build/load images and deploy daemon + orchestrator to the existing kind cluster
	$(MAKE) kind-load-images
	$(MAKE) kind-apply
	$(MAKE) kind-rollout

.PHONY: kind-e2e
kind-e2e: ## Create cluster if needed, build/load images, and deploy complete local MisoKube E2E
	$(MAKE) kind-cluster
	$(MAKE) kind-deploy
	bash hack/e2e/kind-metrics.sh "$(KIND_CONTEXT)"

.PHONY: kind-nftables-e2e kind-nftables-check
kind-nftables-e2e: | $(LOCALBIN) ## Create a fresh local lab with native nftables kube-proxy
	kind create cluster --name "$(KIND_NFTABLES_NAME)" --kubeconfig "$(NFTABLES_KUBECONFIG)" \
		--config config/cluster/kind_cluster_nftables.yaml
	$(MAKE) kind-deploy KIND_CLUSTER_NAME="$(KIND_NFTABLES_NAME)" KIND_CONTEXT="kind-$(KIND_NFTABLES_NAME)" \
		KUBECONFIG="$(NFTABLES_KUBECONFIG)"
	$(MAKE) kind-nftables-check
	KUBECONFIG="$(NFTABLES_KUBECONFIG)" bash hack/e2e/kind-metrics.sh "kind-$(KIND_NFTABLES_NAME)"

kind-nftables-check: ## Check the lab proxy mode, Service map and guard hook order on every node
	KUBECONFIG="$(NFTABLES_KUBECONFIG)" python3 hack/e2e/kind-nftables.py --name "$(KIND_NFTABLES_NAME)"

.PHONY: kind-e2e-fixtures
kind-e2e-fixtures: kind-cluster-check ## Deploy E2E tenants and Pods, then wait until they are ready
	kubectl --context $(KIND_CONTEXT) apply -f $(E2E_TENANT_A)
	kubectl --context $(KIND_CONTEXT) apply -f $(E2E_TENANT_B)
	kubectl --context $(KIND_CONTEXT) wait \
		--for=condition=Assigned tenant/tenant-a \
		--timeout=$(E2E_TIMEOUT)
	kubectl --context $(KIND_CONTEXT) wait \
		--for=condition=Assigned tenant/tenant-b \
		--timeout=$(E2E_TIMEOUT)
	kubectl --context $(KIND_CONTEXT) apply -f hack/e2e/fixtures/namespaces.yaml
	kubectl --context $(KIND_CONTEXT) apply -f $(E2E_PODS)
	kubectl --context $(KIND_CONTEXT) wait \
		--for=condition=Ready pod \
		-n misokube-tenant-a \
		-l misokube.com/test-group=tenant-a \
		--timeout=$(E2E_TIMEOUT)
	kubectl --context $(KIND_CONTEXT) wait \
		--for=condition=Ready pod \
		-n misokube-tenant-b \
		-l misokube.com/test-group=tenant-b \
		--timeout=$(E2E_TIMEOUT)

.PHONY: kind-connectivity-test
kind-connectivity-test: kind-cluster-check ## Run connectivity tests against the current E2E Pods
	KIND_CONTEXT=$(KIND_CONTEXT) bash $(E2E_TEST)

.PHONY: kind-service-policy-test
kind-service-policy-test: kind-cluster-check ## Test tenant-aware IPv4 Services and shared DNS
	python3 hack/e2e/service-policy.py --context $(KIND_CONTEXT)

.PHONY: kind-ebpf-egress-test
kind-ebpf-egress-test: kind-cluster-check ## Verify TCP and UDP Pod masquerading to an external Docker receiver
	python3 hack/e2e/kind-ebpf.py --name "$(KIND_CLUSTER_NAME)" --egress

.PHONY: kind-ebpf-quota-test
kind-ebpf-quota-test: kind-cluster-check ## Fill a small tenant quota in a disposable proxy-free kind lab and replace one agent
	@args=(); if [[ $${MISOKUBE_SERVICE_METRICS_PORT:-0} != 0 ]]; then \
		args+=(--metrics-port "$$MISOKUBE_SERVICE_METRICS_PORT"); fi; \
	python3 hack/e2e/kind-tenant-quota.py --context "kind-$(KIND_CLUSTER_NAME)" --restart-agent "$${args[@]}"

.PHONY: kind-ebpf-resilience-test
kind-ebpf-resilience-test: kind-cluster-check ## Pause one worker agent and remove its Service route during multi-tenant traffic in a disposable kind lab
	python3 hack/e2e/kind-agent-resilience.py --disposable "$(KIND_CLUSTER_NAME)"

.PHONY: kind-ebpf-service-test kind-ebpf-restart-test
kind-ebpf-restart-test: kind-cluster-check ## Roll NodeAgents in a disposable proxy-free kind lab and recheck existing Pods
kind-ebpf-service-test: kind-cluster-check ## Verify proxy-free host networking, tenant routing and backend selection
kind-ebpf-service-test kind-ebpf-restart-test:
	python3 hack/e2e/kind-ebpf.py --name "$(KIND_CLUSTER_NAME)"
	python3 hack/e2e/service-policy.py --context "kind-$(KIND_CLUSTER_NAME)" --ebpf \
		--namespace-prefix misokube-ebpf-e2e $(if $(filter kind-ebpf-restart-test,$@),--restart-agents)

.PHONY: kind-service-revocation-test
kind-service-revocation-test: kind-cluster-check ## Test immutable bindings and held replies after grant withdrawal
	python3 hack/e2e/service-policy.py --context $(KIND_CONTEXT) --reply-revocation

.PHONY: kind-service-vip-reuse-test
kind-service-vip-reuse-test: kind-cluster-check ## Test tenant and flow isolation when a Service ClusterIP is reused
	python3 hack/e2e/service-policy.py --context $(KIND_CONTEXT) --vip-reuse

.PHONY: kind-vcluster-service-test
kind-vcluster-service-test: kind-cluster-check ## Run the vCluster Service acceptance suite on two provisioned tenants
	PYTHONDONTWRITEBYTECODE=1 python3 hack/e2e/vcluster-service.py --context "$(KIND_CONTEXT)" \
		--blue-vcluster "$(BLUE_VCLUSTER)" --blue-kubeconfig "$(BLUE_KUBECONFIG)" \
		--red-vcluster "$(RED_VCLUSTER)" --red-kubeconfig "$(RED_KUBECONFIG)" $(VCLUSTER_TEST_FLAGS)

.PHONY: kind-vcluster-scale-test
kind-vcluster-scale-test: kind-cluster-check ## Run Service traffic and churn across three workers and multiple vClusters
	PYTHONDONTWRITEBYTECODE=1 python3 hack/e2e/vcluster-scale.py --context "$(KIND_CONTEXT)" $(VCLUSTER_SCALE_FLAGS)

.PHONY: kind-e2e-test
kind-e2e-test: kind-validate-proxy-mode ## Recreate kind, deploy MisoKube, and run the host-native connectivity suite
	-$(MAKE) kind-cluster-delete
	$(MAKE) kind-e2e
	$(MAKE) kind-e2e-fixtures
	$(MAKE) kind-connectivity-test

.PHONY: kind-redeploy
kind-redeploy: ## Rebuild local images, reload them into kind, and restart MisoKube
	$(MAKE) kind-deploy

.PHONY: kind-undeploy
kind-undeploy: kind-cluster-check ## Remove daemon + orchestrator local E2E runtime objects
	-kubectl --context $(KIND_CONTEXT) delete -f $(LOCAL_DEPLOYMENT)
	-kubectl --context $(KIND_CONTEXT) delete mutatingwebhookconfiguration $(WEBHOOK_CONFIGURATION)

.PHONY: kind-status
kind-status: kind-cluster-check ## Show local MisoKube E2E status
	kubectl --context $(KIND_CONTEXT) get nodes
	kubectl --context $(KIND_CONTEXT) get daemonset daemon
	kubectl --context $(KIND_CONTEXT) get deployment orchestrator
	kubectl --context $(KIND_CONTEXT) get service misokube-webhook
	kubectl --context $(KIND_CONTEXT) get mutatingwebhookconfiguration $(WEBHOOK_CONFIGURATION)
	kubectl --context $(KIND_CONTEXT) get pods -o wide

.PHONY: kind-logs-daemon
kind-logs-daemon: kind-cluster-check ## Show daemon logs from all kind nodes
	kubectl --context $(KIND_CONTEXT) logs -l app=daemon --prefix --tail=200

.PHONY: kind-logs-orchestrator
kind-logs-orchestrator: kind-cluster-check ## Show orchestrator logs
	kubectl --context $(KIND_CONTEXT) logs deployment/orchestrator --tail=200


##@ Local development

.PHONY: run-orchestrator
run-orchestrator: ## Run orchestrator outside the cluster
	$(GO) run ./cmd/orchestrator
