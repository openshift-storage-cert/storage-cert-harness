package grader

import (
	"fmt"
	"slices"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

// VerifyParams checks requested conditions against evidence without falling back
// to catalog defaults. Adapters also use it for workload completeness when an
// SLA has no when clause.
func VerifyParams(expected, observed map[string]any) error {
	keys := make([]string, 0, len(expected))
	for key := range expected {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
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

// HasApplicableThreshold reports whether a public bar applies to both the
// requested workload and its evidence.
func HasApplicableThreshold(tr core.TestRequirement, res core.TestResult) bool {
	for _, bar := range tr.Bars {
		if bar.Value != nil && VerifyParams(bar.When, tr.Params) == nil && VerifyParams(bar.When, res.ObservedParams) == nil {
			return true
		}
	}
	return false
}

// A fast metric from a failed/incomplete workload cannot earn a passing SLA or
// check. Keep report-only skips and already failing verdicts intact.
func guardNative(vs []core.Verdict, native core.Outcome) []core.Verdict {
	if native == "" || native == core.OutcomePass {
		return vs
	}
	for i := range vs {
		if vs[i].Outcome == core.OutcomePass {
			vs[i].Outcome = native
			if !native.Valid() {
				vs[i].Outcome = core.OutcomeError
			}
			vs[i].Reason = "workload did not complete successfully: " + string(native)
		}
	}
	return vs
}
