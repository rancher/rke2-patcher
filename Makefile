BINARY ?= rke2-patcher
EXEC_MODE ?= binary
IMAGE_BUNDLES_DIR ?= $(CURDIR)/tests/docker/airgap/bundles
REPO ?= rancher
TAG ?= ${GITHUB_ACTION_TAG}
IMAGE = $(REPO)/rke2-patcher:$(TAG)
VERSION ?= dev
LDFLAGS ?= -X github.com/rancher/rke2-patcher/internal/version.Version=$(VERSION)

ifeq ($(TAG),)
TAG := v1.3.3$(BUILD_META)
endif

ifneq ($(filter v%,$(TAG)),)
VERSION := $(patsubst v%,%,$(TAG))
endif

.PHONY: help build build-image push-image generate test test-envtest \
	test-docker-image_cve test-docker-image_list test-docker-patch_components \
		test-docker-non_prime \
	test-docker-flannel_traefik_patch_components test-docker-patch_reconcile_component_ha \
	test-docker-reconcile test-docker-image_cve_local test-docker-merging_values \
	test-docker-reconcile_upgrade test-docker-airgap test-docker-multi_patcher_reconcile \
	test-docker-helmchartconfig_metadata_sanitization \
	test-docker-registry_custom_ca \
	test-docker-patch_components_with_tag test-docker-cli_controller_migration test-docker-auto_revert_upgrade \
	test-docker-dns_node_cache_drift test-docker-crd_bundle_version test-docker-cve_scan_policy

help:
	@echo "Build:"
	@echo "  make build"
	@echo "  make build-image"
	@echo "  make generate        # regenerate deepcopy code and the ImagePatch CRD"
	@echo ""
	@echo "Unit / integration tests:"
	@echo "  make test"
	@echo "  make test-envtest    # controller against a real kube-apiserver (envtest)"
	@echo ""
	@echo "Docker scenario tests:"
	@echo "  make test-docker-image_cve EXEC_MODE=binary|controller"
	@echo "  make test-docker-image_list EXEC_MODE=binary|controller"
	@echo "  make test-docker-patch_components EXEC_MODE=binary|controller"
	@echo "  make test-docker-non_prime EXEC_MODE=binary|controller"
	@echo "  make test-docker-patch_components_with_tag EXEC_MODE=binary|controller"
	@echo "  make test-docker-cli_controller_migration"
	@echo "  make test-docker-auto_revert_upgrade"
	@echo "  make test-docker-dns_node_cache_drift"
	@echo "  make test-docker-crd_bundle_version"
	@echo "  make test-docker-cve_scan_policy"
	@echo "  make test-docker-flannel_traefik_patch_components EXEC_MODE=binary|controller"
	@echo "  make test-docker-reconcile EXEC_MODE=binary|controller"
	@echo "  make test-docker-image_cve_local EXEC_MODE=binary"
	@echo "  make test-docker-merging_values EXEC_MODE=binary|controller"
	@echo "  make test-docker-helmchartconfig_metadata_sanitization EXEC_MODE=binary|controller"
	@echo "  make test-docker-registry_custom_ca EXEC_MODE=binary|controller"
	@echo "  make test-docker-reconcile_upgrade EXEC_MODE=binary|controller"
	@echo "  make test-docker-multi_patcher_reconcile EXEC_MODE=binary|controller"
	@echo "  make test-docker-patch_reconcile_component_ha EXEC_MODE=binary|controller"
	@echo "  make test-docker-airgap EXEC_MODE=binary IMAGE_BUNDLES_DIR=/path/to/bundles"
	@echo ""
	@echo "Defaults:"
	@echo "  EXEC_MODE=$(EXEC_MODE)"
	@echo "  IMAGE_BUNDLES_DIR=$(IMAGE_BUNDLES_DIR)"

build:
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o $(BINARY) .

CONTROLLER_GEN ?= go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.22.0
SETUP_ENVTEST ?= go run sigs.k8s.io/controller-runtime/tools/setup-envtest@v0.25.2

generate:
	$(CONTROLLER_GEN) object paths=./api/...
	$(CONTROLLER_GEN) crd paths=./api/... output:crd:dir=charts/rke2-patcher/crds

test:
	go test ./internal/... ./api/...

test-envtest:
	KUBEBUILDER_ASSETS="$$($(SETUP_ENVTEST) use -p path)" go test -race -run TestEnvtest -v ./internal/controller/

test-docker-image_cve: build
	EXEC_MODE=$(EXEC_MODE) go test -v -timeout=80m ./tests/docker/image_cve/image_cve_test.go -ginkgo.v -rke2Version v1.35.3+rke2r3 -patcherBin $(CURDIR)/$(BINARY)

test-docker-image_list: build
	EXEC_MODE=$(EXEC_MODE) go test -v -timeout=80m ./tests/docker/image_list/image_list_test.go -ginkgo.v -rke2Version v1.35.3+rke2r3 -patcherBin $(CURDIR)/$(BINARY)

test-docker-patch_components: build
	EXEC_MODE=$(EXEC_MODE) go test -v -timeout=80m ./tests/docker/patch_components/patch_components_test.go -ginkgo.v -rke2Version v1.35.3+rke2r3 -patcherBin $(CURDIR)/$(BINARY)

test-docker-non_prime: build
	EXEC_MODE=$(EXEC_MODE) go test -v -timeout=80m ./tests/docker/non_prime/non_prime_test.go -ginkgo.v -rke2Version v1.35.3+rke2r3 -patcherBin $(CURDIR)/$(BINARY)

test-docker-patch_components_with_tag: build
	EXEC_MODE=$(EXEC_MODE) go test -v -timeout=80m ./tests/docker/patch_components_with_tag/patch_components_with_tag_test.go -ginkgo.v -rke2Version v1.35.3+rke2r3 -patcherBin $(CURDIR)/$(BINARY)

# Needs the ImagePatch controller: controller mode only
test-docker-auto_revert_upgrade: build
	EXEC_MODE=controller go test -v -timeout=80m ./tests/docker/auto_revert_upgrade/auto_revert_upgrade_test.go -ginkgo.v -rke2Version v1.35.3+rke2r3 -patcherBin $(CURDIR)/$(BINARY)

# Needs the ImagePatch controller: controller mode only
test-docker-dns_node_cache_drift: build
	EXEC_MODE=controller go test -v -timeout=80m ./tests/docker/dns_node_cache_drift/dns_node_cache_drift_test.go -ginkgo.v -rke2Version v1.35.3+rke2r3 -patcherBin $(CURDIR)/$(BINARY)

# Needs the ImagePatch controller's startup CRD check: controller mode only
test-docker-crd_bundle_version: build
	EXEC_MODE=controller go test -v -timeout=80m ./tests/docker/crd_bundle_version/crd_bundle_version_test.go -ginkgo.v -rke2Version v1.35.3+rke2r3 -patcherBin $(CURDIR)/$(BINARY)

# CveScanPolicy is a controller-only CRD, there is no CLI equivalent: controller mode only
test-docker-cve_scan_policy: build
	EXEC_MODE=controller go test -v -timeout=80m ./tests/docker/cve_scan_policy/cve_scan_policy_test.go -ginkgo.v -rke2Version v1.35.3+rke2r3 -patcherBin $(CURDIR)/$(BINARY)

# Deploys the controller itself and runs the CLI on the node: binary mode only
test-docker-cli_controller_migration: build
	EXEC_MODE=binary go test -v -timeout=80m ./tests/docker/cli_controller_migration/cli_controller_migration_test.go -ginkgo.v -rke2Version v1.35.3+rke2r3 -patcherBin $(CURDIR)/$(BINARY)

test-docker-flannel_traefik_patch_components: build
	EXEC_MODE=$(EXEC_MODE) go test -v -timeout=80m ./tests/docker/flannel_traefik_patch_components/flannel_traefik_patch_components_test.go -ginkgo.v -rke2Version v1.35.3+rke2r3 -patcherBin $(CURDIR)/$(BINARY)

test-docker-patch_reconcile_component_ha: build
	EXEC_MODE=$(EXEC_MODE) go test -v -timeout=120m ./tests/docker/patch_reconcile_component_ha/patch_reconcile_component_ha_test.go -ginkgo.v -rke2Version v1.35.3+rke2r3 -patcherBin $(CURDIR)/$(BINARY)

test-docker-reconcile: build
	EXEC_MODE=$(EXEC_MODE) go test -v -timeout=80m ./tests/docker/reconcile/reconcile_test.go -ginkgo.v -rke2Version v1.35.3+rke2r3 -patcherBin $(CURDIR)/$(BINARY)

test-docker-image_cve_local: build
	EXEC_MODE=$(EXEC_MODE) go test -v -timeout=80m ./tests/docker/image_cve_local/image_cve_local_test.go -ginkgo.v -rke2Version v1.35.3+rke2r3 -patcherBin $(CURDIR)/$(BINARY)

test-docker-merging_values: build
	EXEC_MODE=$(EXEC_MODE) go test -v -timeout=80m ./tests/docker/merging_values/merging_values_test.go -ginkgo.v -rke2Version v1.35.3+rke2r3 -patcherBin $(CURDIR)/$(BINARY)

test-docker-helmchartconfig_metadata_sanitization: build
	EXEC_MODE=$(EXEC_MODE) go test -v -timeout=80m ./tests/docker/helmchartconfig_metadata_sanitization/helmchartconfig_metadata_sanitization_test.go -ginkgo.v -rke2Version v1.35.3+rke2r3 -patcherBin $(CURDIR)/$(BINARY)

test-docker-registry_custom_ca: build
	EXEC_MODE=$(EXEC_MODE) go test -v -timeout=80m ./tests/docker/registry_custom_ca/registry_custom_ca_test.go -ginkgo.v -rke2Version v1.35.3+rke2r3 -patcherBin $(CURDIR)/$(BINARY)

test-docker-reconcile_upgrade: build
	EXEC_MODE=$(EXEC_MODE) go test -v -timeout=80m ./tests/docker/reconcile_upgrade/reconcile_upgrade_test.go -ginkgo.v -rke2Version v1.35.3+rke2r3 -patcherBin $(CURDIR)/$(BINARY)

test-docker-airgap: build
	EXEC_MODE=$(EXEC_MODE) go test -v -timeout=90m ./tests/docker/airgap/airgap_test.go -ginkgo.v -rke2Version v1.35.3+rke2r3 -patcherBin $(CURDIR)/$(BINARY) -imageBundlesDir $(IMAGE_BUNDLES_DIR)

test-docker-multi_patcher_reconcile: build
	EXEC_MODE=$(EXEC_MODE) go test -v -timeout=80m ./tests/docker/multi_patcher_reconcile/multi_patcher_reconcile_test.go -ginkgo.v -rke2Version v1.35.3+rke2r3 -patcherBin $(CURDIR)/$(BINARY)

build-image:
	docker build --build-arg VERSION=$(VERSION) -t $(IMAGE) .

push-image:
	docker buildx build \
	$(IID_FILE_FLAG) \
	$(BUILDX_ARGS) \
	--build-arg VERSION=$(VERSION) \
	--sbom=true \
	--attest type=provenance,mode=max \
	--tag $(IMAGE) \
        --push \
        .
