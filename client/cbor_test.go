package client

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/features"
	featuretesting "k8s.io/client-go/features/testing"
	"k8s.io/client-go/rest"

	internalcbor "github.com/flant/kube-client/internal/cbor"
	"github.com/flant/kube-client/internal/cbor/cbortest"
)

func initClient(t *testing.T, srv *cbortest.Server, opts ...func(*Client)) *Client {
	t.Helper()
	t.Setenv("FLANT_KUBE_CLIENT_IN_MEMORY_DISCOVERY_CACHE", "1")

	c := New()
	c.WithRestConfig(&rest.Config{Host: srv.URL})

	for _, opt := range opts {
		opt(c)
	}

	require.NoError(t, c.Init())

	return c
}

func listWidgets(t *testing.T, c *Client) {
	t.Helper()

	_, err := c.Dynamic().Resource(cbortest.Widgets).Namespace("default").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
}

func TestDynamicUseSwitchesToCBORWhenTheAPIServerSupportsIt(t *testing.T) {
	srv := cbortest.NewServer(t)
	srv.SetCBOR(true)

	gates := features.FeatureGates()
	allowed := gates.Enabled(features.ClientsAllowCBOR)
	preferred := gates.Enabled(features.ClientsPreferCBOR)

	c := initClient(t, srv)
	require.Empty(t, srv.Requests(), "Init must not make any requests")

	widgets := c.Dynamic().Resource(cbortest.Widgets).Namespace("default")

	require.Eventually(t, func() bool {
		_, err := widgets.List(context.Background(), metav1.ListOptions{})
		last := srv.LastRequest()

		return err == nil && last.Path == cbortest.WidgetsPath && last.Response == runtime.ContentTypeCBOR
	}, 5*time.Second, 10*time.Millisecond)
	// Other clients of the process must stay as they are.
	assert.Equal(t, allowed, features.FeatureGates().Enabled(features.ClientsAllowCBOR))
	assert.Equal(t, preferred, features.FeatureGates().Enabled(features.ClientsPreferCBOR))
}

func TestDynamicUseAsksAgainWhenTheAPIServerWasUnavailable(t *testing.T) {
	t.Cleanup(internalcbor.SetRetryIntervals(time.Nanosecond, time.Nanosecond))

	srv := cbortest.NewServer(t)
	srv.SetCBOR(true)
	srv.SetUnavailable(true)

	c := initClient(t, srv)
	widgets := c.Dynamic().Resource(cbortest.Widgets).Namespace("default")

	_, err := widgets.List(context.Background(), metav1.ListOptions{})
	require.Error(t, err)
	require.Eventually(t, func() bool {
		return srv.RequestsTo(cbortest.SelfSubjectReviewPath) > 0
	}, 5*time.Second, 10*time.Millisecond)

	srv.SetUnavailable(false)

	assert.Eventually(t, func() bool {
		_, err := widgets.List(context.Background(), metav1.ListOptions{})
		last := srv.LastRequest()

		return err == nil && last.Path == cbortest.WidgetsPath && last.Response == runtime.ContentTypeCBOR
	}, 5*time.Second, 10*time.Millisecond, "the dynamic client must switch to CBOR")
}

func TestDynamicUseKeepsJSONWhenTheAPIServerHasNoCBOR(t *testing.T) {
	featuretesting.SetFeatureDuringTest(t, features.ClientsAllowCBOR, true)
	featuretesting.SetFeatureDuringTest(t, features.ClientsPreferCBOR, true)

	srv := cbortest.NewServer(t)

	c := initClient(t, srv)
	listWidgets(t, c)
	require.Eventually(t, func() bool {
		return srv.RequestsTo(cbortest.SelfSubjectReviewPath) == 1
	}, 5*time.Second, 10*time.Millisecond)

	listWidgets(t, c)

	assert.Equal(t, runtime.ContentTypeJSON, srv.LastRequest().Accept)
}

func TestCBOROptOutKeepsJSON(t *testing.T) {
	cbortest.ForEachCBORFeatureCombination(t, func(t *testing.T) {
		for name, opt := range map[string]func(*Client){
			"WithCBOR(false)":                     func(c *Client) { c.WithCBOR(false) },
			"WithAcceptOnlyJSONContentType(true)": func(c *Client) { c.WithAcceptOnlyJSONContentType(true) },
		} {
			t.Run(name, func(t *testing.T) {
				srv := cbortest.NewServer(t)
				srv.SetCBOR(true)

				c := initClient(t, srv, opt)
				require.Empty(t, srv.Requests())

				listWidgets(t, c)
				assert.Equal(t, runtime.ContentTypeJSON, srv.LastRequest().Accept)

				obj := &unstructured.Unstructured{}
				obj.SetAPIVersion("example.com/v1")
				obj.SetKind("Widget")
				obj.SetName("new")

				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()

				resource := c.Dynamic().Resource(cbortest.Widgets).Namespace("default")
				_, err := resource.Create(ctx, obj, metav1.CreateOptions{})
				require.NoError(t, err)
				assert.Equal(t, runtime.ContentTypeJSON, srv.LastRequest().ContentType)
				assert.Equal(t, runtime.ContentTypeJSON, srv.LastRequest().Response)

				_, err = resource.ApplyStatus(ctx, obj.GetName(), obj, metav1.ApplyOptions{FieldManager: "test", Force: true})
				require.NoError(t, err)
				assert.Equal(t, cbortest.WidgetsPath+"/new/status", srv.LastRequest().Path)
				assert.Equal(t, string(types.ApplyYAMLPatchType), srv.LastRequest().ContentType)
				assert.Equal(t, runtime.ContentTypeJSON, srv.LastRequest().Response)

				stream, err := resource.Watch(ctx, metav1.ListOptions{})
				require.NoError(t, err)

				defer stream.Stop()

				count := 0

				for event := range stream.ResultChan() {
					require.Equal(t, watch.Added, event.Type, event.Object)

					count++
				}

				require.Equal(t, 3, count)
				assert.Equal(t, runtime.ContentTypeJSON, srv.LastRequest().Response)
			})
		}
	})
}
