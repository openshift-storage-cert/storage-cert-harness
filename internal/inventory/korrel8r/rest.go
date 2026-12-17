package korrel8r

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// Discovery talks to one plan's Korrel8r service.
type Discovery struct {
	client   *http.Client
	endpoint func(context.Context) (string, string, error)
}

func NewClient(base string) *Discovery {
	return newClient(func(context.Context) (string, string, error) { return base, "", nil })
}

func newClient(endpoint func(context.Context) (string, string, error)) *Discovery {
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &Discovery{client: client, endpoint: endpoint}
}

func (d Discovery) request(ctx context.Context, path string, body any, out any) error {
	base, token, err := d.endpoint(ctx)
	if err != nil {
		return err
	}
	method := http.MethodGet
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, base+"/api/v1alpha1/"+path, reader)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("Korrel8r: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Korrel8r %s: %s", req.URL.Path, resp.Status)
	}
	if resp.Header.Get("X-Korrel8r-Truncated") == "true" {
		return fmt.Errorf("Korrel8r truncated discovery results")
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out)
}

func (d Discovery) objects(ctx context.Context, query string) ([]object, error) {
	var items []object
	if err := d.request(ctx, "objects?query="+url.QueryEscape(query), nil, &items); err != nil {
		return nil, fmt.Errorf("read %s: %w", query, err)
	}
	return items, nil
}

type graphRule struct{ Name string }

type graph struct {
	Nodes []struct {
		Class  string
		Result []object
	}
	Edges []struct {
		Start, Goal string
		Rules       []graphRule
	}
	Truncation *json.RawMessage
}

func class(kind, version string) string {
	group, v, ok := strings.Cut(version, "/")
	if !ok {
		return "k8s:" + kind + "." + version
	}
	return "k8s:" + kind + "." + v + "." + group
}

// Use only the requested direct rule, even if the search returned other paths.
func (d Discovery) related(ctx context.Context, src object, rule, goal string) ([]object, error) {
	start := class(src.Kind, src.APIVersion)
	body := map[string]any{"goals": []string{goal}, "start": map[string]any{"class": start, "objects": []object{src}}}
	var g graph
	if err := d.request(ctx, "graphs/goals?rules=true&results=true", body, &g); err != nil {
		return nil, fmt.Errorf("%s for %s: %w", rule, src.Metadata.Name, err)
	}
	if g.Truncation != nil {
		return nil, fmt.Errorf("Korrel8r truncated %s", rule)
	}
	for _, edge := range g.Edges {
		if edge.Start != start || edge.Goal != goal {
			continue
		}
		if !slices.Contains(edge.Rules, graphRule{Name: rule}) {
			continue
		}
		for _, node := range g.Nodes {
			if node.Class == goal {
				return node.Result, nil
			}
		}
	}
	if len(g.Nodes) > 0 {
		return nil, fmt.Errorf("Korrel8r returned no verified %s edge", rule)
	}
	return nil, nil
}
