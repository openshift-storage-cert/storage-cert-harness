package korrel8r

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/portforward"
)

// The server listens only on the Pod's loopback interface.
type tunnel struct {
	client    dynamic.Interface
	namespace string
	config    *rest.Config
	mu        sync.Mutex
	stop      chan struct{}
	ended     chan error
	base      string
	token     string
	expires   time.Time
	closed    bool
}

func (t *tunnel) endpoint(ctx context.Context) (string, string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return "", "", fmt.Errorf("Korrel8r service closed")
	}
	var disconnected error
	select {
	case disconnected = <-t.ended:
		t.base = ""
	default:
	}
	if t.base == "" {
		if err := t.connect(ctx); err != nil {
			return "", "", fmt.Errorf("connect to Korrel8r: %w", errors.Join(err, disconnected))
		}
	}
	if time.Until(t.expires) < time.Minute {
		if err := t.authenticate(ctx); err != nil {
			return "", "", err
		}
	}
	return t.base, t.token, nil
}

func (t *tunnel) authenticate(ctx context.Context) error {
	sa := t.client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"}).Namespace(t.namespace)
	req := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "authentication.k8s.io/v1", "kind": "TokenRequest", "spec": map[string]any{"expirationSeconds": int64(3600)}}}
	req.SetName("korrel8r")
	resp, err := sa.Create(ctx, req, metav1.CreateOptions{}, "token")
	if err != nil {
		return fmt.Errorf("request Korrel8r service account token: %w", err)
	}
	token, _, _ := unstructured.NestedString(resp.Object, "status", "token")
	expiry, _, _ := unstructured.NestedString(resp.Object, "status", "expirationTimestamp")
	expires, err := time.Parse(time.RFC3339, expiry)
	if token == "" || err != nil {
		return fmt.Errorf("invalid Korrel8r token response")
	}
	t.token, t.expires = token, expires
	return nil
}

func (t *tunnel) connect(ctx context.Context) error {
	service, err := t.client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "services"}).Namespace(t.namespace).Get(ctx, "korrel8r", metav1.GetOptions{})
	if err != nil {
		return err
	}
	selector, _, err := unstructured.NestedStringMap(service.Object, "spec", "selector")
	if err != nil || len(selector) == 0 {
		return fmt.Errorf("missing Korrel8r Service selector")
	}
	pods, err := t.client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "pods"}).Namespace(t.namespace).List(ctx, metav1.ListOptions{LabelSelector: labels.SelectorFromSet(selector).String(), FieldSelector: "status.phase=Running"})
	if err != nil {
		return err
	}
	for _, pod := range pods.Items {
		if pod.GetDeletionTimestamp() == nil {
			return t.forward(ctx, pod.GetName())
		}
	}
	return fmt.Errorf("no running Pod in %s", t.namespace)
}

func (t *tunnel) forward(ctx context.Context, pod string) error {
	if len(validation.IsDNS1123Label(t.namespace)) != 0 || len(validation.IsDNS1123Subdomain(pod)) != 0 {
		return fmt.Errorf("invalid Korrel8r namespace or pod name")
	}
	host, err := url.Parse(t.config.Host)
	if err != nil {
		return err
	}
	target := host.JoinPath("api", "v1", "namespaces", url.PathEscape(t.namespace), "pods", url.PathEscape(pod), "portforward")
	dialer, err := portforward.NewSPDYOverWebsocketDialerForStreaming(target, t.config)
	if err != nil {
		return err
	}
	stop, ready, ended := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	pf, err := portforward.NewOnAddressesForStreaming(dialer, []string{"127.0.0.1"}, []string{":8080"}, stop, ready, io.Discard, io.Discard)
	if err != nil {
		return err
	}
	go func() { ended <- pf.ForwardPorts() }()
	select {
	case <-ctx.Done():
		close(stop)
		return ctx.Err()
	case err := <-ended:
		return fmt.Errorf("port forward ended before setup: %v", err)
	case <-ready:
	}
	ports, err := pf.GetPorts()
	if err != nil || len(ports) != 1 {
		close(stop)
		return fmt.Errorf("no Korrel8r port: %v", err)
	}
	t.stop, t.ended = stop, ended
	t.base = fmt.Sprintf("http://127.0.0.1:%d", ports[0].Local)
	return nil
}

func (t *tunnel) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stop != nil {
		close(t.stop)
		t.stop = nil
	}
	t.closed = true
	t.token = ""
}
