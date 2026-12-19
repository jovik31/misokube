TENANT_API_IMG ?= tenant-api:ebpf-refactor-v2
TENANT_API_DIR ?= tenant-api/tenant-api
TENANT_API_NAMESPACE ?= default

.PHONY: build-tenant-api
build-tenant-api: ## Build the refactored tenant API image
	docker build --network=host \
		-f $(TENANT_API_DIR)/deploy/Dockerfile \
		-t $(TENANT_API_IMG) \
		$(TENANT_API_DIR)

.PHONY: load-tenant-api-image
load-tenant-api-image: ## Import the tenant API image into the master node's containerd
	docker save $(TENANT_API_IMG) | ctr -n k8s.io images import -

.PHONY: deploy-tenant-api
deploy-tenant-api: ## Deploy the tenant API (create tenant-api-auth first)
	@test -n "$${VCLUSTER_EXTERNAL_HOST:-}" || { echo 'Set VCLUSTER_EXTERNAL_HOST' >&2; exit 2; }
	kubectl get secret tenant-api-auth -n default >/dev/null
	kubectl get secret tenant-api-tls -n default >/dev/null
	kubectl create configmap tenant-api-endpoints -n default --dry-run=client -o yaml \
		--from-literal=VCLUSTER_EXTERNAL_HOST="$$VCLUSTER_EXTERNAL_HOST" \
		--from-literal=VCLUSTER_HOST_API_IP="$${VCLUSTER_HOST_API_IP:-}" | kubectl apply -f -
	kubectl apply -f $(TENANT_API_DIR)/deploy/default-tenant.yaml
	kubectl apply -f $(TENANT_API_DIR)/deploy/rbac.yaml
	kubectl apply -f $(TENANT_API_DIR)/deploy/service.yaml
	kubectl apply -f $(TENANT_API_DIR)/deploy/deployment.yaml

.PHONY: install-tenant-api
install-tenant-api: build-tenant-api load-tenant-api-image deploy-tenant-api ## Build, load and deploy the tenant API

.PHONY: enroll-tenant
enroll-tenant: ## Register TENANT on the specified CONTEXT and grant namespace provisioning access
	@bash hack/install/enroll-tenant.sh "$(CONTEXT)" "$(TENANT_API_NAMESPACE)" "$(TENANT)"
