# Image URL to use all building/pushing image targets
IMG ?= controller:latest
# YEAR defines the year value used for substituting the YEAR placeholder in the boilerplate header.
YEAR ?= $(shell date +%Y)

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# CONTAINER_TOOL defines the container tool to be used for building images.
# Be aware that the target commands are only tested with Docker which is
# scaffolded by default. However, you might want to replace it to use other
# tools. (i.e. podman)
CONTAINER_TOOL ?= docker

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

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

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	"$(CONTROLLER_GEN)" rbac:roleName=manager-role crd webhook paths="./api/...;./internal/...;./cmd/..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt",year=$(YEAR) paths="./api/...;./internal/...;./cmd/..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet setup-envtest ## Run tests.
	KUBEBUILDER_ASSETS="$(shell "$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" go test $$(go list ./... | grep -v /e2e) -coverprofile cover.out

.PHONY: test-sipbench
test-sipbench: ## Vet and test sipbench (its own Go module), including the conformance record's checks.
	cd sipbench && go vet ./... && go test ./...

.PHONY: check-tidy
check-tidy: ## Fail if go.mod or go.sum of either module needs go mod tidy.
	go mod tidy -diff
	cd sipbench && go mod tidy -diff

# TODO(user): To use a different vendor for e2e tests, modify the setup under 'tests/e2e'.
# The default setup assumes Kind is pre-installed and builds/loads the Manager Docker image locally.
# kubectl kuberc is disabled by default for test isolation; enable with:
# - KUBECTL_KUBERC=true
# CertManager is installed by default; skip with:
# - CERT_MANAGER_INSTALL_SKIP=true
KIND_CLUSTER ?= freeswitch-operator-test-e2e

.PHONY: setup-test-e2e
setup-test-e2e: ## Set up a Kind cluster for e2e tests if it does not exist
	@command -v $(KIND) >/dev/null 2>&1 || { \
		echo "Kind is not installed. Please install Kind manually."; \
		exit 1; \
	}
	@case "$$($(KIND) get clusters)" in \
		*"$(KIND_CLUSTER)"*) \
			echo "Kind cluster '$(KIND_CLUSTER)' already exists. Skipping creation." ;; \
		*) \
			echo "Creating Kind cluster '$(KIND_CLUSTER)'..."; \
			$(KIND) create cluster --name $(KIND_CLUSTER) ;; \
	esac

.PHONY: test-e2e
test-e2e: setup-test-e2e manifests generate fmt vet ## Run the e2e tests. Expected an isolated environment using Kind.
	KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) go test -tags=e2e ./test/e2e/ -v -ginkgo.v
	$(MAKE) cleanup-test-e2e

.PHONY: cleanup-test-e2e
cleanup-test-e2e: ## Tear down the Kind cluster used for e2e tests
	@$(KIND) delete cluster --name $(KIND_CLUSTER)

##@ The edge on kind (hack/kind.sh)

.PHONY: kind-up
kind-up: ## Create the local edge cluster: two proxy nodes, three edge nodes
	KIND=$(KIND) hack/kind.sh up

.PHONY: kind-deploy
kind-deploy: kustomize ## Build and load the images, install the operator, deploy Kamailio, FreeSWITCH and the bench
	KIND=$(KIND) hack/kind.sh deploy

.PHONY: kind-bench
kind-bench: ## Run sipbench through Kamailio against the FreeswitchCluster (SIPBENCH_REPORT=<file> saves the JSON report)
	KIND=$(KIND) SIPBENCH_REPORT="$(SIPBENCH_REPORT)" hack/kind.sh bench

.PHONY: kind-down
kind-down: ## Delete the local edge cluster
	KIND=$(KIND) hack/kind.sh down

##@ sipbench report card

REPORT_CARD_DIR ?= sipbench/report-card

.PHONY: compose-bench
compose-bench: ## Run sipbench against one FreeSWITCH in docker compose (SIPBENCH_REPORT=<file> saves the JSON report; FREESWITCH_BASE=build builds FreeSWITCH's base too)
	if [ "$$FREESWITCH_BASE" = build ]; then \
	  docker build -q -t freeswitch-base:dev images/freeswitch-base || exit 1; export FREESWITCH_BASE=freeswitch-base:dev; \
	fi; \
	cd sipbench && { \
	  docker compose up -d --build || exit 1; \
	  status=0; \
	  if [ -n "$(SIPBENCH_REPORT)" ]; then \
	    docker compose run --rm -T --use-aliases sipbench run -json - scenarios >"$(abspath $(SIPBENCH_REPORT))" || status=$$?; \
	  else \
	    docker compose run --rm --use-aliases sipbench run scenarios || status=$$?; \
	  fi; \
	  docker compose down; \
	  exit $$status; }

.PHONY: report-card
report-card: ## Write the report card from the kind and compose reports saved in REPORT_CARD_DIR
	cd sipbench && go run ./cmd/sipbench report-card -kind $(abspath $(REPORT_CARD_DIR))/kind.json \
	  -compose $(abspath $(REPORT_CARD_DIR))/compose.json -commit "$$(git rev-parse --short HEAD)" \
	  -out $(abspath $(REPORT_CARD_DIR))

.PHONY: report-card-run
report-card-run: ## Run both benches, save their reports and write the report card (after kind-up and kind-deploy)
	@status=0; \
	$(MAKE) kind-bench SIPBENCH_REPORT=$(REPORT_CARD_DIR)/kind.json || status=1; \
	$(MAKE) compose-bench SIPBENCH_REPORT=$(REPORT_CARD_DIR)/compose.json || status=1; \
	$(MAKE) report-card || exit 1; \
	exit $$status

# The Kamailio image the KamailioCluster config template is checked against (and deploy/kind runs): by default
# images/kamailio, built here (make kamailio-image), which is what publish.yml pushes as ghcr.io/spiegela/kamailio.
KAMAILIO_LOCAL_IMAGE := freeswitch-operator-kamailio:check
KAMAILIO_IMAGE ?= $(KAMAILIO_LOCAL_IMAGE)
KAMAILIO_CFG_DIR ?= $(LOCALBIN)/kamailio-cfg

.PHONY: check-kamailio-cfg
check-kamailio-cfg: kamailio-image ## Render the KamailioCluster config template's test cases and check each with kamailio -c (needs docker)
	mkdir -p "$(KAMAILIO_CFG_DIR)"
	KAMAILIO_CFG_OUT="$(KAMAILIO_CFG_DIR)" go test ./internal/controller -run '^TestKamailioConfigRenders$$' -count=1
	for name in no-sets one-set two-sets capture tls; do \
	  docker run --rm -v "$(KAMAILIO_CFG_DIR):/cfg:ro" $(KAMAILIO_IMAGE) -c -f "/cfg/$$name.cfg" \
	    -A PUBLIC_ADDR=192.0.2.10 -A PRIVATE_ADDR=127.0.0.1 >/dev/null || exit 1; \
	  echo "kamailio -c $$name.cfg: ok"; \
	  docker run --rm -v "$(KAMAILIO_CFG_DIR):/cfg:ro" -v "$(KAMAILIO_CFG_DIR)/tables-open:/cfg/tables:ro" $(KAMAILIO_IMAGE) \
	    -c -f "/cfg/$$name.cfg" -A PUBLIC_ADDR=192.0.2.10 -A PRIVATE_ADDR=127.0.0.1 >/dev/null || exit 1; \
	  echo "kamailio -c $$name.cfg with no peers: ok"; \
	  docker run --rm -v "$(KAMAILIO_CFG_DIR):/cfg:ro" $(KAMAILIO_IMAGE) -c -f "/cfg/$$name.cfg" \
	    -A PUBLIC_ADDR=192.0.2.10 -A PRIVATE_ADDR=127.0.0.1 -A BIND_ADDR=127.0.0.2 >/dev/null || exit 1; \
	  echo "kamailio -c $$name.cfg with a bind address: ok"; \
	  docker run --rm -v "$(KAMAILIO_CFG_DIR):/cfg:ro" $(KAMAILIO_IMAGE) -c -f "/cfg/$$name.cfg" \
	    -A PUBLIC_ADDR=192.0.2.10 -A PRIVATE_ADDR=127.0.0.1 -A BIND_ADDR=127.0.0.2 \
	    -A 'PRIVATE_NAME="proxy-kamailio-0.proxy-kamailio-route.default.svc.cluster.local"' \
	    -A 'BIND_NAME="127-0-0-2.proxy-kamailio-route.default.svc.cluster.local"' >/dev/null || exit 1; \
	  echo "kamailio -c $$name.cfg with a bind address and its name: ok"; \
	  docker run --rm -v "$(KAMAILIO_CFG_DIR):/cfg:ro" $(KAMAILIO_IMAGE) -c -f "/cfg/$$name.cfg" \
	    -A PUBLIC_ADDR=192.0.2.10 -A PRIVATE_ADDR=127.0.0.1 \
	    -A 'PRIVATE_NAME="proxy-kamailio-0.proxy-kamailio-route.default.svc.cluster.local"' >/dev/null || exit 1; \
	  echo "kamailio -c $$name.cfg with a pod name and no bind address: ok"; \
	done

.PHONY: check-kamailio-capture
check-kamailio-capture: check-kamailio-cfg ## Run Kamailio with spec.capture and check a HEPv3 copy of a request reaches a collector (needs docker)
	hack/check-kamailio-capture.sh "$(KAMAILIO_CFG_DIR)" "$(KAMAILIO_IMAGE)"

.PHONY: check-kamailio-name
check-kamailio-name: check-kamailio-cfg ## Run Kamailio with a bind address and its name, and check FreeSWITCH's route back uses the name, across a takeover (needs docker)
	hack/check-kamailio-name.sh "$(KAMAILIO_CFG_DIR)" "$(KAMAILIO_IMAGE)"

.PHONY: check-kamailio-routes
check-kamailio-routes: check-kamailio-cfg ## Run Kamailio with SIPRoute tables and check where each call goes (needs docker)
	hack/check-kamailio-routes.sh "$(abspath $(KAMAILIO_CFG_DIR))" "$(KAMAILIO_IMAGE)"

.PHONY: check-kamailio-trust
check-kamailio-trust: check-kamailio-cfg ## Run Kamailio with a permissions address table and check who gets an answer (needs docker)
	hack/check-kamailio-trust.sh "$(KAMAILIO_CFG_DIR)" "$(KAMAILIO_IMAGE)"

.PHONY: kamailio-image
kamailio-image: ## Build images/kamailio as KAMAILIO_IMAGE, unless KAMAILIO_IMAGE names another image (needs docker)
	@if [ "$(KAMAILIO_IMAGE)" = "$(KAMAILIO_LOCAL_IMAGE)" ]; then docker build -q -t "$(KAMAILIO_IMAGE)" images/kamailio; fi

.PHONY: check-kamailio-tls
check-kamailio-tls: kamailio-image ## Check what the TLS design relies on in Kamailio: names, reloads, profiles, probes (needs docker)
	hack/check-kamailio-tls.sh "$(KAMAILIO_IMAGE)"

.PHONY: check-kamailio-peers
check-kamailio-peers: check-kamailio-cfg ## Run Kamailio with a Peer's destinations and check calls fail over and the probes' gauge follows (needs docker)
	hack/check-kamailio-peers.sh "$(abspath $(KAMAILIO_CFG_DIR))" "$(KAMAILIO_IMAGE)"

.PHONY: check-kamailio-behaviour
check-kamailio-behaviour: check-kamailio-cfg ## Run Kamailio with Peers' behaviour (numbers, hosts, headers, digest, REFER) against a scripted peer (needs docker)
	hack/check-kamailio-behaviour.sh "$(abspath $(KAMAILIO_CFG_DIR))" "$(KAMAILIO_IMAGE)"

.PHONY: check-kamailio-outbound
check-kamailio-outbound: check-kamailio-cfg ## Run Kamailio with outbound routes (caller ID, default deny, dial codes, limits, kill switch) against scripted peers (needs docker)
	hack/check-kamailio-outbound.sh "$(abspath $(KAMAILIO_CFG_DIR))" "$(KAMAILIO_IMAGE)"

.PHONY: check-kamailio-srtp
check-kamailio-srtp: check-kamailio-cfg ## Run Kamailio's SRTP policy (spec.media.encryption) between a scripted node and Peers (needs docker)
	hack/check-kamailio-srtp.sh "$(abspath $(KAMAILIO_CFG_DIR))" "$(KAMAILIO_IMAGE)"

.PHONY: check-srtp-call
check-srtp-call: check-kamailio-cfg ## Run whole calls with a TLS and SRTP peer through Kamailio and FreeSWITCH, audio checked both ways (needs docker; FREESWITCH_IMAGE, default freeswitch:dev)
	hack/check-srtp-call.sh "$(abspath $(KAMAILIO_CFG_DIR))" "$(KAMAILIO_IMAGE)" "$(or $(FREESWITCH_IMAGE),freeswitch:dev)"

.PHONY: check-freeswitch-srtp
check-freeswitch-srtp: ## Run FreeSWITCH's SRTP offers, answers and recovery, our patch included, against a scripted peer (needs docker; FREESWITCH_IMAGE, default freeswitch:dev)
	hack/check-freeswitch-srtp.sh "$(or $(FREESWITCH_IMAGE),freeswitch:dev)"

.PHONY: check-freeswitch-transfers
check-freeswitch-transfers: ## Run FreeSWITCH's transfer behaviour, our patch included, against a scripted caller, backend, target and peer (needs docker; FREESWITCH_IMAGE, default freeswitch:dev)
	hack/spike-52/run.sh

# The Prometheus image whose promtool checks the alert rules (and which deploy/kind/monitoring runs).
PROMETHEUS_IMAGE ?= prom/prometheus:v3.7.3@sha256:49214755b6153f90a597adcbff0252cc61069f8ab69ce8411285cd4a560e8038

.PHONY: check-alerts
check-alerts: ## Check the edge's alert rules and run their unit tests with promtool (needs docker)
	docker run --rm -v "$(CURDIR)/config/alerts:/alerts:ro" -w /alerts --entrypoint promtool $(PROMETHEUS_IMAGE) \
	  check rules edge-alerts.yaml
	docker run --rm -v "$(CURDIR)/config/alerts:/alerts:ro" -w /alerts --entrypoint promtool $(PROMETHEUS_IMAGE) \
	  test rules edge-alerts_test.yaml

# The edge's Grafana dashboards (config/grafana) are generated by hack/dashboards/dashboards.py.
.PHONY: dashboards
dashboards: ## Write the Grafana dashboards in config/grafana from hack/dashboards/dashboards.py
	python3 hack/dashboards/dashboards.py

.PHONY: check-dashboards
check-dashboards: ## Fail if config/grafana doesn't match what hack/dashboards/dashboards.py writes
	python3 hack/dashboards/dashboards.py --check

.PHONY: lint
lint: golangci-lint ## Run golangci-lint on the operator and on sipbench (its own module, same config)
	"$(GOLANGCI_LINT)" run
	cd sipbench && "$(GOLANGCI_LINT)" run --config ../.golangci.yml ./...

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	"$(GOLANGCI_LINT)" run --fix

.PHONY: lint-config
lint-config: golangci-lint ## Verify golangci-lint linter configuration
	"$(GOLANGCI_LINT)" config verify

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go build -o bin/manager cmd/main.go

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd/main.go

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# Override BASE_IMAGE to build from another registry, e.g.
# make docker-build IMG=<img> BASE_IMAGE=docker.io/library/golang:1.26
.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build $(if $(BASE_IMAGE),--build-arg BASE_IMAGE=$(BASE_IMAGE)) -t ${IMG} .

# The FreeSWITCH exporter's image, from the same Dockerfile (its exporter stage). FreeswitchCluster
# spec.metrics.exporterImage names it.
EXPORTER_IMG ?= freeswitch-exporter:dev
.PHONY: docker-build-exporter
docker-build-exporter: ## Build the FreeSWITCH exporter image (EXPORTER_IMG)
	$(CONTAINER_TOOL) build $(if $(BASE_IMAGE),--build-arg BASE_IMAGE=$(BASE_IMAGE)) --target exporter -t ${EXPORTER_IMG} .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

# PLATFORMS defines the target platforms for the manager image be built to provide support to multiple
# architectures. (i.e. make docker-buildx IMG=myregistry/mypoperator:0.0.1). To use this option you need to:
# - be able to use docker buildx. More info: https://docs.docker.com/build/buildx/
# - have enabled BuildKit. More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# - be able to push the image to your registry (i.e. if you do not set a valid value via IMG=<myregistry/image:<tag>> then the export will fail)
# To adequately provide solutions that are compatible with multiple platforms, you should consider using this option.
PLATFORMS ?= linux/arm64,linux/amd64,linux/s390x,linux/ppc64le
.PHONY: docker-buildx
docker-buildx: ## Build and push docker image for the manager for cross-platform support
	# copy existing Dockerfile and insert --platform=${BUILDPLATFORM} into Dockerfile.cross, and preserve the original Dockerfile
	sed -e '1 s/\(^FROM\)/FROM --platform=\$$\{BUILDPLATFORM\}/; t' -e ' 1,// s//FROM --platform=\$$\{BUILDPLATFORM\}/' Dockerfile > Dockerfile.cross
	- $(CONTAINER_TOOL) buildx create --name freeswitch-operator-builder
	$(CONTAINER_TOOL) buildx use freeswitch-operator-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) $(if $(BASE_IMAGE),--build-arg BASE_IMAGE=$(BASE_IMAGE)) --tag ${IMG} -f Dockerfile.cross .
	- $(CONTAINER_TOOL) buildx rm freeswitch-operator-builder
	rm Dockerfile.cross

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default > dist/install.yaml

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" apply -f -; else echo "No CRDs to install; skipping."; fi

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -; else echo "No CRDs to delete; skipping."; fi

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" apply -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p "$(LOCALBIN)"

## Tool Binaries
KUBECTL ?= kubectl
KIND ?= kind
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint

## Tool Versions
KUSTOMIZE_VERSION ?= v5.8.1
CONTROLLER_TOOLS_VERSION ?= v0.22.0

#ENVTEST_VERSION is the controller-runtime version to use for setup-envtest, derived from go.mod
ENVTEST_VERSION ?= $(shell v='$(call gomodver,sigs.k8s.io/controller-runtime)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_VERSION manually (controller-runtime replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v")

#ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries (i.e. 1.31)
ENVTEST_K8S_VERSION ?= $(shell v='$(call gomodver,k8s.io/api)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_K8S_VERSION manually (k8s.io/api replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?[0-9]+\.([0-9]+).*/1.\1/')

GOLANGCI_LINT_VERSION ?= v2.13.1
.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: setup-envtest
setup-envtest: envtest ## Download the binaries required for ENVTEST in the local bin directory.
	@echo "Setting up envtest binaries for Kubernetes version $(ENVTEST_K8S_VERSION)..."
	@"$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path || { \
		echo "Error: Failed to set up envtest binaries for version $(ENVTEST_K8S_VERSION)."; \
		exit 1; \
	}

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))
	@test -f .custom-gcl.yml && { \
		echo "Building custom golangci-lint with plugins..." && \
		$(GOLANGCI_LINT) custom --destination $(LOCALBIN) --name golangci-lint-custom && \
		mv -f $(LOCALBIN)/golangci-lint-custom $(GOLANGCI_LINT); \
	} || true

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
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
