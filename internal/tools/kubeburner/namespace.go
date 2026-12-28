package kubeburner

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	namespaceOwnerKey   = "owned_namespace"
	namespaceOwnerLabel = "storage-cert-harness.io/namespace-owner"
)

// ownedNamespace identifies the exact namespace instance created for this run.
type ownedNamespace struct {
	Name string
	UID  string
}

func namespaceName(prefix string) (string, string, error) {
	if errs := validation.IsDNS1123Label(prefix); len(errs) != 0 {
		return "", "", fmt.Errorf("invalid namespace prefix %q: %s", prefix, strings.Join(errs, "; "))
	}
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", "", fmt.Errorf("generate namespace suffix: %w", err)
	}
	token := hex.EncodeToString(random[:])
	const maxPrefix = 63 - 1 - 16
	if len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-")
	}
	return prefix + "-" + token, token, nil
}

func provisionOwnedNamespace(ctx context.Context, rc *core.RunCtx, bag *core.Bag, execution snapshotExecution) error {
	owner, err := createRunNamespace(ctx, execution.cli, execution.params.NS)
	if owner.UID != "" {
		bag.Set(namespaceOwnerKey, owner)
	}
	if err == nil {
		rc.Logger.Info("kube-burner: created run namespace", "namespace", owner.Name)
	}
	return err
}

func teardownOwnedNamespace(ctx context.Context, _ *core.RunCtx, bag *core.Bag, execution snapshotExecution) error {
	owner, ok := core.GetAs[ownedNamespace](bag, namespaceOwnerKey)
	if !ok {
		return nil
	}
	return deleteRunNamespace(ctx, execution.cli, owner)
}

func createRunNamespace(ctx context.Context, cli, prefix string) (ownedNamespace, error) {
	if cli == "" {
		return ownedNamespace{}, fmt.Errorf("create run namespace: Kubernetes CLI missing (preflight first)")
	}
	name, token, err := namespaceName(prefix)
	if err != nil {
		return ownedNamespace{}, err
	}
	body, err := namespaceManifest(name, token)
	if err != nil {
		return ownedNamespace{}, err
	}
	return deployRunNamespace(ctx, cli, name, token, body)
}

func namespaceManifest(name, token string) ([]byte, error) {
	return json.Marshal(map[string]any{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata": map[string]any{
			"name":   name,
			"labels": map[string]string{namespaceOwnerLabel: token},
		},
	})
}

func deployRunNamespace(ctx context.Context, cli, name, token string, body []byte) (ownedNamespace, error) {
	cmd := exec.CommandContext(ctx, cli, "create", "-f", "-", "-o", "json") // #nosec G204 -- CLI is resolved and input is structured JSON.
	cmd.Stdin = bytes.NewReader(body)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err == nil {
		var owner ownedNamespace
		owner, err = parseOwnedNamespace(out, name, token)
		if err == nil {
			return owner, nil
		}
	}
	// A timed-out create may have committed on the server. Reconcile only the
	// unique namespace carrying our token; never adopt an AlreadyExists result.
	createErr := fmt.Errorf("create run namespace %s: %w: %s", name, err, strings.TrimSpace(stderr.String()))
	if strings.Contains(stderr.String(), "AlreadyExists") {
		return ownedNamespace{}, createErr
	}
	return recoverNamespaceOwner(ctx, cli, name, token), createErr
}

func recoverNamespaceOwner(ctx context.Context, cli, name, token string) ownedNamespace {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	check := exec.CommandContext(cleanupCtx, cli, "get", "namespace", name, "-o", "json") // #nosec G204 -- name is validated and generated locally.
	observed, err := check.Output()
	if err != nil {
		return ownedNamespace{}
	}
	owner, _ := parseOwnedNamespace(observed, name, token)
	return owner
}

func parseOwnedNamespace(data []byte, name, token string) (ownedNamespace, error) {
	var ns struct {
		Metadata struct {
			Name   string            `json:"name"`
			UID    string            `json:"uid"`
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(data, &ns); err != nil {
		return ownedNamespace{}, fmt.Errorf("decode namespace response: %w", err)
	}
	if ns.Metadata.Name != name || ns.Metadata.UID == "" || ns.Metadata.Labels[namespaceOwnerLabel] != token {
		return ownedNamespace{}, fmt.Errorf("namespace response lacks expected identity or ownership")
	}
	return ownedNamespace{Name: name, UID: ns.Metadata.UID}, nil
}

func deleteRunNamespace(ctx context.Context, cli string, owner ownedNamespace) error {
	if owner.Name == "" || owner.UID == "" {
		return fmt.Errorf("refusing to delete a namespace without its name and UID")
	}
	if errs := validation.IsDNS1123Label(owner.Name); len(errs) != 0 {
		return fmt.Errorf("invalid owned namespace name: %s", strings.Join(errs, "; "))
	}
	if cli == "" {
		return fmt.Errorf("delete run namespace: Kubernetes CLI missing (preflight first)")
	}
	options := map[string]any{
		"apiVersion":        "v1",
		"kind":              "DeleteOptions",
		"preconditions":     map[string]string{"uid": owner.UID},
		"propagationPolicy": "Background",
	}
	body, err := json.Marshal(options)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, cli, "delete", "--raw", "/api/v1/namespaces/"+owner.Name, "-f", "-") // #nosec G204 -- name is validated and UID is passed as JSON.
	cmd.Stdin = bytes.NewReader(body)
	out, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(string(out), "NotFound") {
		return fmt.Errorf("delete owned namespace %s: %w: %s", owner.Name, err, strings.TrimSpace(string(out)))
	}
	return nil
}
