# pgtenant-operator
#
#   make demo        one command: kind cluster, PostgreSQL, operator, drift repair, rotation
#   make test        the checks CI runs on every push, except the kind suite
#   make test-e2e    the kind end-to-end suite (CI runs it as a second job)
#   make demo-clean  delete the kind cluster
#
# Written for GNU Make 3.81 (the one macOS ships).

IMG ?= pgtenant-operator:dev
KIND_CLUSTER ?= pgtenant
OPERATOR_NAMESPACE ?= pgtenant-system
POSTGRES_IMAGE ?= postgres:18-alpine
PLATFORMS ?= linux/arm64,linux/amd64
CHART := charts/pgtenant-operator
POSTGRES_CHART := hack/charts/postgres
# Year of the licence header in generated files. Fixed, so that regenerating
# them later does not produce a diff.
YEAR ?= 2026

CONTAINER_TOOL ?= docker
KUBECTL ?= kubectl
KIND ?= kind
HELM ?= helm

SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

##@ General

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate CRDs, the ClusterRole and the webhook configuration.
	"$(CONTROLLER_GEN)" rbac:roleName=manager-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen ## Generate DeepCopy methods.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt",year=$(YEAR) paths="./..."

.PHONY: chart-sync
chart-sync: manifests ## Copy the generated CRDs, RBAC rules and dashboard into the Helm chart.
	cp config/crd/bases/*.yaml $(CHART)/crds/
	sed -n '/^rules:/,$$p' config/rbac/role.yaml > $(CHART)/files/manager-rules.yaml
	cp config/grafana/pgtenant-operator.json $(CHART)/files/grafana-dashboard.json

.PHONY: fmt
fmt: ## Run go fmt.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet, including the e2e package.
	go vet -tags=e2e ./...

.PHONY: lint
lint: golangci-lint ## Run golangci-lint.
	"$(GOLANGCI_LINT)" run --build-tags=e2e

.PHONY: helm-lint
helm-lint: ## Lint both charts and render the operator chart with every option on.
	$(HELM) lint --strict $(CHART)
	$(HELM) lint --strict $(POSTGRES_CHART) --set adminPassword=lint
	$(HELM) template pgtenant-operator $(CHART) --namespace $(OPERATOR_NAMESPACE) \
		--set metrics.serviceMonitor.enabled=true --set grafanaDashboard.enabled=true > /dev/null

.PHONY: verify-generated
verify-generated: manifests generate chart-sync ## Fail if generated files are not committed.
	@git diff --exit-code -- api config $(CHART) || { echo "generated files are out of date: run 'make chart-sync generate' and commit"; exit 1; }

##@ Tests

.PHONY: test
test: manifests generate chart-sync fmt vet lint helm-lint test-unit ## Everything CI checks, except the kind suite.

.PHONY: test-unit
test-unit: setup-envtest ## Unit and envtest suites. Starts PostgreSQL in a container: Docker must be running.
	KUBEBUILDER_ASSETS="$$("$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" \
		go test ./... -timeout 20m -coverprofile cover.out

.PHONY: test-e2e
test-e2e: kind-up kind-load ## End-to-end suite on the kind cluster (kept afterwards; see demo-clean).
	KIND_CLUSTER=$(KIND_CLUSTER) IMG=$(IMG) go test -tags=e2e ./test/e2e/ -v -ginkgo.v -timeout 30m

.PHONY: ci
ci: test test-e2e ## Both CI jobs, locally.

##@ Demo

.PHONY: demo
demo: kind-up kind-load ## One command: PostgreSQL + operator on kind, drift repair, rotation with a connected client.
	KIND_CLUSTER=$(KIND_CLUSTER) IMG=$(IMG) OPERATOR_NAMESPACE=$(OPERATOR_NAMESPACE) hack/demo.sh

.PHONY: demo-clean
demo-clean: ## Delete the kind cluster.
	$(KIND) delete cluster --name $(KIND_CLUSTER)

.PHONY: kind-up
kind-up: ## Create the single-node kind cluster if it does not exist.
	@if $(KIND) get clusters 2>/dev/null | grep -qx "$(KIND_CLUSTER)"; then \
		echo "kind cluster '$(KIND_CLUSTER)' already exists"; \
	else \
		$(KIND) create cluster --name $(KIND_CLUSTER) --wait 180s; \
	fi

.PHONY: kind-load
kind-load: docker-build ## Load the operator and PostgreSQL images into the kind cluster.
	@$(CONTAINER_TOOL) image inspect $(POSTGRES_IMAGE) > /dev/null 2>&1 || $(CONTAINER_TOOL) pull $(POSTGRES_IMAGE)
	hack/kind-load.sh $(KIND_CLUSTER) $(IMG) $(POSTGRES_IMAGE)

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build the manager binary.
	go build -o bin/manager ./cmd

.PHONY: run
run: manifests generate ## Run the manager on the host against the current kubeconfig, without webhooks.
	go run ./cmd --enable-webhooks=false

.PHONY: docker-build
docker-build: ## Build the image for the local architecture.
	$(CONTAINER_TOOL) build -t $(IMG) .

# Multi-arch build. Without PUSH=true the result is written to an OCI archive,
# which needs no registry; with PUSH=true it is pushed to IMG.
BUILDX_BUILDER ?= pgtenant-operator-builder
ifeq ($(PUSH),true)
BUILDX_OUTPUT := --push
else
BUILDX_OUTPUT := --output type=oci,dest=dist/pgtenant-operator-multiarch.tar
endif

.PHONY: docker-buildx
docker-buildx: ## Build the multi-arch image (PLATFORMS). PUSH=true pushes it to IMG.
	mkdir -p dist
	$(CONTAINER_TOOL) buildx inspect $(BUILDX_BUILDER) > /dev/null 2>&1 || \
		$(CONTAINER_TOOL) buildx create --name $(BUILDX_BUILDER) --driver docker-container
	$(CONTAINER_TOOL) buildx build --builder $(BUILDX_BUILDER) --platform=$(PLATFORMS) --tag $(IMG) $(BUILDX_OUTPUT) .

##@ Dependencies

LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p "$(LOCALBIN)"

CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
# golangci-lint from the PATH is used when present; otherwise it is built into ./bin.
GOLANGCI_LINT ?= $(shell command -v golangci-lint 2>/dev/null || echo $(LOCALBIN)/golangci-lint)

CONTROLLER_TOOLS_VERSION ?= v0.22.0
GOLANGCI_LINT_VERSION ?= v2.16.0
# setup-envtest follows the controller-runtime version of go.mod, and the
# envtest binaries follow the Kubernetes minor version of k8s.io/api.
ENVTEST_VERSION ?= $(call gomodver,sigs.k8s.io/controller-runtime)
ENVTEST_K8S_VERSION ?= $(shell printf '%s\n' '$(call gomodver,k8s.io/api)' | sed -E 's/^v?[0-9]+\.([0-9]+).*/1.\1/')

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Install controller-gen into ./bin.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: envtest
envtest: $(ENVTEST) ## Install setup-envtest into ./bin.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: setup-envtest
setup-envtest: envtest ## Download the kube-apiserver and etcd binaries envtest needs.
	@"$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path > /dev/null

.PHONY: golangci-lint
golangci-lint: ## Make sure golangci-lint is available.
	@[ -x "$(GOLANGCI_LINT)" ] || { \
		echo "golangci-lint not found on PATH: building $(GOLANGCI_LINT_VERSION) into $(LOCALBIN)"; \
		mkdir -p "$(LOCALBIN)"; \
		GOBIN="$(LOCALBIN)" go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION); \
	}

# go-install-tool installs a Go tool under a versioned name and links it.
# $1 - target path, $2 - package, $3 - version
define go-install-tool
@[ -f "$(1)-$(3)" ] && [ "$$(readlink -- "$(1)" 2>/dev/null)" = "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f "$(1)" ;\
GOBIN="$(LOCALBIN)" go install $${package} ;\
mv "$(LOCALBIN)/$$(basename "$(1)")" "$(1)-$(3)" ;\
} ;\
ln -sf "$$(realpath "$(1)-$(3)")" "$(1)"
endef

define gomodver
$(shell go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' $(1) 2>/dev/null)
endef
