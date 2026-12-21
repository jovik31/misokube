# Include shared make fragments.
include $(wildcard make/*.mk)

.DEFAULT_GOAL := help

## -----------------------------------------------------------------------------
## Local MIsoKube / kind configuration
## -----------------------------------------------------------------------------

KIND_CLUSTER_NAME ?= misokube-cluster
KIND_CONTEXT      ?= kind-$(KIND_CLUSTER_NAME)
KIND_CONFIG       ?= config/cluster/kind_cluster_deployment.yaml

KIND_NODE_IMG        ?= kind-node-nettool:v1.33.1
KIND_NODE_DOCKERFILE ?= Dockerfile.kindnode

# Local runtime image tags. These must match config/cluster/local_daemon.yaml.
DAEMON_COMPONENT       ?= daemon
DAEMON_VERSION         ?= v0.1.0
DAEMON_IMG             ?= joaoribeiro0406/misokube-daemon:rename-v1

ORCHESTRATOR_COMPONENT ?= orchestrator
ORCHESTRATOR_VERSION   ?= v0.1.0
ORCHESTRATOR_IMG       ?= joaoribeiro0406/misokube-orchestrator:rename-v1

CNI_COMPONENT          ?= cni
CNI_VERSION            ?= dev
CNI_IMG                ?= joaoribeiro0406/misokube-cni:rename-v1

# Local kind binaries and temporary runtime image contexts.
KIND_BUILD_DIR ?= $(LOCALBIN)/kind
KIND_GOOS      ?= linux
KIND_GOARCH    ?= amd64

RBAC_ORCHESTRATOR_DIR ?= config/rbac/orchestrator
RBAC_DAEMON_DIR       ?= config/rbac/daemon
CRD_DIR               ?= config/crd/bases
ADMISSION_DIR         ?= config/admission

LOCAL_DEPLOYMENT      ?= config/cluster/local_daemon.yaml
WEBHOOK_CONFIGURATION ?= misokube-pod-admission
KUBECTL               ?= kubectl

# Local E2E fixtures and test runner.
E2E_TENANT_A ?= config/examples/tenants/1.yaml
E2E_TENANT_B ?= config/examples/tenants/2.yaml
E2E_PODS     ?= config/cluster/pod_examples/total.yaml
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
			match($$0, /## (.*)/, m); \
			desc = m[1]; \
			printf "  %-30s %s\n", target, desc; \
		} \
	' $(MAKEFILE_LIST)


##@ eBPF

.PHONY: bpf-generate
bpf-generate: ## Generate Go bindings for TC eBPF programs
	$(GO) generate ./pkg/ebpf/loader


##@ Standard Docker builds

# These retain the repository's normal Dockerfile-based build path.
# The kind-specific build targets below are intentionally separate.

DOCKERFILE ?= Dockerfile

.PHONY: build-orchestrator
build-orchestrator: ## Build orchestrator with the repository Dockerfile
	$(DOCKER) build \
		--build-arg BINARY=$(ORCHESTRATOR_COMPONENT) \
		-f $(DOCKERFILE) \
		-t $(ORCHESTRATOR_IMG) .

.PHONY: build-daemon
build-daemon: bpf-generate ## Build daemon with the repository Dockerfile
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

# The current cmd/daemon and cmd/orchestrator are multi-file packages.
# These local-kind targets therefore compile the whole package directly and
# package the resulting Linux binaries into small runtime images. They do not
# depend on the repository Dockerfile's single-main.go build command.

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

.PHONY: kind-build-daemon-image
kind-build-daemon-image: kind-build-daemon-binary ## Build the local daemon runtime image
	@printf '%s\n' \
		'FROM alpine:latest' \
		'RUN apk add --no-cache ca-certificates iptables nftables' \
		'COPY daemon /daemon' \
		'ENTRYPOINT ["/daemon"]' \
		> $(KIND_BUILD_DIR)/daemon/Dockerfile
	$(DOCKER) build \
		-f $(KIND_BUILD_DIR)/daemon/Dockerfile \
		-t $(DAEMON_IMG) \
		$(KIND_BUILD_DIR)/daemon

.PHONY: kind-build-orchestrator-image
kind-build-orchestrator-image: kind-build-orchestrator-binary ## Build the local orchestrator runtime image
	@printf '%s\n' \
		'FROM alpine:latest' \
		'RUN apk add --no-cache ca-certificates' \
		'COPY orchestrator /orchestrator' \
		'ENTRYPOINT ["/orchestrator"]' \
		> $(KIND_BUILD_DIR)/orchestrator/Dockerfile
	$(DOCKER) build \
		-f $(KIND_BUILD_DIR)/orchestrator/Dockerfile \
		-t $(ORCHESTRATOR_IMG) \
		$(KIND_BUILD_DIR)/orchestrator

.PHONY: kind-build-cni-image
kind-build-cni-image: kind-build-cni-binary ## Build the local CNI installer image
	@printf '%s\n' \
		'FROM alpine:latest' \
		'COPY cni /cni' \
		> $(KIND_BUILD_DIR)/cni/Dockerfile
	$(DOCKER) build \
		-f $(KIND_BUILD_DIR)/cni/Dockerfile \
		-t $(CNI_IMG) \
		$(KIND_BUILD_DIR)/cni

.PHONY: kind-build-images
kind-build-images: kind-build-daemon-image kind-build-orchestrator-image kind-build-cni-image ## Build all images required by local MIsoKube E2E


##@ Kubernetes deployment

.PHONY: install
install: manifests ## Generate and install MIsoKube CRDs, RBAC, daemon, and orchestrator in the current cluster
	$(KUBECTL) apply -f $(CRD_DIR)
	$(KUBECTL) apply -f $(RBAC_DAEMON_DIR)
	$(KUBECTL) apply -f $(RBAC_ORCHESTRATOR_DIR)
	$(KUBECTL) apply -f $(ADMISSION_DIR)
	$(KUBECTL) apply -f $(LOCAL_DEPLOYMENT)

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
package-helm: ## Package the MIsoKube chart under bin/helm
	@bash hack/install/package-chart.sh bin/helm


##@ kind cluster

.PHONY: kind-node-image
kind-node-image: ## Build the custom kind node image with networking/eBPF tools
	$(DOCKER) build \
		-f $(KIND_NODE_DOCKERFILE) \
		-t $(KIND_NODE_IMG) .

.PHONY: kind-cluster
kind-cluster: kind-node-image ## Create the main MIsoKube kind cluster if it does not already exist
	@if kind get clusters | grep -qx '$(KIND_CLUSTER_NAME)'; then \
		echo "kind cluster $(KIND_CLUSTER_NAME) already exists"; \
	else \
		kind create cluster \
			--name $(KIND_CLUSTER_NAME) \
			--config $(KIND_CONFIG); \
	fi

.PHONY: kind-cluster-check
kind-cluster-check: ## Fail if the main MIsoKube kind cluster does not exist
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
kind-cluster-delete: ## Delete the main MIsoKube kind cluster
	kind delete cluster --name $(KIND_CLUSTER_NAME)

.PHONY: kind-cluster-reset
kind-cluster-reset: ## Recreate the main MIsoKube kind cluster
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
kind-install-manifests: manifests kind-cluster-check ## Install MIsoKube CRDs, RBAC and admission policy into the kind cluster
	kubectl --context $(KIND_CONTEXT) apply -f $(CRD_DIR)
	kubectl --context $(KIND_CONTEXT) apply -f $(RBAC_DAEMON_DIR)
	kubectl --context $(KIND_CONTEXT) apply -f $(RBAC_ORCHESTRATOR_DIR)
	kubectl --context $(KIND_CONTEXT) apply -f $(ADMISSION_DIR)

.PHONY: kind-webhook-tls
kind-webhook-tls: kind-cluster-check ## Issue the disposable kind cluster webhook certificate
	bash hack/e2e/kind-webhook-tls.sh "$(KIND_CONTEXT)"

.PHONY: kind-apply
kind-apply: kind-install-manifests kind-webhook-tls ## Apply daemon + orchestrator local E2E manifest
	bash hack/e2e/kind-storage-api.sh "$(KIND_CONTEXT)"
	kubectl --context $(KIND_CONTEXT) apply -f $(LOCAL_DEPLOYMENT)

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
kind-e2e: ## Create cluster if needed, build/load images, and deploy complete local MIsoKube E2E
	$(MAKE) kind-cluster
	$(MAKE) kind-deploy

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
	kubectl --context $(KIND_CONTEXT) apply -f config/cluster/pod_examples/namespaces.yaml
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

.PHONY: kind-service-revocation-test
kind-service-revocation-test: kind-cluster-check ## Verify an active tenant Namespace binding cannot be changed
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
kind-e2e-test: ## Recreate kind, deploy MIsoKube, and run the legacy connectivity suite
	-$(MAKE) kind-cluster-delete
	$(MAKE) kind-e2e
	$(MAKE) kind-e2e-fixtures
	$(MAKE) kind-connectivity-test

.PHONY: kind-redeploy
kind-redeploy: ## Rebuild local images, reload them into kind, and restart MIsoKube
	$(MAKE) kind-deploy

.PHONY: kind-undeploy
kind-undeploy: kind-cluster-check ## Remove daemon + orchestrator local E2E runtime objects
	-kubectl --context $(KIND_CONTEXT) delete -f $(LOCAL_DEPLOYMENT)
	-kubectl --context $(KIND_CONTEXT) delete mutatingwebhookconfiguration $(WEBHOOK_CONFIGURATION)

.PHONY: kind-status
kind-status: kind-cluster-check ## Show local MIsoKube E2E status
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


##@ eBPF testing

.PHONY: ebpf-cluster
ebpf-cluster: ## Create the separate eBPF test kind cluster
	$(MAKE) -C eBPF_test cluster

.PHONY: ebpf-cluster-delete
ebpf-cluster-delete: ## Delete the separate eBPF test kind cluster
	$(MAKE) -C eBPF_test cluster-delete

.PHONY: ebpf-deploy
ebpf-deploy: ## Build and deploy the eBPF firewall to the test cluster
	$(MAKE) -C eBPF_test deploy

.PHONY: ebpf-clean
ebpf-clean: ## Clean the eBPF test environment
	$(MAKE) -C eBPF_test nuke
