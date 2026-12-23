package report

import (
	"bytes"
	"strings"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
)

func TestCleanupExportsAndMerge(t *testing.T) {
	first := core.CleanupResources{TR: "TR-A", ExecutionID: "first", Status: core.CleanupStatusTimeout, NotDeleted: []core.Resource{{Kind: "PersistentVolume", Name: "leftover", UID: "pv-uid"}}, Unknown: []string{"watch failed"}}
	second := core.CleanupResources{TR: "TR-A", ExecutionID: "second", Status: core.CleanupStatusDeleted}
	merged, err := Merge(core.Report{Cleanup: []core.CleanupResources{first}}, core.Report{Cleanup: []core.CleanupResources{second}})
	if err != nil || len(merged.Cleanup) != 2 {
		t.Fatalf("cleanup merge: %+v, %v", merged.Cleanup, err)
	}
	for _, exporter := range []Exporter{JSONExporter{}, MarkdownExporter{}, HTMLExporter{}, JUnitExporter{}, JUnitExporter{FlatVerdicts: true}} {
		var out bytes.Buffer
		if err := exporter.Export(&out, merged); err != nil {
			t.Fatalf("%s: %v", exporter.Format(), err)
		}
		for _, value := range []string{"first", "second", "leftover", "watch failed"} {
			if !strings.Contains(out.String(), value) {
				t.Errorf("%s did not contain %q: %s", exporter.Format(), value, out.String())
			}
		}
	}
	first.Status = core.CleanupStatusDeleted
	merged, err = Merge(merged, core.Report{Cleanup: []core.CleanupResources{first}})
	if err != nil || len(merged.Cleanup) != 2 || merged.Cleanup[0].Status != core.CleanupStatusDeleted {
		t.Fatalf("cleanup replacement: %+v, %v", merged.Cleanup, err)
	}
}
