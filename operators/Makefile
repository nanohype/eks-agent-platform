SHELL := /bin/bash

VERSION ?= dev
IMG ?= ghcr.io/nanohype/eks-agent-platform/operator:$(VERSION)

CONTROLLER_GEN ?= go tool controller-gen
ENVTEST ?= go tool setup-envtest
CRD_REF_DOCS ?= go tool crd-ref-docs
ENVTEST_K8S_VERSION ?= 1.37

# The Envoy AI Gateway the ModelGateway reconciler renders for. The
# gatewaycontract suite installs its CRDs and those of the Envoy Gateway and
# Gateway API it runs on, which `make gateway-crds` reads from it rather than
# pinning them here.
AI_GATEWAY_VERSION ?= v1.3.0
GATEWAY_CRDS := test/gatewaycontract/testdata/crds

.PHONY: help
help:
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "\033[36m%-25s\033[0m %s\n", $$1, $$2}'

.PHONY: generate
generate: ## Run controller-gen for deepcopy + RBAC + CRDs
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./..."
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd paths="./..." \
	  output:crd:artifacts:config=config/crd/bases \
	  output:rbac:artifacts:config=config/rbac

.PHONY: manifests
manifests: generate crd-docs ## Copy generated CRDs into the Helm chart + regen markdown reference
	mkdir -p ../charts/operator/crds
	cp config/crd/bases/*.yaml ../charts/operator/crds/

.PHONY: crd-docs
crd-docs: generate ## Render docs/crd-reference/v1alpha1.md from the Go types
	mkdir -p ../docs/crd-reference
	$(CRD_REF_DOCS) \
	  --source-path=./api \
	  --config=hack/crd-ref-docs.yaml \
	  --renderer=markdown \
	  --output-path=../docs/crd-reference/v1alpha1.md

.PHONY: fmt
fmt: ## go fmt
	go fmt ./...

.PHONY: vet
vet: ## go vet
	go vet ./...

.PHONY: test
# -count=1 because several tests read files this module does not declare as
# inputs — the eval WorkflowTemplate and the generated CRDs, both outside the
# package. Go's test cache keys on the package's own sources, so a cached PASS
# survives an edit to the artifact under test, and the run reports success over
# a chart it never read.
test: generate fmt vet ## Unit + conformance tests with envtest (merged coverage profile)
	@KUBEBUILDER_ASSETS="$$($(ENVTEST) use $(ENVTEST_K8S_VERSION) -p path)" \
	  go test ./... -count=1 -coverpkg=./internal/... -coverprofile=cover.out
	@go tool cover -func=cover.out | tail -1

.PHONY: coverage-check
coverage-check: test ## Enforce per-package + security-critical coverage floors
	go run ./hack/coverage-check cover.out

.PHONY: gateway-crds
# The Envoy Gateway is the release Envoy AI Gateway's go.mod requires, and the
# Gateway API is the release that Envoy Gateway's chart installs, which its
# bundle-version annotation names. Gateway API's standard channel is taken:
# every channel serves its fields.
#
# Each file is copied unchanged out of its module, which the go command checks
# against the checksum database as it downloads. The target refuses a directory
# holding any file it does not copy, since envtest would install that file too.
# CI runs it and fails on any difference, so a vendored CRD cannot be edited, or
# shadowed by another, to let a rendered field through.
gateway-crds: ## Copy the data-plane CRDs the gatewaycontract suite installs out of their modules
	@set -euo pipefail; mods="$$(go env GOMODCACHE)"; \
	  go mod download github.com/envoyproxy/ai-gateway@$(AI_GATEWAY_VERSION); \
	  aig="$$mods/github.com/envoyproxy/ai-gateway@$(AI_GATEWAY_VERSION)"; \
	  eg_version="$$(awk '$$1 == "github.com/envoyproxy/gateway" { print $$2; exit }' "$$aig/go.mod")"; \
	  [ -n "$$eg_version" ] || { echo "Envoy AI Gateway $(AI_GATEWAY_VERSION)'s go.mod requires no Envoy Gateway" >&2; exit 1; }; \
	  go mod download "github.com/envoyproxy/gateway@$$eg_version"; \
	  eg="$$mods/github.com/envoyproxy/gateway@$$eg_version"; \
	  gapi_version="$$(sed -n 's/^ *gateway.networking.k8s.io\/bundle-version: *//p' "$$eg/charts/gateway-helm/charts/crds/crds/gatewayapi-crds.yaml" | sort -u)"; \
	  case "$$gapi_version" in v[0-9]*) ;; *) echo "Envoy Gateway $$eg_version's chart names no single Gateway API release: '$$gapi_version'" >&2; exit 1;; esac; \
	  go mod download "sigs.k8s.io/gateway-api@$$gapi_version"; \
	  gapi="$$mods/sigs.k8s.io/gateway-api@$$gapi_version"; \
	  echo "Envoy AI Gateway $(AI_GATEWAY_VERSION), Envoy Gateway $$eg_version, Gateway API $$gapi_version"; \
	  crds=( "$$aig"/manifests/charts/ai-gateway-crds-helm/templates/aigateway.envoyproxy.io_{aigatewayroutes,aiservicebackends,backendsecuritypolicies}.yaml \
	         "$$eg"/charts/gateway-helm/charts/crds/crds/generated/gateway.envoyproxy.io_{envoyproxies,clienttrafficpolicies,backends,backendtrafficpolicies}.yaml \
	         "$$gapi"/config/crd/standard/gateway.networking.k8s.io_{gateways,backendtlspolicies}.yaml ); \
	  mkdir -p $(GATEWAY_CRDS); \
	  shopt -s nullglob dotglob; \
	  for f in $(GATEWAY_CRDS)/*; do \
	    known=; for c in "$${crds[@]}"; do [ "$${c##*/}" = "$${f##*/}" ] && known=1; done; \
	    [ -n "$$known" ] || { echo "$$f is not a CRD this target copies: take it out, or copy it here" >&2; exit 1; }; \
	  done; \
	  cp "$${crds[@]}" $(GATEWAY_CRDS)/; \
	  chmod 0644 $(GATEWAY_CRDS)/*.yaml

.PHONY: test-conformance
test-conformance: generate ## Just the conformance suite (no race detector, fast feedback)
	@KUBEBUILDER_ASSETS="$$($(ENVTEST) use $(ENVTEST_K8S_VERSION) -p path)" go test ./test/conformance/... -count=1 -v

.PHONY: build
build: generate fmt vet ## Build binary
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.buildVersion=$(VERSION)" \
	  -o bin/manager ./cmd

.PHONY: build-agentctl
build-agentctl: generate fmt vet ## Build agentctl CLI
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.buildVersion=$(VERSION)" \
	  -o bin/agentctl ./cmd/agentctl

.PHONY: run
run: generate fmt vet ## Run locally against current kubecontext
	go run ./cmd --leader-elect=false

.PHONY: docker-build
docker-build: ## Build image
	docker build -t $(IMG) --build-arg VERSION=$(VERSION) .

.PHONY: docker-push
docker-push: ## Push image
	docker push $(IMG)

.PHONY: lint
lint: ## golangci-lint
	golangci-lint run ./...

.PHONY: clean
clean:
	rm -rf bin/ cover.out config/crd/bases/*.yaml config/rbac/role.yaml
