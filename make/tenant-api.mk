TENANT_API_IMG ?= localhost/misokube/tenant-api:dev
TENANT_API_DIR ?= tenant-api/tenant-api
TENANT_API_NAMESPACE ?= misokube-system

.PHONY: build-tenant-api
build-tenant-api: ## Build the Tenant API image
	$(DOCKER) build \
		-f $(TENANT_API_DIR)/deploy/Dockerfile \
		-t $(TENANT_API_IMG) \
		$(TENANT_API_DIR)

.PHONY: enroll-tenant
enroll-tenant: ## Register TENANT on the specified CONTEXT and grant namespace provisioning access
	@bash hack/install/enroll-tenant.sh "$(CONTEXT)" "$(TENANT_API_NAMESPACE)" "$(TENANT)"
