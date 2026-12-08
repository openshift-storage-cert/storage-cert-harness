package kubeburnerocp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/clustercheck"
)

const (
	nsPath         = "/api/v1/namespaces/" + WorkloadVirtMigration
	maxPageBytes   = 1 << 20
	maxSampleBytes = 12 << 20
	identityBytes  = 64 << 10
)

type identityError struct {
	ObservedAt    time.Time `json:"observed_at"`
	ObservedUID   string    `json:"observed_uid,omitempty"`
	ExpectedUID   string    `json:"expected_namespace_uid,omitempty"`
	ExpectedRunID string    `json:"expected_runid"`
	Reason        string    `json:"reason"`
}

type readinessSample struct {
	ObservedAt   time.Time      `json:"observed_at"`
	NamespaceUID string         `json:"namespace_uid"`
	Subphase     string         `json:"subphase"`
	DueVMs       *int           `json:"due_vms"`
	VMs          int            `json:"observed_vms"`
	ReadyVMs     int            `json:"ready_vms"`
	Objects      []*resourceRow `json:"objects,omitempty"`
	Omitted      map[string]int `json:"omitted_rows,omitempty"`
	// Each entry indicates an incomplete list. Counts for that read are lower bounds.
	Errors     map[string]string `json:"incomplete_queries,omitempty"`
	InputBytes int               `json:"input_bytes"`
}

// readPage returns only classified errors and charges all buffered stdout and
// stderr to the sample, including failed pages.
type readPage func(context.Context, string, int) ([]byte, int, error)

var errResponseLimit = errors.New("response byte limit")

type cappedBuffer struct {
	buf      bytes.Buffer
	limit    int
	cancel   context.CancelFunc
	exceeded bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	n := min(len(p), b.limit-b.buf.Len())
	_, _ = b.buf.Write(p[:n])
	if n != len(p) {
		b.exceeded = true
		b.cancel()
		return n, errResponseLimit
	}
	return n, nil
}

func kubeReadPage(ctx context.Context, path string, limit int) ([]byte, int, error) {
	cli := clustercheck.KubeCLI()
	if cli == "" {
		return nil, 0, errors.New("cluster CLI unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// Each raw GET fetches a single API page. "get -o json" would aggregate
	// all chunks inside oc/kubectl before its caller could enforce a limit.
	cmd := exec.CommandContext(ctx, cli, "get", "--raw", path) // #nosec G204 -- fixed API paths and URL-encoded selectors.
	cmd.WaitDelay = 50 * time.Millisecond
	errLimit := min(limit/8, 4096)
	stdout := cappedBuffer{limit: limit - errLimit, cancel: cancel}
	stderr := cappedBuffer{limit: errLimit, cancel: cancel}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	n := stdout.buf.Len() + stderr.buf.Len()
	switch {
	case stdout.exceeded || stderr.exceeded:
		return nil, n, errResponseLimit
	case ctx.Err() != nil:
		return nil, n, ctx.Err()
	case err != nil:
		return nil, n, errors.New(apiErrorReason(stderr.buf.String()))
	}
	return stdout.buf.Bytes(), n, nil
}

func apiErrorReason(s string) string {
	lower := strings.ToLower(s)
	for _, reason := range []string{"Forbidden", "Unauthorized", "NotFound", "TooManyRequests", "Timeout"} {
		if strings.Contains(lower, strings.ToLower(reason)) {
			return reason
		}
	}
	if strings.Contains(lower, "not found") || strings.Contains(lower, "could not find the requested resource") {
		return "NotFound"
	}
	return "API request failed"
}

func namespaceIdentity(ctx context.Context, get readPage, uuid, runID, pinnedUID string) (string, int, *identityError) {
	data, n, err := get(ctx, nsPath, identityBytes)
	var ns apiObject
	var reason string
	switch {
	case err != nil:
		reason = err.Error()
	case json.Unmarshal(data, &ns) != nil:
		reason = "invalid namespace response"
	default:
		m := ns.Metadata
		switch {
		case m.Name != WorkloadVirtMigration || identifier(m.UID) == "":
			reason = "namespace identity missing"
		case m.Labels[labelPrefix+"test-name"] != WorkloadVirtMigration || m.Labels[labelPrefix+"uuid"] != uuid || m.Labels[labelPrefix+"runid"] != runID:
			reason = "namespace labels do not match attempt"
		case pinnedUID != "" && pinnedUID != m.UID:
			reason = "namespace UID changed"
		default:
			return m.UID, n, nil
		}
	}
	uid := identifier(ns.Metadata.UID)
	return uid, n, &identityError{ObservedAt: time.Now().UTC(), ObservedUID: uid, ExpectedUID: pinnedUID, ExpectedRunID: runID, Reason: reason}
}

type resourceQuery struct {
	kind, prefix, resource, fieldSelector string
}

// CRDs have no portable readiness field selector. Restrict VMs by all three
// attempt labels. Read warnings and pending/failed pods before scanning healthy
// pods, and give each list its own page and byte quota.
var (
	vmQuery  = resourceQuery{vmKind, "/apis/kubevirt.io/v1", "virtualmachines", ""}
	vmiQuery = resourceQuery{vmiKind, "/apis/kubevirt.io/v1", "virtualmachineinstances", ""}
	dvQuery  = resourceQuery{dvKind, "/apis/cdi.kubevirt.io/v1beta1", "datavolumes", ""}
	pvcQuery = resourceQuery{pvcKind, "/api/v1", "persistentvolumeclaims", ""}
)

var priorityQueries = []resourceQuery{
	vmQuery,
	{podKind, "/api/v1", "pods", "status.phase!=Running,status.phase!=Succeeded"},
	{eventKind, "/api/v1", "events", "type=Warning"},
}

var inventoryQueries = []resourceQuery{
	vmiQuery, dvQuery, pvcQuery,
	{eventKind, "/api/v1", "events", "reason=WaitForFirstConsumer"},
	{podKind, "/api/v1", "pods", "status.phase=Running"},
	{podKind, "/api/v1", "pods", "status.phase=Succeeded"},
}

// Return complete pages even if a later one is denied, truncated or times out.
func (q resourceQuery) list(ctx context.Context, get readPage, uuid, runID string, budget int, visit func(*apiObject)) (int, error) {
	pageSize := 32
	params := url.Values{}
	if q.kind == vmKind {
		// VM templates and annotations can be large even in a 50-VM run.
		pageSize = 8
		params.Set("labelSelector", labelPrefix+"uuid="+uuid+","+labelPrefix+"runid="+runID+","+labelPrefix+"job="+createJob)
	}
	if q.fieldSelector != "" {
		params.Set("fieldSelector", q.fieldSelector)
	}
	path := q.prefix + "/namespaces/" + WorkloadVirtMigration + "/" + q.resource + "?"
	used := 0
	for range 32 {
		if err := ctx.Err(); err != nil {
			return used, err
		}
		limit := min(maxPageBytes, budget-used)
		if limit <= 0 {
			return used, errors.New("input byte limit")
		}
		params.Set("limit", strconv.Itoa(pageSize))
		data, n, err := get(ctx, path+params.Encode(), limit)
		used += n
		if errors.Is(err, errResponseLimit) && pageSize > 1 && used < budget {
			// At most one full response now fits in the per-list byte budget.
			// Retry this continuation position at the smallest page size.
			pageSize = 1
			continue
		}
		if err != nil {
			return used, err
		}
		var page struct {
			Metadata struct{ Continue string }
			Items    []apiObject
		}
		if json.Unmarshal(data, &page) != nil || page.Items == nil {
			return used, errors.New("invalid list response")
		}
		for i := range page.Items {
			visit(&page.Items[i])
		}
		if page.Metadata.Continue == "" {
			return used, nil
		}
		params.Set("continue", page.Metadata.Continue)
	}
	return used, errors.New("page limit")
}

// The caller gives the entire operation one deadline. Keep time and bytes for
// the closing namespace read even if a resource list is slow or oversized.
func captureReadiness(ctx context.Context, get readPage, uuid, pinnedUID string, child childProgress) (*readinessSample, *identityError) {
	if child.RunID == "" {
		return nil, &identityError{ObservedAt: time.Now().UTC(), Reason: "watcher runid unavailable"}
	}
	uid, used, identityErr := namespaceIdentity(ctx, get, uuid, child.RunID, pinnedUID)
	if identityErr != nil {
		return nil, identityErr
	}
	s := &readinessSample{ObservedAt: time.Now().UTC(), NamespaceUID: uid, Subphase: child.Subphase, DueVMs: child.DueVMs,
		Omitted: map[string]int{}, Errors: map[string]string{}, InputBytes: used}
	deadline, _ := ctx.Deadline()
	listDeadline := deadline.Add(-min(5*time.Second, time.Until(deadline)/5))
	listCtx, cancel := context.WithDeadline(ctx, listDeadline)
	defer cancel()
	g := newReadinessGraph()
	// Pending pods and Warnings are read early. Join them only after their
	// owners, consumed claims and involved-object UIDs have been checked.
	var pods, events []*apiObject
	// Allow time for each priority query, up to four targeted reads (VMI, DV,
	// PVC and its events), and the broad inventory. Fast reads release their
	// unused time to the next request.
	shares := len(priorityQueries) + 4 + 1
	read := func(q resourceQuery) {
		ctx, cancel := context.WithTimeout(listCtx, time.Until(listDeadline)/time.Duration(shares))
		defer cancel()
		shares--
		limit := min(2*maxPageBytes, maxSampleBytes-s.InputBytes-identityBytes)
		n, err := q.list(ctx, get, uuid, child.RunID, limit, func(o *apiObject) {
			switch q.kind {
			case podKind:
				pods = append(pods, o)
			case eventKind:
				events = append(events, o)
			default:
				g.include(q.kind, uuid, child.RunID, o)
			}
		})
		s.InputBytes += n
		if err != nil {
			key := strings.TrimSpace(q.resource + " " + q.fieldSelector)
			s.Errors[key] = err.Error()
		}
	}
	for _, q := range priorityQueries {
		read(q)
	}
	g.readBlockedDisk(read)
	// A slow VMI list must also leave time to resolve buffered pods belonging
	// to a different VM or disk through the DV and PVC lists.
	shares = len(inventoryQueries)
	for _, q := range inventoryQueries {
		read(q)
	}
	_, n, identityErr := namespaceIdentity(ctx, get, uuid, child.RunID, uid)
	if identityErr != nil {
		return nil, identityErr
	}
	s.InputBytes += n
	for _, pod := range pods {
		g.include(podKind, uuid, child.RunID, pod)
	}
	for _, event := range events {
		g.include(eventKind, uuid, child.RunID, event)
	}
	g.snapshot(s)
	return s, nil
}

// The VMI shares the VM name. A DV can name a different backing claim.
// Validate owner UIDs and disk references on these targeted reads too.
func (g *readinessGraph) readBlockedDisk(read func(resourceQuery)) {
	vm := g.blockedVM()
	if vm == nil {
		return
	}
	byName := func(q resourceQuery, name string) {
		q.fieldSelector = "metadata.name=" + name
		read(q)
	}
	byName(vmiQuery, vm.Name)
	if len(vm.Disks) == 0 {
		return
	}
	disk := vm.Disks[0]
	name := disk.Name
	if disk.Kind == dvKind {
		byName(dvQuery, name)
		dv := g.byName[resourceName{dvKind, name}]
		if dv == nil {
			return
		}
		name = dv.ClaimName
	}
	byName(pvcQuery, name)
	if pvc := g.byName[resourceName{pvcKind, name}]; pvc != nil {
		read(resourceQuery{eventKind, "/api/v1", "events", "involvedObject.uid=" + pvc.UID})
	}
}
