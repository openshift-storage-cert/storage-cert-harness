// Package example is the reference tool integration. Copy this package to add a
// real tool: implement the stage adapters you need, declare the tool's released
// image and the test ids it Provides, and register it in init(). The default smoke test runs offline.
//
// Bag contract (see decisions/0003):
//   - provisioner writes  "namespace" (string)
//   - runner       writes "job"       (string), reads "namespace"
//   - runner writes "synthetic_results" ([]byte); collector reads it when present
//   - teardown     reads  "namespace"
package example

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"math"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/registry"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/stages"
)

// sampleResults stands in for output a real Runner's image would produce and a
// LogCollector would fetch from the cluster.
//
//go:embed testdata/sample-results.json
var sampleResults []byte

func init() {
	registry.Register(stages.ToolIntegration{
		Name:               "example",
		WorkloadNamespaces: func(tr core.TestRequirement, id string) ([]string, error) { return []string{"example-" + id}, nil },
		LiveCluster:        liveCluster,
		Image:              "quay.io/example/harness-example:latest",                   // overridable; fallback Containerfile only if no upstream image
		Provides:           []string{"EX-001", "EX-002", "EX-003", "EX-004", "EX-006"}, // TR ids this integration runs
		Preflight:          preflight{},
		Provisioner:        provisioner{},
		Runner:             runner{},
		LogCollector:       collector{},
		ResultParser:       parser{},
		Teardown:           teardown{},
		ParallelSafe:       true, // offline demo tool; safe to overlap
	})
}

type preflight struct{}

func (preflight) Check(_ context.Context, rc *core.RunCtx, _ *core.Bag, _ []core.TestRequirement) ([]core.Finding, error) {
	rc.Logger.Debug("example: preflight ok")
	return []core.Finding{{Level: core.FindingLevelInfo, Message: "example integration ready"}}, nil
}

type provisioner struct{}

func (provisioner) Provision(ctx context.Context, rc *core.RunCtx, bag *core.Bag, trs []core.TestRequirement) error {
	if len(trs) == 1 {
		if kc, live := liveCluster(trs[0]); live {
			hold, _ := trs[0].Params["cleanup_hold"].(bool)
			return provisionCleanup(ctx, rc, bag, kc, hold)
		}
	}
	ns := "example-" + rc.RunID
	bag.Set("namespace", ns)
	rc.Logger.Debug("example: provisioned", "namespace", ns)
	return nil
}

type runner struct{}

func (runner) Run(_ context.Context, rc *core.RunCtx, bag *core.Bag, trs []core.TestRequirement) (stages.RunHandle, error) {
	for _, tr := range trs {
		if tr.ID != "EX-006" {
			continue
		}
		value, err := sampleValue(tr.Params["sample_value"])
		if err != nil {
			return stages.RunHandle{}, fmt.Errorf("EX-006 sample_value: %w", err)
		}
		var results rawResults
		if err := json.Unmarshal(sampleResults, &results); err != nil {
			return stages.RunHandle{}, fmt.Errorf("example: read sample results: %w", err)
		}
		results.Tests = append(results.Tests, rawTest{TR: tr.ID, Metrics: []core.Metric{{Name: "sample_value", Value: value, Unit: "count"}}})
		data, err := json.Marshal(results)
		if err != nil {
			return stages.RunHandle{}, fmt.Errorf("example: encode sample results: %w", err)
		}
		bag.Set("synthetic_results", data)
	}
	ns, _ := core.GetAs[string](bag, "namespace")
	job := "example-job-" + rc.RunID
	bag.Set("job", job)
	rc.Logger.Debug("example: launched", "namespace", ns, "job", job)
	// A real runner would create a Job from ToolIntegration.Image here.
	return stages.RunHandle{ID: job}, nil
}

type collector struct{}

func (collector) Collect(_ context.Context, _ *core.RunCtx, bag *core.Bag, h stages.RunHandle) (core.LogBundle, error) {
	// A real collector would fetch pod logs / artifacts for h.ID.
	data := sampleResults
	if synthetic, ok := core.GetAs[[]byte](bag, "synthetic_results"); ok {
		data = synthetic
	}
	return core.LogBundle{
		Refs: []string{h.ID},
		Data: map[string][]byte{"results.json": data},
	}, nil
}

type parser struct{}

func (parser) Parse(_ context.Context, _ *core.RunCtx, _ *core.Bag, logs core.LogBundle) ([]core.TestResult, error) {
	return ParseResults(logs.Data["results.json"])
}

type teardown struct{}

func (teardown) Teardown(ctx context.Context, rc *core.RunCtx, bag *core.Bag) error {
	if fixture, ok := core.GetAs[cleanupFixture](bag, "cleanup_fixture"); ok {
		return fixture.remove(ctx)
	}
	if ns, ok := core.GetAs[string](bag, "namespace"); ok {
		rc.Logger.Debug("example: torn down", "namespace", ns)
	}
	return nil
}

// rawResults is the on-disk shape the example tool emits. Results are keyed by
// TR id; a TR carries measured Metrics (for sla scoring) and/or Checks (checkID
// -> native outcome, for capability/suite/scenario checks). See decisions/0006.
type rawResults struct {
	Tests []rawTest `json:"tests"`
}

type rawTest struct {
	TR      string                  `json:"tr"`
	Metrics []core.Metric           `json:"metrics,omitempty"`
	Checks  map[string]core.Outcome `json:"checks,omitempty"`
	Native  core.Outcome            `json:"native,omitempty"`
}

func sampleValue(value any) (float64, error) {
	var n float64
	switch v := value.(type) {
	case int:
		n = float64(v)
	case int64:
		n = float64(v)
	case float64:
		n = v
	default:
		return 0, fmt.Errorf("must be a number, got %T", value)
	}
	if math.IsInf(n, 0) || math.IsNaN(n) {
		return 0, fmt.Errorf("must be finite")
	}
	return n, nil
}

// ParseResults converts the example tool's JSON output into normalized results.
// It is exported so it can be unit-tested against fixtures with no cluster —
// the pattern every tool's ResultParser should follow.
func ParseResults(data []byte) ([]core.TestResult, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("example: empty results payload")
	}
	var rr rawResults
	if err := json.Unmarshal(data, &rr); err != nil {
		return nil, fmt.Errorf("example: parse results: %w", err)
	}
	out := make([]core.TestResult, 0, len(rr.Tests))
	for _, t := range rr.Tests {
		out = append(out, core.TestResult{
			TRID:    t.TR,
			Metrics: t.Metrics,
			Checks:  t.Checks,
			Native:  t.Native,
		})
	}
	return out, nil
}
