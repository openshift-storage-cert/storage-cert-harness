include ci/config/images.env

BINARY := bin/harness
PKG := ./...
LOCAL_GOARCH := $(shell uname -m)
ifeq ($(LOCAL_GOARCH),x86_64)
LOCAL_GOARCH := amd64
else ifeq ($(LOCAL_GOARCH),aarch64)
LOCAL_GOARCH := arm64
endif

.PHONY: all build test unittest vet lint lint-yaml lint-actions lint-md lint-go tidy cover \
	run-example run-tr-stor-006 clean clean-image-cache ci ci-image replay-smoke image-build \
	image-build-fresh image-build-local prepare-smoke-env clean-smoke-env smoke-env smoke-ci \
	run-harness-smoke run-quay-image-tests partner-preflight partner-cert-load-80 \
	partner-cert-no-load-80 partner-package-results \
	image-info \
	image-contents-check image-scan-trivy image-scan-dive image-scan image-push \
	secret-scan supply-chain install-tools mirror-ci-tools set-next-version

all: build

build:
	./ci/scripts/build.sh

# Same as the CI unittest job.
unittest:
	./ci/scripts/unittest.sh

vet:
	go vet $(PKG)

lint-yaml:
	./ci/scripts/lint-yaml.sh

lint-actions:
	./ci/scripts/lint-actions.sh

lint-md:
	./ci/scripts/lint-md.sh

lint-go:
	./ci/scripts/lint-go.sh

lint: lint-yaml lint-actions lint-md lint-go

test: unittest secret-scan supply-chain

tidy:
	go mod tidy

cover:
	go test -coverprofile=coverage.out $(PKG)
	go tool cover -func=coverage.out

run-example: build
	$(BINARY) run --catalog examples/catalog.example.json --thresholds thresholds.example.json --partner-level 3

CATALOG ?= catalog.json
THRESHOLDS ?= $(HARNESS_THRESHOLDS)
BACKENDS ?= $(or $(wildcard backends.yaml),ci/config/smoke/backends.local.yaml)
HARNESS_IMAGE ?= $(QUAY_IMAGE):main
RUN_MODE ?= container
RUN_DIR ?= out/$(basename $(notdir $<))
RUN_ARGS ?= --no-attestations --verbose

PLAN_TARGETS := run-harness-smoke-plan run-level3-customer-load-80 run-level3-customer-no-load-80 \
	run-level3-internal-minimal run-tr-virt-010-vm-snapshot-scale run-tr-virt-010-vm-snapshot-smoke \
	run-virtbench-fio-concurrent run-virtbench-fio-live-smoke
.PHONY: $(PLAN_TARGETS)

ifeq ($(RUN_MODE),container)
.PHONY: check-plan-kubeconfig
check-plan-kubeconfig:
	@test -f "$(KUBECONFIG)" && test -r "$(KUBECONFIG)" || { echo "Set KUBECONFIG to a readable kubeconfig file" >&2; exit 1; }

run-harness-smoke-plan: plans/harness-smoke-plan.yaml check-plan-kubeconfig
	mkdir -p "$(RUN_DIR)"
	podman run --rm --network=host --pids-limit=8192 --userns=keep-id --user "$$(id -u):$$(id -g)" \
		-e KUBECONFIG=/kubeconfig \
		-v "$$(realpath -- "$(KUBECONFIG)"):/kubeconfig:ro,Z" \
		-v "$$(realpath -- "$(CATALOG)"):/inputs/catalog.json:ro,z" \
		-v "$$(realpath -- "$(or $(THRESHOLDS),ci/config/smoke/thresholds-smoke.json)"):/inputs/thresholds.json:ro,z" \
		-v "$$(realpath -- "$(BACKENDS)"):/inputs/backends.yaml:ro,Z" \
		-v "$$(realpath -- "$(or $(PLAN),plans/harness-smoke-plan.yaml)"):/inputs/plan.yaml:ro,z" \
		-v "$$(realpath -- "$(RUN_DIR)"):/results:Z" \
		"$(HARNESS_IMAGE)" run \
		--catalog /inputs/catalog.json --thresholds /inputs/thresholds.json --plan /inputs/plan.yaml \
		--backends /inputs/backends.yaml $(if $(BACKEND),--backend "$(BACKEND)") \
		--workdir /results --output /results $(RUN_ARGS)

run-level3-customer-load-80: plans/level3-customer-load-80.yaml check-plan-kubeconfig
	mkdir -p "$(RUN_DIR)"
	podman run --rm --network=host --pids-limit=8192 --userns=keep-id --user "$$(id -u):$$(id -g)" \
		-e KUBECONFIG=/kubeconfig \
		-v "$$(realpath -- "$(KUBECONFIG)"):/kubeconfig:ro,Z" \
		-v "$$(realpath -- "$(CATALOG)"):/inputs/catalog.json:ro,z" \
		-v "$$(realpath -- "$(or $(THRESHOLDS),thresholds.json)"):/inputs/thresholds.json:ro,z" \
		-v "$$(realpath -- "$(BACKENDS)"):/inputs/backends.yaml:ro,Z" \
		-v "$$(realpath -- "$(or $(PLAN),plans/level3-customer-load-80.yaml)"):/inputs/plan.yaml:ro,z" \
		-v "$$(realpath -- "$(RUN_DIR)"):/results:Z" \
		"$(HARNESS_IMAGE)" run \
		--catalog /inputs/catalog.json --thresholds /inputs/thresholds.json --plan /inputs/plan.yaml \
		--backends /inputs/backends.yaml $(if $(BACKEND),--backend "$(BACKEND)") \
		--workdir /results --output /results $(RUN_ARGS)

run-level3-customer-no-load-80: private PLAN_FAR_CONFIG = $(or $(FAR_CONFIG),$(if $(PLAN),,far-config.json))
run-level3-customer-no-load-80: plans/level3-customer-no-load-80.yaml check-plan-kubeconfig
	$(if $(PLAN_FAR_CONFIG),@test -f "$(PLAN_FAR_CONFIG)" && test -s "$(PLAN_FAR_CONFIG)" && test -r "$(PLAN_FAR_CONFIG)" || { echo "Set FAR_CONFIG to a readable nonempty FAR manifest" >&2; exit 1; })
	mkdir -p "$(RUN_DIR)"
	set --; \
	if [ -n "$(PLAN_FAR_CONFIG)" ]; then \
		set -- -v "$$(realpath -- "$(PLAN_FAR_CONFIG)"):/far-config.json:ro,Z"; \
	fi; \
	podman run --rm --network=host --pids-limit=8192 --userns=keep-id --user "$$(id -u):$$(id -g)" \
		-e KUBECONFIG=/kubeconfig \
		-v "$$(realpath -- "$(KUBECONFIG)"):/kubeconfig:ro,Z" \
		-v "$$(realpath -- "$(CATALOG)"):/inputs/catalog.json:ro,z" \
		-v "$$(realpath -- "$(or $(THRESHOLDS),thresholds.json)"):/inputs/thresholds.json:ro,z" \
		-v "$$(realpath -- "$(BACKENDS)"):/inputs/backends.yaml:ro,Z" \
		-v "$$(realpath -- "$(or $(PLAN),plans/level3-customer-no-load-80.yaml)"):/inputs/plan.yaml:ro,z" \
		-v "$$(realpath -- "$(RUN_DIR)"):/results:Z" \
		"$$@" \
		"$(HARNESS_IMAGE)" run \
		--catalog /inputs/catalog.json --thresholds /inputs/thresholds.json --plan /inputs/plan.yaml \
		--backends /inputs/backends.yaml $(if $(BACKEND),--backend "$(BACKEND)") \
		--workdir /results --output /results $(RUN_ARGS)

run-level3-internal-minimal: plans/level3-internal-minimal.yaml check-plan-kubeconfig
	mkdir -p "$(RUN_DIR)"
	podman run --rm --network=host --pids-limit=8192 --userns=keep-id --user "$$(id -u):$$(id -g)" \
		-e KUBECONFIG=/kubeconfig \
		-v "$$(realpath -- "$(KUBECONFIG)"):/kubeconfig:ro,Z" \
		-v "$$(realpath -- "$(CATALOG)"):/inputs/catalog.json:ro,z" \
		-v "$$(realpath -- "$(or $(THRESHOLDS),thresholds.json)"):/inputs/thresholds.json:ro,z" \
		-v "$$(realpath -- "$(BACKENDS)"):/inputs/backends.yaml:ro,Z" \
		-v "$$(realpath -- "$(or $(PLAN),plans/level3-internal-minimal.yaml)"):/inputs/plan.yaml:ro,z" \
		-v "$$(realpath -- "$(RUN_DIR)"):/results:Z" \
		"$(HARNESS_IMAGE)" run \
		--catalog /inputs/catalog.json --thresholds /inputs/thresholds.json --plan /inputs/plan.yaml \
		--backends /inputs/backends.yaml $(if $(BACKEND),--backend "$(BACKEND)") \
		--workdir /results --output /results $(RUN_ARGS)

run-tr-virt-010-vm-snapshot-scale: plans/tr-virt-010-vm-snapshot-scale.yaml check-plan-kubeconfig
	mkdir -p "$(RUN_DIR)"
	podman run --rm --network=host --pids-limit=8192 --userns=keep-id --user "$$(id -u):$$(id -g)" \
		-e KUBECONFIG=/kubeconfig \
		-v "$$(realpath -- "$(KUBECONFIG)"):/kubeconfig:ro,Z" \
		-v "$$(realpath -- "$(CATALOG)"):/inputs/catalog.json:ro,z" \
		-v "$$(realpath -- "$(or $(THRESHOLDS),thresholds.json)"):/inputs/thresholds.json:ro,z" \
		-v "$$(realpath -- "$(BACKENDS)"):/inputs/backends.yaml:ro,Z" \
		-v "$$(realpath -- "$(or $(PLAN),plans/tr-virt-010-vm-snapshot-scale.yaml)"):/inputs/plan.yaml:ro,z" \
		-v "$$(realpath -- "$(RUN_DIR)"):/results:Z" \
		"$(HARNESS_IMAGE)" run \
		--catalog /inputs/catalog.json --thresholds /inputs/thresholds.json --plan /inputs/plan.yaml \
		--backends /inputs/backends.yaml $(if $(BACKEND),--backend "$(BACKEND)") \
		--workdir /results --output /results $(RUN_ARGS)

run-tr-virt-010-vm-snapshot-smoke: plans/tr-virt-010-vm-snapshot-smoke.yaml check-plan-kubeconfig
	mkdir -p "$(RUN_DIR)"
	podman run --rm --network=host --pids-limit=8192 --userns=keep-id --user "$$(id -u):$$(id -g)" \
		-e KUBECONFIG=/kubeconfig \
		-v "$$(realpath -- "$(KUBECONFIG)"):/kubeconfig:ro,Z" \
		-v "$$(realpath -- "$(CATALOG)"):/inputs/catalog.json:ro,z" \
		-v "$$(realpath -- "$(or $(THRESHOLDS),thresholds.json)"):/inputs/thresholds.json:ro,z" \
		-v "$$(realpath -- "$(BACKENDS)"):/inputs/backends.yaml:ro,Z" \
		-v "$$(realpath -- "$(or $(PLAN),plans/tr-virt-010-vm-snapshot-smoke.yaml)"):/inputs/plan.yaml:ro,z" \
		-v "$$(realpath -- "$(RUN_DIR)"):/results:Z" \
		"$(HARNESS_IMAGE)" run \
		--catalog /inputs/catalog.json --thresholds /inputs/thresholds.json --plan /inputs/plan.yaml \
		--backends /inputs/backends.yaml $(if $(BACKEND),--backend "$(BACKEND)") \
		--workdir /results --output /results $(RUN_ARGS)

run-virtbench-fio-concurrent: plans/virtbench-fio-concurrent.yaml check-plan-kubeconfig
	mkdir -p "$(RUN_DIR)"
	podman run --rm --network=host --pids-limit=8192 --userns=keep-id --user "$$(id -u):$$(id -g)" \
		-e KUBECONFIG=/kubeconfig \
		-v "$$(realpath -- "$(KUBECONFIG)"):/kubeconfig:ro,Z" \
		-v "$$(realpath -- "$(CATALOG)"):/inputs/catalog.json:ro,z" \
		-v "$$(realpath -- "$(or $(THRESHOLDS),thresholds.json)"):/inputs/thresholds.json:ro,z" \
		-v "$$(realpath -- "$(BACKENDS)"):/inputs/backends.yaml:ro,Z" \
		-v "$$(realpath -- "$(or $(PLAN),plans/virtbench-fio-concurrent.yaml)"):/inputs/plan.yaml:ro,z" \
		-v "$$(realpath -- "$(RUN_DIR)"):/results:Z" \
		"$(HARNESS_IMAGE)" run \
		--catalog /inputs/catalog.json --thresholds /inputs/thresholds.json --plan /inputs/plan.yaml \
		--backends /inputs/backends.yaml $(if $(BACKEND),--backend "$(BACKEND)") \
		--workdir /results --output /results $(RUN_ARGS)

run-virtbench-fio-live-smoke: plans/virtbench-fio-live-smoke.yaml check-plan-kubeconfig
	mkdir -p "$(RUN_DIR)"
	podman run --rm --network=host --pids-limit=8192 --userns=keep-id --user "$$(id -u):$$(id -g)" \
		-e KUBECONFIG=/kubeconfig \
		-v "$$(realpath -- "$(KUBECONFIG)"):/kubeconfig:ro,Z" \
		-v "$$(realpath -- "$(CATALOG)"):/inputs/catalog.json:ro,z" \
		-v "$$(realpath -- "$(or $(THRESHOLDS),thresholds.json)"):/inputs/thresholds.json:ro,z" \
		-v "$$(realpath -- "$(BACKENDS)"):/inputs/backends.yaml:ro,Z" \
		-v "$$(realpath -- "$(or $(PLAN),plans/virtbench-fio-live-smoke.yaml)"):/inputs/plan.yaml:ro,z" \
		-v "$$(realpath -- "$(RUN_DIR)"):/results:Z" \
		"$(HARNESS_IMAGE)" run \
		--catalog /inputs/catalog.json --thresholds /inputs/thresholds.json --plan /inputs/plan.yaml \
		--backends /inputs/backends.yaml $(if $(BACKEND),--backend "$(BACKEND)") \
		--workdir /results --output /results $(RUN_ARGS)

else ifeq ($(RUN_MODE),host)

run-harness-smoke-plan: plans/harness-smoke-plan.yaml build
	$(BINARY) run --plan "$(or $(PLAN),plans/harness-smoke-plan.yaml)" \
		--catalog "$(CATALOG)" --thresholds "$(or $(THRESHOLDS),ci/config/smoke/thresholds-smoke.json)" \
		--backends "$(BACKENDS)" $(if $(BACKEND),--backend "$(BACKEND)") \
		--workdir "$(RUN_DIR)" --output "$(RUN_DIR)" $(RUN_ARGS)

run-level3-customer-load-80: plans/level3-customer-load-80.yaml build
	$(BINARY) run --plan "$(or $(PLAN),plans/level3-customer-load-80.yaml)" \
		--catalog "$(CATALOG)" --thresholds "$(or $(THRESHOLDS),thresholds.json)" \
		--backends "$(BACKENDS)" $(if $(BACKEND),--backend "$(BACKEND)") \
		--workdir "$(RUN_DIR)" --output "$(RUN_DIR)" $(RUN_ARGS)

run-level3-customer-no-load-80: plans/level3-customer-no-load-80.yaml build
	$(BINARY) run --plan "$(or $(PLAN),plans/level3-customer-no-load-80.yaml)" \
		--catalog "$(CATALOG)" --thresholds "$(or $(THRESHOLDS),thresholds.json)" \
		--backends "$(BACKENDS)" $(if $(BACKEND),--backend "$(BACKEND)") \
		--workdir "$(RUN_DIR)" --output "$(RUN_DIR)" $(RUN_ARGS)

run-level3-internal-minimal: plans/level3-internal-minimal.yaml build
	$(BINARY) run --plan "$(or $(PLAN),plans/level3-internal-minimal.yaml)" \
		--catalog "$(CATALOG)" --thresholds "$(or $(THRESHOLDS),thresholds.json)" \
		--backends "$(BACKENDS)" $(if $(BACKEND),--backend "$(BACKEND)") \
		--workdir "$(RUN_DIR)" --output "$(RUN_DIR)" $(RUN_ARGS)

run-tr-virt-010-vm-snapshot-scale: plans/tr-virt-010-vm-snapshot-scale.yaml build
	$(BINARY) run --plan "$(or $(PLAN),plans/tr-virt-010-vm-snapshot-scale.yaml)" \
		--catalog "$(CATALOG)" --thresholds "$(or $(THRESHOLDS),thresholds.json)" \
		--backends "$(BACKENDS)" $(if $(BACKEND),--backend "$(BACKEND)") \
		--workdir "$(RUN_DIR)" --output "$(RUN_DIR)" $(RUN_ARGS)

run-tr-virt-010-vm-snapshot-smoke: plans/tr-virt-010-vm-snapshot-smoke.yaml build
	$(BINARY) run --plan "$(or $(PLAN),plans/tr-virt-010-vm-snapshot-smoke.yaml)" \
		--catalog "$(CATALOG)" --thresholds "$(or $(THRESHOLDS),thresholds.json)" \
		--backends "$(BACKENDS)" $(if $(BACKEND),--backend "$(BACKEND)") \
		--workdir "$(RUN_DIR)" --output "$(RUN_DIR)" $(RUN_ARGS)

run-virtbench-fio-concurrent: plans/virtbench-fio-concurrent.yaml build
	$(BINARY) run --plan "$(or $(PLAN),plans/virtbench-fio-concurrent.yaml)" \
		--catalog "$(CATALOG)" --thresholds "$(or $(THRESHOLDS),thresholds.json)" \
		--backends "$(BACKENDS)" $(if $(BACKEND),--backend "$(BACKEND)") \
		--workdir "$(RUN_DIR)" --output "$(RUN_DIR)" $(RUN_ARGS)

run-virtbench-fio-live-smoke: plans/virtbench-fio-live-smoke.yaml build
	$(BINARY) run --plan "$(or $(PLAN),plans/virtbench-fio-live-smoke.yaml)" \
		--catalog "$(CATALOG)" --thresholds "$(or $(THRESHOLDS),thresholds.json)" \
		--backends "$(BACKENDS)" $(if $(BACKEND),--backend "$(BACKEND)") \
		--workdir "$(RUN_DIR)" --output "$(RUN_DIR)" $(RUN_ARGS)

else
$(PLAN_TARGETS):
	$(error RUN_MODE must be container or host)
endif

ci:
	./ci/scripts/ci.sh

ci-image:
	./ci/scripts/ci.sh --image

install-tools:
	./ci/scripts/install-tools.sh

# Harness run scripts live under ci/scripts/run-harness/ (see Makefile there).
RUN_HARNESS_MK := ci/scripts/run-harness/Makefile

# Intentionally a no-op at root: plans/example-smoke.yaml is not shipped in this repo.
# Offline replay: make ci, or make -f $(RUN_HARNESS_MK) replay-smoke.
replay-smoke:
	@echo "replay-smoke skipped by design (use make ci or: make -f $(RUN_HARNESS_MK) replay-smoke)"

secret-scan:
	./ci/scripts/secret-scan.sh

supply-chain:
	./ci/scripts/supply-chain.sh

image-build:
	./ci/scripts/image-build.sh

# Drop cached container layers and rebuild without cache (use after Containerfile cleanup changes).
# Hold the local image lock across cleanup and rebuild (IMAGE_BUILD_FRESH).
image-build-fresh:
	IMAGE_BUILD_NO_CACHE=1 IMAGE_BUILD_FRESH=1 ./ci/scripts/image-build.sh

clean-image-cache:
	./ci/scripts/clean-image-cache.sh

# Rebuild the binary and a uniquely tagged local image under one exclusive lock.
image-build-local: export GOOS = linux
image-build-local: export GOARCH = $(LOCAL_GOARCH)
image-build-local:
	./ci/scripts/image-build-local.sh

prepare-smoke-env clean-smoke-env smoke-env smoke-ci:
	$(MAKE) --no-print-directory -f $(RUN_HARNESS_MK) $@

# Run the live harness smoke plan; override KUBECONFIG to use another kubeconfig.
run-harness-smoke:
	$(MAKE) --no-print-directory -f $(RUN_HARNESS_MK) run-harness-smoke \
		KUBECONFIG="$(or $(KUBECONFIG),work/kubeconfig)"

# Pull and run the published Quay image; override VERSION and KUBECONFIG as needed.
# Example: make run-quay-image-tests VERSION=1.0.0
run-quay-image-tests:
	$(MAKE) --no-print-directory -f $(RUN_HARNESS_MK) run-quay-image-tests \
		VERSION="$(or $(VERSION),latest)" KUBECONFIG="$(or $(KUBECONFIG),work/kubeconfig)"

# Print image metadata and packaged tool versions; pull the image when absent.
# Override with make image-info IMAGE=ref (exported as HARNESS_IMAGE; not passed via the shell recipe).
ifneq ($(origin IMAGE),undefined)
image-info: export HARNESS_IMAGE := $(IMAGE)
endif
image-info:
	./ci/scripts/image-version-info.sh

# Partner certification against the published image (no local build).
# Example:
#   export KUBECONFIG=/path/to/kubeconfig BACKEND=partner-storage
#   make partner-preflight
#   make partner-cert-load-80
#   make partner-cert-no-load-80
partner-preflight:
	./ci/scripts/run-partner-preflight.sh "$(or $(KUBECONFIG),kubeconfig)"

partner-cert-load-80:
	./ci/scripts/run-partner-cert.sh load-80 "$(or $(KUBECONFIG),kubeconfig)"

partner-cert-no-load-80:
	./ci/scripts/run-partner-cert.sh no-load-80 "$(or $(KUBECONFIG),kubeconfig)"

partner-package-results:
	PARTNER_PACKAGE_MODE=level3 ./ci/scripts/run-partner-package-results.sh

image-contents-check:
	./ci/scripts/image-contents-check.sh

image-lint:
	./ci/scripts/image-lint.sh

image-scan-trivy:
	./ci/scripts/image-scan-trivy.sh

image-scan-dive:
	./ci/scripts/image-scan-dive.sh

image-scan: image-build image-contents-check image-scan-trivy image-scan-dive

image-push:
	PUSH=1 ./ci/scripts/image-push.sh

# Docker Hub pull + Quay push credentials. Run manually when refreshing ci_tools tags.
mirror-ci-tools:
	./ci/scripts/mirror-ci-tools.sh

# Set next binary or image version (see docs/ci.md Versioning).
#   make set-next-version BINARY=1.0.0
#   make set-next-version IMAGE=2.0.0
set-next-version:
ifdef BINARY
	./ci/scripts/set-next-version.sh --binary $(BINARY)
else ifdef IMAGE
	./ci/scripts/set-next-version.sh --image $(IMAGE)
else
	$(error specify BINARY=x.y.z or IMAGE=x.y.z)
endif

# TR-STOR-006 as authored: live pvc-density on the cluster.
run-tr-stor-006: build
	$(BINARY) run \
		--catalog examples/catalog.tr-stor-006.json \
		--plan plans/tr-stor-006-pvc-density.yaml \
		--backends backends.example.yaml \
		--workdir ./out/tr-stor-006 \
		--output ./out/tr-stor-006 \
		-v

clean:
	./ci/scripts/clean.sh
