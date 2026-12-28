package kubeburnerocp

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/grader"
)

type virtParallelEvaluator struct{}

// populationEvaluator requires the run to match the plan on each of the workload's scale params.
type populationEvaluator struct {
	workload    string
	scaleParams []string
}

func (e populationEvaluator) Evaluate(_ context.Context, tr core.TestRequirement, res core.TestResult) ([]core.Verdict, error) {
	p, _, err := Params{Workload: e.workload, Raw: tr.Params}.normalized()
	if err != nil {
		return nil, err
	}
	expected := map[string]any{}
	for _, key := range e.scaleParams {
		expected[key] = p.Raw[key]
	}
	if err := grader.VerifyParams(expected, res.ObservedParams); err != nil {
		return nil, err
	}
	return append(grader.GradeSLAs(tr, res), grader.GradeScaledChecks(tr, res)...), nil
}

func (virtParallelEvaluator) Evaluate(_ context.Context, tr core.TestRequirement, res core.TestResult) ([]core.Verdict, error) {
	var raw struct {
		Lifecycle *virtParallelEvidence `json:"lifecycle"`
		Error     string                `json:"error"`
	}
	outcome := res.Checks[virtParallelCheck]
	reason := "missing lifecycle evidence"
	expected, actual := "", ""
	if json.Unmarshal(res.Raw, &raw) != nil || raw.Lifecycle == nil {
		outcome = core.OutcomeError
		if raw.Error != "" {
			reason = raw.Error
		}
	} else {
		e := raw.Lifecycle
		reason = e.Reason
		expected = fmt.Sprintf("%d distinct VM migrations", e.Expected)
		actual = fmt.Sprintf("%d distinct VM migrations", e.Completed)
		p, err := virtParallelParams(tr.Params)
		if err != nil {
			outcome = core.OutcomeError
			reason = err.Error()
		} else {
			initial, _ := core.AsInt(p["initial_vms"])
			increment, _ := core.AsInt(p["increment"])
			iterations, _ := core.AsInt(p["max_iterations"])
			total, totalErr := virtParallelTotal(initial, increment, iterations)
			if totalErr != nil {
				return nil, totalErr
			}
			expected = fmt.Sprintf("%d distinct VM migrations", total)
			if initial != e.InitialVMs || increment != e.Increment || iterations != e.Iterations {
				outcome = core.OutcomeError
				reason = "lifecycle workload size does not match the effective plan/catalog parameters"
			}
		}
	}
	if outcome == core.OutcomeError {
		res.Native = core.OutcomeError
	}
	if outcome == core.OutcomePass && !grader.HasApplicableThreshold(tr, res) {
		outcome = core.OutcomeSkip
		reason = grader.NoScaleBarReason
	}
	vs := grader.GradeSLAs(tr, res)
	checks := grader.GradeChecks(tr, res)
	found := false
	for i := range checks {
		if checks[i].Item == "check:"+virtParallelCheck {
			checks[i].Outcome = outcome
			checks[i].Reason = reason
			checks[i].Expected = expected
			checks[i].Actual = actual
			found = true
		}
	}
	vs = append(vs, checks...)
	if !found {
		vs = append(vs, core.Verdict{TR: tr.ID, Item: "check:" + virtParallelCheck, Outcome: outcome, Reason: reason, Expected: expected, Actual: actual})
	}
	return vs, nil
}
