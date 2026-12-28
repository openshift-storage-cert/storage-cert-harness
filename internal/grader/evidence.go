package grader

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

// VerifyParams requires evidence matching each requested condition.
func VerifyParams(expected, observed map[string]any) error {
	for _, key := range slices.Sorted(maps.Keys(expected)) {
		actual, ok := observed[key]
		if !ok {
			return fmt.Errorf("missing evidence for %s (expected %v)", key, expected[key])
		}
		if !paramEqual(expected[key], actual) {
			return fmt.Errorf("%s: expected %v, observed %v", key, expected[key], actual)
		}
	}
	return nil
}

// HasApplicableThreshold checks bar applicability against both the plan and the evidence.
func HasApplicableThreshold(tr core.TestRequirement, res core.TestResult) bool {
	for _, bar := range tr.Bars {
		if bar.Value != nil && VerifyParams(bar.When, tr.Params) == nil && VerifyParams(bar.When, res.ObservedParams) == nil {
			return true
		}
	}
	return false
}

// GradeScaledChecks withholds check passes at scales no threshold bar covers and reports the observed scale.
func GradeScaledChecks(tr core.TestRequirement, res core.TestResult) []core.Verdict {
	vs := GradeChecks(tr, res)
	applicable := HasApplicableThreshold(tr, res)
	for i := range vs {
		if vs[i].Outcome != core.OutcomePass {
			continue
		}
		if !applicable {
			vs[i].Outcome = core.OutcomeSkip
			vs[i].Reason = NoScaleBarReason
		}
		vs[i].Reason += " (observed " + formatParams(res.ObservedParams) + ")"
	}
	return vs
}

// NoScaleBarReason explains a check skipped because the thresholds do not cover the tested scale.
const NoScaleBarReason = "report-only: no threshold bar for this scale"

func formatParams(params map[string]any) string {
	parts := make([]string, 0, len(params))
	for _, key := range slices.Sorted(maps.Keys(params)) {
		parts = append(parts, fmt.Sprintf("%s=%v", key, params[key]))
	}
	return strings.Join(parts, ", ")
}

// guardNative suppresses passes when the workload did not complete successfully.
func guardNative(vs []core.Verdict, native core.Outcome) []core.Verdict {
	if native == "" || native == core.OutcomePass {
		return vs
	}
	for i := range vs {
		if vs[i].Outcome == core.OutcomePass {
			vs[i].Outcome = native
			vs[i].Reason = "workload did not complete successfully: " + string(native)
		}
	}
	return vs
}
