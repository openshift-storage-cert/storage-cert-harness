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

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type Client struct {
	endpoint func(context.Context) (*url.URL, string, error)
	http     *http.Client
}

func NewClient(endpoint string, transport http.RoundTripper) (*Client, error) {
	base, err := url.Parse(endpoint)
	if err != nil || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") {
		return nil, fmt.Errorf("invalid Korrel8r endpoint")
	}
	return newClient(func(context.Context) (*url.URL, string, error) { return base, "", nil }, transport), nil
}

func newClient(endpoint func(context.Context) (*url.URL, string, error), transport http.RoundTripper) *Client {
	return &Client{endpoint: endpoint, http: &http.Client{
		Transport: transport, Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (c *Client) request(ctx context.Context, path string, query url.Values, body any, out any) error {
	base, token, err := c.endpoint(ctx)
	if err != nil {
		return err
	}
	var endpoint *url.URL
	switch path {
	case "graphs/goals":
		endpoint = base.JoinPath("api", "v1alpha1", "graphs", "goals")
	case "objects":
		endpoint = base.JoinPath("api", "v1alpha1", "objects")
	default:
		return fmt.Errorf("unsupported Korrel8r path %q", path)
	}
	endpoint.RawQuery = query.Encode()
	method := http.MethodGet
	var data io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		data = bytes.NewReader(encoded)
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), data)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("Korrel8r: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Korrel8r %s: %s", path, resp.Status)
	}
	if strings.EqualFold(resp.Header.Get("X-Korrel8r-Truncated"), "true") {
		return fmt.Errorf("Korrel8r truncated %s results", path)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out)
}

func objectClass(kind schema.GroupVersionKind) string {
	class := "k8s:" + kind.Kind + "." + kind.Version
	if kind.Group != "" {
		class += "." + kind.Group
	}
	return class
}

// related follows one configured direct rule instead of trusting an arbitrary path.
func (c *Client) related(ctx context.Context, source *unstructured.Unstructured, rule string, destination schema.GroupVersionKind) ([]unstructured.Unstructured, error) {
	start, goal := objectClass(source.GroupVersionKind()), objectClass(destination)
	request := map[string]any{"start": map[string]any{"class": start, "objects": []any{source}}, "goals": []string{goal}}
	var graph struct {
		Nodes []struct {
			Class  string
			Result []unstructured.Unstructured
		}
		Edges []struct {
			Start, Goal string
			Rules       []struct{ Name string }
		}
		Truncation *json.RawMessage
	}
	if err := c.request(ctx, "graphs/goals", url.Values{"rules": {"true"}, "results": {"true"}}, request, &graph); err != nil {
		return nil, err
	}
	if graph.Truncation != nil {
		return nil, fmt.Errorf("Korrel8r truncated %s discovery", rule)
	}
	for _, edge := range graph.Edges {
		if edge.Start == start && edge.Goal == goal && slices.Contains(edge.Rules, struct{ Name string }{rule}) {
			for _, node := range graph.Nodes {
				if node.Class == goal {
					return node.Result, nil
				}
			}
		}
	}
	for _, node := range graph.Nodes {
		if node.Class == goal && len(node.Result) > 0 {
			return nil, fmt.Errorf("Korrel8r returned objects without the %s edge", rule)
		}
	}
	return nil, nil
}

func (c *Client) objects(ctx context.Context, kind schema.GroupVersionKind, name string) ([]unstructured.Unstructured, error) {
	query := fmt.Sprintf(`%s:{"name":%q}`, objectClass(kind), name)
	var objects []unstructured.Unstructured
	err := c.request(ctx, "objects", url.Values{"query": {query}}, nil, &objects)
	return objects, err
}

func (c *Client) exists(ctx context.Context, kind schema.GroupVersionKind, name string) (bool, error) {
	objects, err := c.objects(ctx, kind, name)
	return len(objects) != 0, err
}
