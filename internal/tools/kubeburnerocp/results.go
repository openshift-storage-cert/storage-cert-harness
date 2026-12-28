package kubeburnerocp

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

const (
	migrateJobName        = "migrate-vms"
	pvcBoundCheck         = "pvc-1000-bound"
	virtParallelCheck     = "parallel-lifecycle-20"
	virtParallelMetric    = "lifecycle_completion_time"
	virtParallelJobPrefix = "virt-parallel-"
)

func mapPVCDensityResults(summaries []jobSummary, data map[string][]byte, result *core.TestResult) error {
	for _, s := range summaries {
		if s.JobConfig.Name != WorkloadPVCDensity {
			continue
		}
		// A successful, verified job waits for every requested PVC to be ready.
		outcome := core.OutcomeFail
		if s.Passed && s.ExecutionErrors == "" && s.JobConfig.JobIterations > 0 &&
			s.JobConfig.WaitWhenFinished && s.JobConfig.VerifyObjects && s.JobConfig.ErrorOnVerify {
			outcome = core.OutcomePass
		}
		result.Checks[pvcBoundCheck] = outcome
		if outcome == core.OutcomeFail {
			result.Native = core.OutcomeFail
		}
		result.ObservedParams = map[string]any{"iterations": s.JobConfig.JobIterations}
		result.Metrics = append(result.Metrics,
			core.Metric{Name: "pvc_requested_count", Value: float64(s.JobConfig.JobIterations), Unit: "count"})
		break
	}
	for name, blob := range data {
		if !strings.Contains(name, "Quantiles") {
			continue
		}
		var quants []latencyQuantile
		if err := json.Unmarshal(blob, &quants); err != nil {
			continue
		}
		for _, q := range quants {
			if q.MetricName == "pvcLatencyQuantilesMeasurement" && q.QuantileName == "Bound" && q.JobName == WorkloadPVCDensity {
				result.Metrics = append(result.Metrics,
					core.Metric{Name: "pvc_bind_latency", Value: q.P99, Unit: "ms", Percentile: "p99"})
			}
		}
	}
	return nil
}

func mapVirtMigrationResults(summaries []jobSummary, data map[string][]byte, result *core.TestResult) error {
	for _, s := range summaries {
		if s.JobConfig.Name != migrateJobName {
			continue
		}
		perIteration, _ := strconv.Atoi(s.WorkloadFlags["iterationVms"])
		iterations, _ := strconv.Atoi(s.WorkloadFlags["iterations"])
		result.Metrics = append(result.Metrics,
			core.Metric{Name: "total_migration_duration", Value: s.ElapsedTime, Unit: "s"})
		result.ObservedParams = map[string]any{"concurrency": s.JobConfig.QPS, "iteration_vms": perIteration, "iterations": iterations}
		if !everyVMMigratedOnce(s, data, perIteration, iterations) && result.Native != core.OutcomeFail {
			result.Native = core.OutcomeError
			result.Checks["jobs_passed"] = core.OutcomeError
		}
		break
	}
	return nil
}

// everyVMMigratedOnce needs individual samples: quantiles, or a job over an empty selector, cannot prove scale.
func everyVMMigratedOnce(s jobSummary, data map[string][]byte, perIteration, iterations int) bool {
	expected, err := virtParallelTotal(perIteration, 0, iterations)
	if err != nil || s.JobConfig.QPS != float64(expected) || s.JobConfig.Burst < expected {
		return false
	}
	samples, err := readLifecycleSamples(data, migrateJobName, "vmimLatencyMeasurement", s.UUID)
	if err != nil {
		return false
	}
	migrations := map[string]string{}
	for _, sample := range samples {
		if sample.MigrationName == "" || sample.SucceededLatency == nil || *sample.SucceededLatency < 0 {
			return false
		}
		vm := sample.Namespace + "/" + sample.VMIName
		if previous, seen := migrations[vm]; seen && previous != sample.MigrationName {
			return false
		}
		migrations[vm] = sample.MigrationName
	}
	return len(migrations) == expected
}

// mapVirtParallelResults maps the results of the virt-parallel workload to the test result.
// It calculates the total lifecycle duration and verifies every VM completed the lifecycle.
func mapVirtParallelResults(summaries []jobSummary, data map[string][]byte, result *core.TestResult) error {
	var lifecycleSeconds float64
	for _, s := range summaries {
		if s.JobConfig.Name != "virt-parallel-start-fresh" && strings.HasPrefix(s.JobConfig.Name, virtParallelJobPrefix) {
			lifecycleSeconds += s.ElapsedTime
		}
	}
	if lifecycleSeconds > 0 {
		result.Metrics = append(result.Metrics, core.Metric{Name: virtParallelMetric, Value: lifecycleSeconds, Unit: "s"})
	}
	evidence := verifyTRVirt019Lifecycle(summaries, data)
	result.ObservedParams = map[string]any{"vms": evidence.InitialVMs}
	if result.Native == core.OutcomeFail && evidence.Outcome == core.OutcomePass {
		evidence.Outcome = core.OutcomeFail
		evidence.Reason = "one or more kube-burner jobs failed"
	}
	result.Native = evidence.Outcome
	result.Checks[virtParallelCheck] = evidence.Outcome
	result.Metrics = append(result.Metrics,
		core.Metric{Name: "migration_expected_count", Value: float64(evidence.Expected), Unit: "count"},
		core.Metric{Name: "migration_completed_count", Value: float64(evidence.Completed), Unit: "count"})
	result.Raw, _ = json.Marshal(evidence)
	return nil
}
