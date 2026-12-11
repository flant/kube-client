package cbor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/features"
)

// dynamicClient keeps Apply on JSON even when client-go's global flags
// prefer CBOR. Only create and update participate in our body negotiation.
type dynamicClient struct {
	*dynamic.DynamicClient
}

func (c dynamicClient) Resource(gvr schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	resource := c.DynamicClient.Resource(gvr)

	return namespaceableResource{applyResource: applyResource{resource}, resource: resource}
}

type namespaceableResource struct {
	applyResource
	resource dynamic.NamespaceableResourceInterface
}

func (r namespaceableResource) Namespace(namespace string) dynamic.ResourceInterface {
	return applyResource{r.resource.Namespace(namespace)}
}

type applyResource struct {
	dynamic.ResourceInterface
}

func (r applyResource) Apply(ctx context.Context, name string, obj *unstructured.Unstructured, opts metav1.ApplyOptions, subresources ...string) (*unstructured.Unstructured, error) {
	gates := features.FeatureGates()
	if !gates.Enabled(features.ClientsAllowCBOR) || !gates.Enabled(features.ClientsPreferCBOR) {
		return r.ResourceInterface.Apply(ctx, name, obj, opts, subresources...) //nolint:wrapcheck // Preserve the dynamic client's API status errors.
	}

	if name == "" {
		return nil, errors.New("name is required")
	}

	if obj == nil {
		return nil, errors.New("object is required")
	}

	if len(obj.GetManagedFields()) > 0 {
		return nil, errors.New("cannot apply an object with managed fields already set")
	}

	body, err := json.Marshal(obj.Object)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal apply configuration: %w", err)
	}

	return r.Patch(ctx, name, types.ApplyYAMLPatchType, body, opts.ToPatchOptions(), subresources...) //nolint:wrapcheck // Preserve the dynamic client's API status errors.
}

func (r applyResource) ApplyStatus(ctx context.Context, name string, obj *unstructured.Unstructured, opts metav1.ApplyOptions) (*unstructured.Unstructured, error) {
	return r.Apply(ctx, name, obj, opts, "status")
}
