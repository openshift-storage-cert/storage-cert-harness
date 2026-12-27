RUN_MODE ?= container

PLAN_TARGETS := run-level3-customer-load-80 run-level3-customer-no-load-80 \
	run-level3-internal-minimal run-tr-virt-010-vm-snapshot-scale run-tr-virt-010-vm-snapshot-smoke \
	run-virtbench-fio-concurrent run-virtbench-fio-live-smoke
.PHONY: preflight $(PLAN_TARGETS)

PLAN_OPTIONS := BACKEND BACKENDS BINARY CATALOG FAR_CONFIG HARNESS_IMAGE HARNESS_THRESHOLDS \
	KUBECONFIG PLAN QUAY_IMAGE RUN_DIR RUN_MODE THRESHOLDS

# Snapshot option values literally into the environment of the plan recipes.
define export_plan_option
ifneq ($$(origin $(1)),undefined)
$(PLAN_TARGETS) preflight: private override export $(1) := $$(value $(1))
endif
endef
$(foreach option,$(PLAN_OPTIONS),$(eval $(call export_plan_option,$(option))))

$(PLAN_TARGETS): run-%: plans/%.yaml
	bash ci/scripts/run-harness/run-plan.sh run "$<"

preflight:
	bash ci/scripts/run-harness/run-plan.sh preflight plans/harness-smoke-plan.yaml

ifeq ($(value RUN_MODE),host)
$(PLAN_TARGETS) preflight: build
endif
