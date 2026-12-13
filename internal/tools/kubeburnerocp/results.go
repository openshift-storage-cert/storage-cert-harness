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
	pvcBoundCheckCount    = 1000
	virtParallelCheck     = "parallel-lifecycle-20"
	virtParallelMetric    = "lifecycle_completion_time"
	virtParallelJobPrefix = "virt-parallel-"
	virtParallelCheckVMs  = 20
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
		if outcome == core.OutcomePass && s.JobConfig.JobIterations != pvcBoundCheckCount {
			result.Checks[pvcBoundCheck] = core.OutcomeSkip
		}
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
		if s.JobConfig.Name == migrateJobName {
			result.Metrics = append(result.Metrics,
				core.Metric{Name: "total_migration_duration", Value: s.ElapsedTime, Unit: "s"})
			count, _ := strconv.Atoi(s.WorkloadFlags["iterationVms"])
			iterations, _ := strconv.Atoi(s.WorkloadFlags["iterations"])
			result.ObservedParams = map[string]any{"concurrency": s.JobConfig.QPS, "iteration_vms": count, "iterations": iterations}
			// A quantile or successful job over an empty selector cannot prove scale.
			samples, err := readLifecycleSamples(data, migrateJobName, "vmimLatencyMeasurement", s.UUID)
			completed := map[string]bool{}
			events := map[string]map[string]bool{}
			for _, sample := range samples {
				if sample.MigrationName != "" && sample.SucceededLatency != nil && *sample.SucceededLatency >= 0 {
					vm := sample.Namespace + "/" + sample.VMIName
					completed[vm] = true
					if events[vm] == nil {
						events[vm] = map[string]bool{}
					}
					events[vm][sample.MigrationName] = true
				}
			}
			expected, countErr := virtParallelTotal(count, 0, iterations)
			complete := err == nil && countErr == nil && len(completed) == expected && s.JobConfig.QPS == float64(expected) && s.JobConfig.Burst >= expected
			for _, migrations := range events {
				if len(migrations) != 1 {
					complete = false
				}
			}
			if !complete {
				result.Native = core.OutcomeError
				result.Checks["jobs_passed"] = core.OutcomeError
			}
			break
		}
	}
	return nil
}

// mapVirtParallelResults maps the results of the virt-parallel workload to the test result.
// It checks if the workload reached the required scale and calculates the total lifecycle duration.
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
	// Report successful runs at other scales as skips for the 20-VM check.
	if evidence.Outcome == core.OutcomePass && !virtParallelReachesCheckScale(summaries) {
		result.Checks[virtParallelCheck] = core.OutcomeSkip
	} else {
		result.Checks[virtParallelCheck] = evidence.Outcome
	}
	result.Metrics = append(result.Metrics,
		core.Metric{Name: "migration_expected_count", Value: float64(evidence.Expected), Unit: "count"},
		core.Metric{Name: "migration_completed_count", Value: float64(evidence.Completed), Unit: "count"})
	result.Raw, _ = json.Marshal(evidence)
	return nil
}

// virtParallelReachesCheckScale determines if the virt-parallel workload reached the scale required for the check.
func virtParallelReachesCheckScale(summaries []jobSummary) bool {
	for _, summary := range summaries {
		initialVMS, err := strconv.Atoi(summary.WorkloadFlags["initialVms"])
		if err != nil {
			continue
		}
		increment, _ := strconv.Atoi(summary.WorkloadFlags["increment"])
		iterations, _ := strconv.Atoi(summary.WorkloadFlags["maxIterations"])
		if iterations < 1 {
			iterations = 1
		}
		if initialVMS == virtParallelCheckVMs && (increment == 0 || iterations == 1) {
			return true
		}
	}
	return false
}
