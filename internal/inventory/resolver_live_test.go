package k8s

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// An external spawner atomically publishes its independent UID inventory as expected.tsv.
func RunLiveIndependentInventory(t *testing.T, discovery Discovery) {
	t.Helper()
	dir := os.Getenv("INVENTORY_ORACLE_DIR")
	if dir == "" {
		t.Skip("set INVENTORY_ORACLE_DIR to coordinate with a live spawner")
	}
	config, ns := os.Getenv("INVENTORY_ORACLE_KUBECONFIG"), os.Getenv("INVENTORY_ORACLE_NAMESPACE")
	if config == "" || ns == "" {
		t.Fatal("set INVENTORY_ORACLE_KUBECONFIG and INVENTORY_ORACLE_NAMESPACE")
	}
	tracker, err := NewTracker(config)
	if err != nil {
		t.Fatal(err)
	}
	tracker.collections = slices.DeleteFunc(tracker.collections, func(c Collection) bool { return c.Kind.Group != "" })
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
	defer cancel()
	ex, err := BeginExecution(ctx, tracker, ns, []string{ns}, discovery)
	if err != nil {
		t.Fatal(err)
	}
	defer ex.Close()
	write := func(name, value string) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path+".tmp", []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".tmp", path); err != nil {
			t.Fatal(err)
		}
	}
	write("ready", ns)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		inventory := ex.Inventory()
		var rows []string
		for _, record := range inventory.History {
			namespace := record.Namespace
			if namespace == "" {
				namespace = "-"
			}
			state := "present"
			if record.DeleteObserved {
				state = "deleted"
			}
			rows = append(rows, strings.Join([]string{record.Kind, namespace, record.Name, string(record.UID), state}, "\t"))
		}
		slices.Sort(rows)
		actual := strings.Join(rows, "\n")
		write("ledger.tsv", actual+"\n")
		var report strings.Builder
		if err := inventory.WriteReport(&report); err != nil {
			t.Fatal(err)
		}
		write("inventory.txt", report.String())
		expected, err := os.ReadFile(filepath.Join(dir, "expected.tsv"))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if err == nil {
			lines := strings.Split(strings.TrimSpace(string(expected)), "\n")
			slices.Sort(lines)
			if len(rows) > 0 && slices.Equal(rows, lines) && len(inventory.Gaps) == 0 {
				t.Log(strings.SplitN(report.String(), "\n", 2)[0])
				return
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal(fmt.Errorf("independent inventory comparison timed out; see %s", dir))
		case <-ticker.C:
		}
	}
}
