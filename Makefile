# Run `make help` to see every target.

IMAGE     ?= ghcr.io/hayone1/contabo-cloud-controller-manager
VERSION   ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT    ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
LDFLAGS   := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT)
CHARTS    := charts/contabo-cloud-controller-manager charts/contabo-cluster-autoscaler

.DEFAULT_GOAL := help

.PHONY: help
help: ## Show this help.
	@awk 'BEGIN {FS = ":.*##"} /^[a-zA-Z0-9_.-]+:.*##/ {printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

.PHONY: build
build: ## Build the binaries into ./bin.
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/ ./cmd/...

.PHONY: test
test: ## Run the unit tests with the race detector (no network, no Contabo account).
	go test -race -count=1 ./...

.PHONY: lint
lint: ## Run gofmt, go vet and golangci-lint.
	test -z "$$(gofmt -s -l . | tee /dev/stderr)"
	go vet ./...
	golangci-lint run ./...

.PHONY: fmt
fmt: ## Format the code.
	gofmt -s -w .

.PHONY: chart-lint
chart-lint: ## Lint the Helm charts and check the rendered manifests with kubeconform.
	set -e; for chart in $(CHARTS); do \
	  for values in default full; do \
	    helm lint --strict $$chart -f $$chart/ci/$$values-values.yaml; \
	    helm template test $$chart -f $$chart/ci/$$values-values.yaml | \
	      go run github.com/yannh/kubeconform/cmd/kubeconform@v0.7.0 -strict -summary -skip CustomResourceDefinition; \
	  done; \
	done

.PHONY: image
image: ## Build the container image for the local platform.
	docker build --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t $(IMAGE):$(VERSION) .
