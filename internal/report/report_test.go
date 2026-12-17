package report

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

func TestResourceCleanupReport(t *testing.T) {
	excluded := core.CleanupExclusion{
		Resource: core.Resource{Kind: "Pod", Namespace: "default", Name: "ssh-test-pod", UID: "helper-uid"},
		Reason:   "Shared | Virtbench helper",
	}
	r := core.Report{Resources: []core.CleanupResources{{
		TR: "TR-1", ExecutionID: "exec-1", Status: core.CleanupStatusTimeout,
		NotDeleted:       []core.Resource{{Kind: "PersistentVolume", Name: "pv-a", UID: "uid-1"}},
		ExcludedFromWait: []core.CleanupExclusion{excluded},
		Unknown:          []string{"VolumeAttachment: permission denied"},
	}}}
	var md bytes.Buffer
	if err := WriteMarkdown(&md, r); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"## Resources", "#### Not deleted", "pv-a", "uid-1", "#### Excluded from cleanup wait", "ssh-test-pod", "Shared &#124; Virtbench helper", "#### Unknown", "VolumeAttachment: permission denied"} {
		if !strings.Contains(md.String(), want) {
			t.Fatalf("missing %q in report:\n%s", want, md.String())
		}
	}
	var out bytes.Buffer
	if err := WriteJSON(&out, r); err != nil {
		t.Fatal(err)
	}
	var decoded core.Report
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Resources) != 1 || len(decoded.Resources[0].NotDeleted) != 1 || len(decoded.Resources[0].Unknown) != 1 || decoded.Resources[0].NotDeleted[0].UID != "uid-1" || decoded.Resources[0].Unknown[0] != "VolumeAttachment: permission denied" {
		t.Fatalf("resource report JSON: %+v", decoded.Resources)
	}
	if ignored := decoded.Resources[0].ExcludedFromWait; len(ignored) != 1 || ignored[0] != excluded {
		t.Fatalf("excluded resources JSON: %+v", ignored)
	}
	if !strings.Contains(out.String(), `"excluded_from_wait"`) {
		t.Fatalf("missing excluded_from_wait in JSON: %s", out.String())
	}
}

func TestMergePreservesResourceAttempts(t *testing.T) {
	base := Build("run", "2.0", core.Provenance{}, nil)
	base.Resources = []core.CleanupResources{{TR: "TR-1", ExecutionID: "attempt-1", Status: "timeout"}}
	next := Build("run", "2.0", core.Provenance{}, nil)
	next.Resources = []core.CleanupResources{{TR: "TR-1", ExecutionID: "attempt-2", Status: "deleted"}}
	merged, err := Merge(base, next)
	if err != nil || len(merged.Resources) != 2 || merged.Resources[0].ExecutionID != "attempt-1" || merged.Resources[1].ExecutionID != "attempt-2" {
		t.Fatalf("merged resources = %+v, error = %v", merged.Resources, err)
	}
}

func v(level int, tr string, o core.Outcome) core.Verdict {
	return core.Verdict{TR: tr, Level: level, Item: "item", Outcome: o}
}

func TestBuildCertifiedLevel(t *testing.T) {
	cases := []struct {
		name     string
		verdicts []core.Verdict
		want     int
	}{
		// Today's reality: every TR is Level 2. An all-L2 pass must read as level 2,
		// not 0 (L1 is a separate external suite, not tested here).
		{"l2 only pass", []core.Verdict{v(2, "A", core.OutcomePass)}, 2},
		{"l2 fail", []core.Verdict{v(2, "A", core.OutcomeFail)}, 0},
		{"l2 pass, l3 fail", []core.Verdict{
			v(2, "B", core.OutcomePass), v(3, "C", core.OutcomeFail),
		}, 2},
		{"l2 error blocks", []core.Verdict{v(2, "A", core.OutcomeError)}, 0},
		{"l2 all skip is not earned", []core.Verdict{v(2, "A", core.OutcomeSkip)}, 0},
		{"untested lower level does not block", []core.Verdict{
			v(2, "A", core.OutcomeSkip), v(3, "B", core.OutcomePass),
		}, 3},
		{"l2 pass despite a skip sibling", []core.Verdict{
			v(2, "A", core.OutcomePass), v(2, "A", core.OutcomeSkip),
		}, 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := Build("run", "2.0", core.Provenance{}, c.verdicts)
			if r.Summary.CertifiedLevel != c.want {
				t.Fatalf("certified level = %d, want %d (levels=%+v)", r.Summary.CertifiedLevel, c.want, r.Levels)
			}
		})
	}
}

func TestMergeReplacesCleanupAttemptInCumulativeCheckpoints(t *testing.T) {
	first := core.CleanupResources{TR: "TR-1", ExecutionID: "attempt-1", Status: core.CleanupStatusTimeout}
	report := core.Report{Resources: []core.CleanupResources{first}}
	first.Status = core.CleanupStatusDeleted
	second := core.CleanupResources{TR: "TR-1", ExecutionID: "attempt-2", Status: core.CleanupStatusUnverified}
	next := core.Report{Resources: []core.CleanupResources{first, second}}
	for range 3 {
		var err error
		report, err = Merge(report, next)
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(report.Resources) != 2 || report.Resources[0].ExecutionID != first.ExecutionID ||
		report.Resources[0].Status != first.Status || report.Resources[1].ExecutionID != second.ExecutionID {
		t.Fatalf("merged attempts = %+v", report.Resources)
	}
}
