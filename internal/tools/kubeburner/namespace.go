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

	"github.com/openshift-storage-cert/storage-cert-harness/internal/clustercheck"
	"k8s.io/apimachinery/pkg/util/validation"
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

func createRunNamespace(ctx context.Context, prefix string) (ownedNamespace, error) {
	cli := clustercheck.KubeCLI()
	if cli == "" {
		return ownedNamespace{}, fmt.Errorf("create run namespace: neither oc nor kubectl found")
	}
	name, token, err := namespaceName(prefix)
	if err != nil {
		return ownedNamespace{}, err
	}
	const ownerLabel = "storage-cert-harness.io/namespace-owner"
	manifest := map[string]any{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata": map[string]any{
			"name":   name,
			"labels": map[string]string{ownerLabel: token},
		},
	}
	body, err := json.Marshal(manifest)
	if err != nil {
		return ownedNamespace{}, err
	}
	cmd := exec.CommandContext(ctx, cli, "create", "-f", "-", "-o", "json") // #nosec G204 -- CLI is resolved and input is structured JSON.
	cmd.Stdin = strings.NewReader(string(body))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err == nil {
		owner, parseErr := parseOwnedNamespace(out, name, token, ownerLabel)
		if parseErr == nil {
			return owner, nil
		}
		err = parseErr
	}
	// A timed-out create may have committed on the server. Reconcile only the
	// unique namespace carrying our token; never adopt an AlreadyExists result.
	if !strings.Contains(stderr.String(), "AlreadyExists") {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		check := exec.CommandContext(cleanupCtx, cli, "get", "namespace", name, "-o", "json") // #nosec G204 -- name is validated and generated locally.
		if observed, checkErr := check.Output(); checkErr == nil {
			if owner, parseErr := parseOwnedNamespace(observed, name, token, ownerLabel); parseErr == nil {
				return owner, fmt.Errorf("create run namespace %s: %w", name, err)
			}
		}
	}
	return ownedNamespace{}, fmt.Errorf("create run namespace %s: %w: %s", name, err, strings.TrimSpace(stderr.String()))
}

func parseOwnedNamespace(data []byte, name, token, label string) (ownedNamespace, error) {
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
	if ns.Metadata.Name != name || ns.Metadata.UID == "" || ns.Metadata.Labels[label] != token {
		return ownedNamespace{}, fmt.Errorf("namespace response lacks expected identity or ownership")
	}
	return ownedNamespace{Name: name, UID: ns.Metadata.UID}, nil
}

func deleteRunNamespace(ctx context.Context, owner ownedNamespace) error {
	if owner.Name == "" || owner.UID == "" {
		return fmt.Errorf("refusing to delete a namespace without its name and UID")
	}
	if errs := validation.IsDNS1123Label(owner.Name); len(errs) != 0 {
		return fmt.Errorf("invalid owned namespace name: %s", strings.Join(errs, "; "))
	}
	cli := clustercheck.KubeCLI()
	if cli == "" {
		return fmt.Errorf("delete run namespace: neither oc nor kubectl found")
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
	cmd.Stdin = strings.NewReader(string(body))
	out, err := cmd.CombinedOutput()
	if err != nil && !strings.Contains(string(out), "NotFound") {
		return fmt.Errorf("delete owned namespace %s: %w: %s", owner.Name, err, strings.TrimSpace(string(out)))
	}
	return nil
}
