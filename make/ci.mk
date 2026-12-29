# Tool versions
TRIVY_VERSION      ?= 0.54.1
GOLANGCI_VERSION   ?= v1.61.0
GOSEC_VERSION      ?= latest
HADOLINT_VERSION   ?= latest
KUBELINTER_VERSION ?= v0.6.7

# Tool images
TRIVY_IMG      ?= aquasec/trivy:$(TRIVY_VERSION)
GOLANGCI_IMG   ?= golangci/golangci-lint:$(GOLANGCI_VERSION)
GOSEC_IMG      ?= securego/gosec:$(GOSEC_VERSION)
HADOLINT_IMG   ?= hadolint/hadolint:$(HADOLINT_VERSION)
KUBELINTER_IMG ?= docker.io/stackrox/kube-linter:$(KUBELINTER_VERSION)

# Caches (mounted into tool containers)
TRIVY_CACHE_DIR ?= $(HOME)/.cache/trivy
GOMODCACHE      ?= $(HOME)/go/pkg/mod
GOCACHE         ?= $(HOME)/.cache/go-build

.PHONY: tool-caches tools-pull
tool-caches:
	mkdir -p "$(TRIVY_CACHE_DIR)" "$(GOMODCACHE)" "$(GOCACHE)"

tools-pull:
	docker pull $(TRIVY_IMG)
	docker pull $(GOLANGCI_IMG)
	docker pull $(GOSEC_IMG)
	docker pull $(HADOLINT_IMG)
	docker pull $(KUBELINTER_IMG)

# Standard CI (native) targets
.PHONY: fmt fmt-check vet test race cover lint vuln sast sca ci verify-modules lint-scripts lint-bpf lint-dockerfiles
fmt:
	$(GO) fmt ./...
	cd tenant-api/tenant-api && $(GO) fmt ./...
fmt-check:
	@files=$$(gofmt -l cmd hack internal pkg tenant-api/tenant-api) || exit 1; \
	  if [[ -n $$files ]]; then printf '%s\n' "$$files"; exit 1; fi
verify-modules:
	$(GO) mod verify && $(GO) mod tidy -diff
	cd tenant-api/tenant-api && $(GO) mod verify && $(GO) mod tidy -diff
vet:
	$(GO) vet ./...
	cd tenant-api/tenant-api && $(GO) vet ./...
test:
	$(GO) test -count=1 ./...
	cd tenant-api/tenant-api && $(GO) test -count=1 ./...
race:
	$(GO) test -race -count=1 ./...
	cd tenant-api/tenant-api && $(GO) test -race -count=1 ./...
cover:; $(GO) test -coverprofile=coverage.out ./...
lint:
	# Kubernetes generators retain deprecated compatibility APIs. Vet and regenerate those separately.
	@set -eo pipefail; packages=$$($(GO) list ./... | grep -v '^github/misokube/pkg/generated/'); staticcheck $$packages
	cd tenant-api/tenant-api && staticcheck ./...
lint-scripts:
	actionlint
	@set -o pipefail; git ls-files -z '*.sh' | xargs -0 -n1 bash -n
	@set -o pipefail; git ls-files -z '*.sh' | xargs -0 shellcheck
	python3 -m compileall -q hack
	ruff check --no-cache hack
	@set -o pipefail; git ls-files -z '*.yaml' '*.yml' ':!charts/*/templates/*' | xargs -0 yamllint -d '{rules: {key-duplicates: enable, trailing-spaces: enable}}'
lint-bpf:
	clang -target bpfel -O2 -Wall -Werror -I pkg/ebpf/bpf -fsyntax-only pkg/ebpf/bpf/*.c
	clang -target bpfel -O2 -Wall -Werror -I pkg/ebpf/bpf -DMISOKUBE_SERVICE_REPLIES -fsyntax-only pkg/ebpf/bpf/*.c
	clang -target bpfel -O2 -Wall -Werror -I pkg/ebpf/bpf -DMISOKUBE_SERVICE_REPLIES -mcpu=v3 -DMISOKUBE_NATIVE -fsyntax-only pkg/ebpf/bpf/*.c
lint-dockerfiles:
	docker buildx build --check --build-arg BUILDKIT_DOCKERFILE_CHECK=error=true --build-arg BINARY=daemon .
	docker buildx build --check --build-arg BUILDKIT_DOCKERFILE_CHECK=error=true -f tenant-api/tenant-api/deploy/Dockerfile tenant-api/tenant-api
	docker buildx build --check --build-arg BUILDKIT_DOCKERFILE_CHECK=error=true hack/e2e/kind-node
vuln: ; govulncheck ./...
sast: ; gosec ./...
sca:  ; trivy fs --scanners vuln,secret,config --exit-code 1 --ignore-unfixed .
ci: fmt-check vet lint test vuln sast sca

# Dockerized alternatives (no local installs)
.PHONY: lint-docker sast-docker sca-fs-docker hadolint-docker kube-linter-docker
lint-docker: tool-caches
	docker run --rm -v "$$PWD":/work -w /work \
	  -v "$(GOMODCACHE)":/go/pkg/mod -v "$(GOCACHE)":/root/.cache/go-build \
	  $(GOLANGCI_IMG) golangci-lint run ./...

sast-docker:
	docker run --rm -v "$$PWD":/work -w /work $(GOSEC_IMG) ./...

sca-fs-docker: tool-caches
	docker run --rm -v "$$PWD":/project -w /project \
	  -v "$(TRIVY_CACHE_DIR)":/root/.cache/ \
	  $(TRIVY_IMG) fs --scanners vuln,secret,config --exit-code 1 --ignore-unfixed .

hadolint-docker:
	docker run --rm -i $(HADOLINT_IMG) < Dockerfile

kube-linter-docker:
	docker run --rm -v "$$PWD":/repo $(KUBELINTER_IMG) lint /repo/config

.PHONY: unit unit-scripts
unit: unit-scripts
	$(GO) test -race -count=1 -skip '^TestIntegration' ./...
	cd tenant-api/tenant-api && $(GO) test -race -count=1 -skip '^TestIntegration' ./...

unit-scripts:
	python3 -B -m unittest discover -s hack/install -p 'test_*.py'
	python3 -B -m unittest discover -s hack/e2e -p 'test_*.py'
	bash hack/ci/test-select-suite.sh
	bash hack/ci/test-artifacts.sh
