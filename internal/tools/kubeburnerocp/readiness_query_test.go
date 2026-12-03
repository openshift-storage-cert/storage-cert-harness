package kubeburnerocp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestReadinessLargeVMList(t *testing.T) {
	api := newFixtureAPI(t)
	template := api.lists["virtualmachines"][0]
	api.lists["virtualmachines"] = nil
	first32 := 0
	for i := range 50 {
		var vm map[string]any
		if err := json.Unmarshal(template, &vm); err != nil {
			t.Fatal(err)
		}
		meta := vm["metadata"].(map[string]any)
		meta["annotations"] = map[string]string{"padding": strings.Repeat("x", 34<<10)}
		if i != 31 { // The blocked disk is at the end of the old first page.
			meta["name"], meta["uid"] = fmt.Sprintf("ready-%d", i), fmt.Sprintf("vm-ready-%d", i)
			delete(vm, "spec")
			vm["status"] = map[string]any{"conditions": []any{map[string]string{"type": "Ready", "status": "True"}}}
		}
		raw, err := json.Marshal(vm)
		if err != nil {
			t.Fatal(err)
		}
		api.lists["virtualmachines"] = append(api.lists["virtualmachines"], raw)
		if i < 32 {
			first32 += len(raw)
		}
	}
	s, e := sampleFixture(t, api, "", childProgress{RunID: api.runID})
	if first32 <= maxPageBytes || e != nil || s == nil || len(s.Errors) != 0 || s.VMs != 50 || s.ReadyVMs != 49 || s.InputBytes > maxSampleBytes {
		t.Fatalf("first 32 VMs: %d bytes, sample: %+v, identity: %+v", first32, s, e)
	}
	d := readinessDiagnostic{First: map[string]blocker{}}
	d.retain(s, nil)
	if d.First["Warning"].UID != "current-pvc" {
		t.Fatalf("blocked disk Warning missing: %+v", d.First)
	}
}

func TestReadinessRetriesOversizedContinuation(t *testing.T) {
	var positions, visited []string
	charged := 0
	get := func(_ context.Context, request string, limit int) ([]byte, int, error) {
		u, err := url.ParseRequestURI(request)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		positions = append(positions, q.Get("continue"))
		var page string
		switch {
		case q.Get("continue") == "":
			page = `{"metadata":{"continue":"next"},"items":[{"metadata":{"uid":"first"}}]}`
		case q.Get("limit") != "1":
			charged += limit
			return nil, limit, errResponseLimit
		default:
			page = `{"items":[{"metadata":{"uid":"blocked"}}]}`
		}
		charged += len(page)
		return []byte(page), len(page), nil
	}
	used, err := vmQuery.list(t.Context(), get, "benchmark", "watcher", 2*maxPageBytes, func(o *apiObject) {
		visited = append(visited, o.Metadata.UID)
	})
	if err != nil || used != charged || used < maxPageBytes || used > 2*maxPageBytes ||
		!slices.Equal(positions, []string{"", "next", "next"}) || !slices.Equal(visited, []string{"first", "blocked"}) {
		t.Fatalf("positions=%v visited=%v used=%d charged=%d err=%v", positions, visited, used, charged, err)
	}
}

func TestReadinessReservesTimeForWarningsAndPods(t *testing.T) {
	for _, tc := range []struct{ name, slowResource, slowField, wantUID string }{
		{"slow inventory VMI list", "virtualmachineinstances", "", "importer"},
		{"slow pending pod list", "pods", "status.phase!=Running,status.phase!=Succeeded", "current-pvc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFixtureAPI(t)
			if tc.wantUID == "importer" {
				api.lists["events"] = api.lists["events"][1:2] // only the pod's Warning
				// The targeted VM has no disk. The importer belongs to the
				// other VM and needs the broad DV and PVC reads to resolve.
				api.lists["virtualmachines"] = append(api.lists["virtualmachines"], json.RawMessage(`{"metadata":{"name":"aaa","uid":"another-vm","namespace":"virt-migration","labels":{"kube-burner.io/uuid":"benchmark","kube-burner.io/runid":"watcher","kube-burner.io/job":"create-migrating-vms"}}}`))
			}
			get := func(ctx context.Context, request string, limit int) ([]byte, int, error) {
				u, _ := url.ParseRequestURI(request)
				if path.Base(u.Path) == tc.slowResource && u.Query().Get("fieldSelector") == tc.slowField {
					<-ctx.Done()
					return nil, 0, ctx.Err()
				}
				return api.read(ctx, request, limit)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 400*time.Millisecond)
			defer cancel()
			s, e := captureReadiness(ctx, get, api.uuid, "", childProgress{RunID: api.runID})
			key := strings.TrimSpace(tc.slowResource + " " + tc.slowField)
			if e != nil || s == nil || s.Errors[key] != context.DeadlineExceeded.Error() || api.namespaceReads != 2 {
				t.Fatalf("slow query or closing namespace check: %+v %+v", s, e)
			}
			d := readinessDiagnostic{First: map[string]blocker{}}
			d.retain(s, nil)
			if d.Partial != s || d.First["Warning"].UID != tc.wantUID {
				t.Fatalf("partial sample lost the Warning: %+v, queries: %v", d.First, s.Errors)
			}
		})
	}
}
