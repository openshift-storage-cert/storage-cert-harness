package kubeburner

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"k8s.io/apimachinery/pkg/util/validation"
)

func fakeNamespaceCLI(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$TEST_DIR/commands"
case "$1" in
  create)
    cat > "$TEST_DIR/namespace.json"
    if [ "${TEST_CREATE_MODE:-}" = collision ]; then
      echo 'Error from server (AlreadyExists): namespaces already exists' >&2
      exit 1
    fi
    if [ "${TEST_CREATE_MODE:-}" = uncertain ]; then
      echo 'connection lost' >&2
      exit 1
    fi
    echo 'harmless warning' >&2
    python3 -c 'import json,sys; x=json.load(open(sys.argv[1])); x["metadata"]["uid"]="created-uid"; print(json.dumps(x))' "$TEST_DIR/namespace.json"
    ;;
  get)
    python3 -c 'import json,sys; x=json.load(open(sys.argv[1])); x["metadata"]["uid"]="created-uid"; print(json.dumps(x))' "$TEST_DIR/namespace.json"
    ;;
  delete)
    cat > "$TEST_DIR/delete.json"
    if [ "${TEST_DELETE_MODE:-}" = conflict ]; then
      echo 'the UID in the precondition does not match' >&2
      exit 1
    fi
    echo '{}'
    ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "oc"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_DIR", dir)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

func TestNamespaceNameUniqueAndValid(t *testing.T) {
	prefix := strings.Repeat("a", 63)
	a, _, err := namespaceName(prefix)
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := namespaceName(prefix)
	if err != nil {
		t.Fatal(err)
	}
	if a == b || len(a) > 63 || len(validation.IsDNS1123Label(a)) != 0 {
		t.Fatalf("names = %q and %q", a, b)
	}
	if _, _, err := namespaceName("Invalid_Name"); err == nil {
		t.Fatal("invalid namespace prefix accepted")
	}
}

func TestCreateAndDeleteOwnedNamespace(t *testing.T) {
	dir := fakeNamespaceCLI(t)
	cli := filepath.Join(dir, "oc")
	owner, err := createRunNamespace(t.Context(), cli, "existing-prefix")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(owner.Name, "existing-prefix-") || owner.UID != "created-uid" {
		t.Fatalf("owner = %+v", owner)
	}
	otherRun, err := createRunNamespace(t.Context(), cli, "existing-prefix")
	if err != nil || otherRun.Name == owner.Name {
		t.Fatalf("second owner = %+v, error = %v; want a separate namespace", otherRun, err)
	}
	bag := core.NewBag()
	bag.Set(executionKey, snapshotExecution{trID: "TR-VIRT-010", cli: cli})
	bag.Set(namespaceOwnerKey, owner)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := (teardown{}).Teardown(ctx, &core.RunCtx{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}, bag); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "delete.json"))
	if err != nil {
		t.Fatal(err)
	}
	var options struct {
		Preconditions struct {
			UID string `json:"uid"`
		} `json:"preconditions"`
	}
	if err := json.Unmarshal(raw, &options); err != nil {
		t.Fatal(err)
	}
	if options.Preconditions.UID != owner.UID {
		t.Fatalf("delete precondition = %q, want %q", options.Preconditions.UID, owner.UID)
	}
	commands, _ := os.ReadFile(filepath.Join(dir, "commands"))
	if strings.Count(string(commands), "delete ") != 1 ||
		!strings.Contains(string(commands), "delete --raw /api/v1/namespaces/"+owner.Name+" -f -") {
		t.Fatalf("commands = %s", commands)
	}
}

func TestTR010TeardownNeverDeletesUnownedNamespace(t *testing.T) {
	dir := fakeNamespaceCLI(t)
	bag := core.NewBag()
	bag.Set(executionKey, snapshotExecution{trID: "TR-VIRT-010", cli: filepath.Join(dir, "oc"), params: Params{NS: "existing-namespace"}})
	if err := (teardown{}).Teardown(t.Context(), &core.RunCtx{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}, bag); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "commands")); !os.IsNotExist(err) {
		t.Fatalf("unexpected CLI invocation: %v", err)
	}
}

func TestNamespaceCollisionIsNotAdopted(t *testing.T) {
	dir := fakeNamespaceCLI(t)
	t.Setenv("TEST_CREATE_MODE", "collision")
	owner, err := createRunNamespace(t.Context(), filepath.Join(dir, "oc"), "test")
	if err == nil || owner.UID != "" {
		t.Fatalf("owner=%+v err=%v, want collision and no ownership", owner, err)
	}
	commands, _ := os.ReadFile(filepath.Join(dir, "commands"))
	if strings.Contains(string(commands), "get namespace") {
		t.Fatalf("collision was reconciled as owned: %s", commands)
	}
}

func TestUncertainCreateRecordsOwnershipForCleanup(t *testing.T) {
	dir := fakeNamespaceCLI(t)
	t.Setenv("TEST_CREATE_MODE", "uncertain")
	owner, err := createRunNamespace(t.Context(), filepath.Join(dir, "oc"), "test")
	if err == nil || owner.UID != "created-uid" {
		t.Fatalf("owner=%+v err=%v, want error and recovered ownership", owner, err)
	}
}

func TestNamespaceUIDMismatchDoesNotFallBackToNameDeletion(t *testing.T) {
	dir := fakeNamespaceCLI(t)
	t.Setenv("TEST_DELETE_MODE", "conflict")
	err := deleteRunNamespace(t.Context(), filepath.Join(dir, "oc"), ownedNamespace{Name: "test-ns", UID: "original-uid"})
	if err == nil || !strings.Contains(err.Error(), "precondition") {
		t.Fatalf("delete error = %v, want UID conflict", err)
	}
	commands, _ := os.ReadFile(filepath.Join(dir, "commands"))
	if strings.Count(string(commands), "delete ") != 1 || !strings.Contains(string(commands), "delete --raw") {
		t.Fatalf("unexpected deletion fallback: %s", commands)
	}
}

func TestProvisionAndRunnerUseOwnedNamespace(t *testing.T) {
	dir := fakeNamespaceCLI(t)
	binary := `#!/bin/sh
printf '%s\n' "$NAMESPACE" "$REPLICAS" "$SNAPSHOT_COUNT" "$HARNESS_OWNS_NAMESPACE" > "$TEST_DIR/run-env"
`
	if err := os.WriteFile(filepath.Join(dir, "kube-burner"), []byte(binary), 0o755); err != nil {
		t.Fatal(err)
	}
	tr := core.TestRequirement{ID: "TR-VIRT-010", Params: map[string]any{"replicas": 5, "snapshots_per_vm": 5, "namespace": "custom-prefix"}}
	bag := core.NewBag()
	params, err := resolveParams(tr)
	if err != nil {
		t.Fatal(err)
	}
	bag.Set(executionKey, snapshotExecution{trID: tr.ID, cli: filepath.Join(dir, "oc"), params: params})
	rc := &core.RunCtx{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), WorkDir: t.TempDir(), Backend: &core.ResolvedBackend{StorageClass: "test-sc"}}
	if err := (provisioner{}).Provision(t.Context(), rc, bag, []core.TestRequirement{tr}); err != nil {
		t.Fatal(err)
	}
	owner, ok := core.GetAs[ownedNamespace](bag, namespaceOwnerKey)
	if !ok || !strings.HasPrefix(owner.Name, "custom-prefix-") {
		t.Fatalf("namespace owner = %+v, %t", owner, ok)
	}
	if _, err := (runner{}).Run(t.Context(), rc, bag, []core.TestRequirement{tr}); err != nil {
		t.Fatal(err)
	}
	env, err := os.ReadFile(filepath.Join(dir, "run-env"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(env), owner.Name+"\n5\n25\ntrue\n"; got != want {
		t.Fatalf("runner env = %q, want %q", got, want)
	}
	got, _ := core.GetAs[string](bag, "kb_subdir")
	want := filepath.Join(rc.WorkDir, resultsSubdir, tr.ID, owner.Name)
	if got != want {
		t.Fatalf("result directory = %q, want %q", got, want)
	}
}

func TestDeleteRunNamespaceUsingRealCLI(t *testing.T) {
	cli, err := exec.LookPath("oc")
	if err != nil {
		t.Skip("oc not installed")
	}
	type request struct{ method, path, uid string }
	requests := make(chan request, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var options struct {
			Preconditions struct {
				UID string `json:"uid"`
			} `json:"preconditions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&options); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		requests <- request{r.Method, r.URL.Path, options.Preconditions.UID}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"Status","status":"Success"}`)
	}))
	defer server.Close()
	dir := t.TempDir()
	config := "apiVersion: v1\nkind: Config\nclusters:\n- name: test\n  cluster:\n    server: " + server.URL + "\ncontexts:\n- name: test\n  context:\n    cluster: test\n    user: test\ncurrent-context: test\nusers:\n- name: test\n  user: {}\n"
	configPath := filepath.Join(dir, "kubeconfig")
	if err := os.WriteFile(configPath, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", configPath)
	if err := deleteRunNamespace(t.Context(), cli, ownedNamespace{Name: "test-run", UID: "namespace-uid"}); err != nil {
		t.Fatal(err)
	}
	got := <-requests
	if got.method != http.MethodDelete || got.path != "/api/v1/namespaces/test-run" || got.uid != "namespace-uid" {
		t.Fatalf("request method=%q path=%q UID=%q", got.method, got.path, got.uid)
	}
}
