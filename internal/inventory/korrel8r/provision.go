package korrel8r

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/openshift-storage-cert/storage-cert-harness/internal/core"
	"github.com/openshift-storage-cert/storage-cert-harness/internal/inventory/k8s"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

//go:embed resources.yaml
var manifest string

//go:embed rules.yaml
var rules string

var namespaces = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}

// Service owns a dedicated namespace and the corresponding cluster RBAC.
type Service struct {
	*Client
	client       dynamic.Interface
	namespace    string
	namespaceUID types.UID
	tunnel       *tunnel
	owned        []ownedResource
}

type ownedResource struct {
	resource schema.GroupVersionResource
	name     string
	uid      types.UID
}

// Provision starts one instance and checks its Kubernetes store before workload creation.
func Provision(ctx context.Context, cfg *rest.Config) (k8s.DiscoveryService, error) {
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	s := &Service{client: client}
	setup, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err = s.create(setup); err == nil {
		s.tunnel = &tunnel{client: client, config: cfg, namespace: s.namespace}
		s.Client = newClient(func(ctx context.Context) (*url.URL, string, error) {
			base, token, err := s.tunnel.endpoint(ctx)
			if err != nil {
				return nil, "", err
			}
			endpoint, err := url.Parse(base)
			return endpoint, token, err
		}, nil)
		err = s.ready(setup)
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("provision Korrel8r: %w", err), s.Close(ctx))
	}
	return s, nil
}

func (s *Service) create(ctx context.Context) error {
	ns := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace"}}
	ns.SetGenerateName("harness-korrel8r-")
	ns.SetLabels(map[string]string{"app.kubernetes.io/managed-by": "storage-cert-harness"})
	ns, err := s.client.Resource(namespaces).Create(ctx, ns, metav1.CreateOptions{})
	if err != nil {
		return err
	}
	s.namespace, s.namespaceUID = ns.GetName(), ns.GetUID()
	s.owned = append(s.owned, ownedResource{namespaces, s.namespace, ns.GetUID()})
	cm := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "data": map[string]any{"korrel8r.yaml": rules}}}
	cm.SetName("korrel8r")
	if _, err := s.client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}).Namespace(s.namespace).Create(ctx, cm, metav1.CreateOptions{}); err != nil {
		return err
	}
	dec := yaml.NewYAMLToJSONDecoder(strings.NewReader(strings.ReplaceAll(manifest, "RUN_NAME", s.namespace)))
	for {
		obj := &unstructured.Unstructured{}
		if err := dec.Decode(obj); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if err := s.createResource(ctx, obj, ns); err != nil {
			return fmt.Errorf("create %s: %w", obj.GetKind(), err)
		}
	}
}

func (s *Service) createResource(ctx context.Context, obj, ns *unstructured.Unstructured) error {
	resources := map[string]string{"ServiceAccount": "serviceaccounts", "Service": "services", "Deployment": "deployments", "ClusterRole": "clusterroles", "ClusterRoleBinding": "clusterrolebindings"}
	name, ok := resources[obj.GetKind()]
	if !ok {
		return fmt.Errorf("unexpected resource %q", obj.GetKind())
	}
	gvr := obj.GroupVersionKind().GroupVersion().WithResource(name)
	resource := s.client.Resource(gvr)
	if obj.GetKind() != "ClusterRole" && obj.GetKind() != "ClusterRoleBinding" {
		_, err := resource.Namespace(s.namespace).Create(ctx, obj, metav1.CreateOptions{})
		return err
	}
	obj.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "v1", Kind: "Namespace", Name: s.namespace, UID: ns.GetUID()}})
	created, err := resource.Create(ctx, obj, metav1.CreateOptions{})
	if err == nil {
		s.owned = append(s.owned, ownedResource{gvr, created.GetName(), created.GetUID()})
	}
	return err
}

func (s *Service) ready(ctx context.Context) error {
	var last error
	err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		items, err := s.objects(ctx, schema.GroupVersionKind{Version: "v1", Kind: "Namespace"}, s.namespace)
		if err != nil {
			last = err
			return false, nil
		}
		if len(items) != 1 || items[0].GetUID() != s.namespaceUID {
			return false, fmt.Errorf("Korrel8r store did not match provisioned namespace")
		}
		return true, nil
	})
	if err != nil {
		return errors.Join(err, last)
	}
	return nil
}

// Close releases only resources created by this setup, even after plan cancellation.
func (s *Service) Close(ctx context.Context) error {
	if s.tunnel != nil {
		s.tunnel.close()
		s.http.CloseIdleConnections()
	}
	var errs []error
	for i := len(s.owned) - 1; i >= 0; i-- {
		obj := s.owned[i]
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		err := s.client.Resource(obj.resource).Delete(cleanup, obj.name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &obj.uid}})
		cancel()
		if err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("remove %s %s: %w", obj.resource.Resource, obj.name, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Service) Brain(evidence k8s.EvidenceReader) core.Brain[k8s.K8sKey] {
	return NewBrain(s.Client, evidence, s.volumeAttachments)
}

func (s *Service) volumeAttachments(ctx context.Context) (dynamic.ResourceInterface, error) {
	_, token, err := s.tunnel.endpoint(ctx)
	if err != nil {
		return nil, err
	}
	cfg := rest.AnonymousClientConfig(s.tunnel.config)
	cfg.BearerToken = token
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return client.Resource(attachmentResource), nil
}

func (s *Service) Projector() k8s.RelationshipProjector { return RelationshipProjector{} }
