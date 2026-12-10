# Version information
include Makefile.version

include Makefile.license

GOPROXY ?=

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

# Build Args
TARGETOS ?= $(shell go env GOOS)
TARGETARCH ?= $(shell go env GOARCH)
GO_BUILD_OPTS ?= CGO_ENABLED=0 GOOS=$(TARGETOS) GOARCH=$(TARGETARCH) GOPROXY=$(GOPROXY)
GO_LDFLAGS ?= $(VERSION_LDFLAGS)
GO_GCFLAGS ?=

# PKGs to test
PKGS = $$(go list ./... | grep -v "/test*" | grep -v ".*/mocks")

# Coverage
COVER_MODE = atomic
COVER_PROFILE = cover.out
LCOV_PATH = lcov.info

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

## Location for build binaries
BUILDDIR ?= $(shell pwd)/build
$(BUILDDIR):
	mkdir -p $(BUILDDIR)

##@ Binary Dependencies download
MOCKERY ?= $(LOCALBIN)/mockery
MOCKERY_VERSION ?= v2.53.3
.PHONY: mockery
mockery: $(MOCKERY) ## Download mockery locally if necessary.
$(MOCKERY): | $(LOCALBIN)
	GOBIN=$(LOCALBIN) go install github.com/vektra/mockery/v2@$(MOCKERY_VERSION)

GO_MOD_VERSION := $(shell grep '^go ' go.mod | awk '{print $$2}')
GOLANGCI_LINT_VERSION ?= v2.15.0
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint-$(GOLANGCI_LINT_VERSION)-go$(GO_MOD_VERSION)
.PHONY: golangci-lint ## Build golangci-lint locally if necessary.
golangci-lint: $(GOLANGCI_LINT)
# GOTOOLCHAIN is set explicitly so the linter is always built with the Go version declared in go.mod,
# otherwise it refuses to lint modules targeting a newer Go version than it was built with.
$(GOLANGCI_LINT): | $(LOCALBIN)
	@echo "Installing golangci-lint $(GOLANGCI_LINT_VERSION) to $(LOCALBIN)"
	GOBIN=$(LOCALBIN) GOTOOLCHAIN=go$(GO_MOD_VERSION) go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
	mv $(LOCALBIN)/golangci-lint $(GOLANGCI_LINT)

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk command is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

.PHONY: all
all: build

.PHONY: clean
clean: ## clean files
	rm -rf $(LOCALBIN)
	rm -rf $(BUILDDIR)

##@ Development

.PHONY: test
test: lint unit-test

.PHONY: unit-test
unit-test: ## Run unit tests.
	go test -cover -covermode=$(COVER_MODE) -coverprofile=$(COVER_PROFILE) $(PKGS)


.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter & yamllint
	$(GOLANGCI_LINT) run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	$(GOLANGCI_LINT) run --fix

.PHONY: generate-mocks
generate-mocks: mockery ## generate mock objects
	PATH="$(LOCALBIN):$(PATH)" mockery

##@ Build

.PHONY: build
build: $(BUILDDIR) ## Build manager binary.
	$(GO_BUILD_OPTS) go build -ldflags $(GO_LDFLAGS) -gcflags="$(GO_GCFLAGS)" -o $(BUILDDIR)/entrypoint cmd/main.go

.PHONY: check-go-modules
check-go-modules: generate-go-modules
	git diff --quiet --exit-code HEAD go.sum ||(echo "go.sum is out of date. Please commit after running 'make generate-go-modules' command"; exit 1;)

.PHONY: generate-go-modules
generate-go-modules:
	go mod tidy
