package cbor

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/features"
	featuretesting "k8s.io/client-go/features/testing"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/flowcontrol"

	"github.com/flant/kube-client/internal/cbor/cbortest"
)

func newClient(t *testing.T, url string) *Client {
	t.Helper()

	c, err := NewClient(&rest.Config{Host: url})
	require.NoError(t, err)

	return c
}

func widgets(c *Client) dynamic.ResourceInterface {
	return c.Resource(cbortest.Widgets).Namespace("default")
}

func TestProbe(t *testing.T) {
	cbortest.ForEachCBORFeatureCombination(t, func(t *testing.T) {
		tests := map[string]struct {
			cbor        bool
			smallBodies bool
			want        Support
		}{
			"JSON only":         {want: None},
			"CBOR before v1.36": {cbor: true, smallBodies: true, want: Responses},
			"CBOR":              {cbor: true, want: ResponsesAndRequests},
		}

		for name, tt := range tests {
			t.Run(name, func(t *testing.T) {
				srv := cbortest.NewServer(t)
				srv.SetCBOR(tt.cbor)
				srv.SetSmallBodies(tt.smallBodies)

				c := newClient(t, srv.URL)
				ctx := context.Background()
				support, err := c.Probe(ctx)
				require.NoError(t, err)
				assert.Equal(t, tt.want, support)

				_, err = widgets(c).Create(ctx, newWidget("new", nil), metav1.CreateOptions{})
				require.NoError(t, err)

				wantContentType := runtime.ContentTypeJSON
				if support == ResponsesAndRequests {
					wantContentType = runtime.ContentTypeCBOR
				}

				assert.Equal(t, wantContentType, srv.LastRequest().ContentType)

				wantResponseType := runtime.ContentTypeJSON
				if tt.cbor {
					wantResponseType = runtime.ContentTypeCBOR
				}

				assert.Equal(t, wantResponseType, srv.LastRequest().Response)
			})
		}
	})
}

// An API server that cannot be asked is an error, not a server without CBOR.
func TestProbeReportsServerThatCannotBeAsked(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)

	support, err := newClient(t, srv.URL).Probe(context.Background())
	require.Error(t, err)
	assert.Equal(t, None, support)
}

func TestProbeKeepsCBORReadsWhenProxyRejectsCBORBodies(t *testing.T) {
	srv := cbortest.NewServer(t)
	srv.SetCBOR(true)

	config := &rest.Config{Host: srv.URL}
	config.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == cbortest.SelfSubjectReviewPath && req.Header.Get("Content-Type") == runtime.ContentTypeCBOR {
				_ = req.Body.Close()

				return &http.Response{StatusCode: http.StatusUnsupportedMediaType, Body: http.NoBody, Request: req}, nil
			}

			return next.RoundTrip(req)
		})
	})

	c, err := NewClient(config)
	require.NoError(t, err)

	ctx := context.Background()
	support, err := c.Probe(ctx)
	require.NoError(t, err)
	require.Equal(t, Responses, support)
	assert.Equal(t, runtime.ContentTypeJSON, srv.LastRequest().ContentType)
	assert.Equal(t, runtime.ContentTypeCBOR, srv.LastRequest().Response)

	_, err = widgets(c).Create(ctx, newWidget("new", nil), metav1.CreateOptions{})
	require.NoError(t, err)
	assert.Equal(t, runtime.ContentTypeJSON, srv.LastRequest().ContentType)
	assert.Equal(t, runtime.ContentTypeCBOR, srv.LastRequest().Response)
}

type foregroundRequestKey struct{}

type waitForProbeRateLimiter struct {
	flowcontrol.RateLimiter
	probeSent <-chan struct{}
}

func (l waitForProbeRateLimiter) Wait(ctx context.Context) error {
	if ctx.Value(foregroundRequestKey{}) != nil {
		select {
		case <-l.probeSent:
		case <-ctx.Done():
			return fmt.Errorf("wait for the CBOR probe: %w", ctx.Err())
		}
	}

	return l.RateLimiter.Wait(ctx) //nolint:wrapcheck // Preserve the limiter's errors.
}

func TestProbeDoesNotConsumeTheFirstResourceRequestsToken(t *testing.T) {
	srv := cbortest.NewServer(t)
	srv.SetCBOR(true)

	probeSent := make(chan struct{})
	config := &rest.Config{
		Host:        srv.URL,
		RateLimiter: waitForProbeRateLimiter{flowcontrol.NewTokenBucketRateLimiter(0.1, 1), probeSent},
	}
	config.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == cbortest.SelfSubjectReviewPath {
				close(probeSent)
			}

			return next.RoundTrip(req)
		})
	})

	c, err := NewClient(config)
	require.NoError(t, err)

	probeDone := make(chan error, 1)

	c.ProbeOnUse(func(_ Support, err error) { probeDone <- err })

	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), foregroundRequestKey{}, true), 5*time.Second)
	defer cancel()

	_, err = widgets(c).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)

	select {
	case err := <-probeDone:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("CBOR probe did not finish")
	}
}

// apimachinery before v0.36 cannot decode a list of more than 1024 objects.
func TestListLongerThanOldDecoderLimit(t *testing.T) {
	srv := cbortest.NewServer(t)
	srv.SetCBOR(true)
	srv.SetWidgets(2000)

	list, err := widgets(probedClient(t, srv)).List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)

	assert.Len(t, list.Items, 2000)
	assert.Equal(t, acceptHeader, srv.LastRequest().Accept)
	assert.Equal(t, runtime.ContentTypeCBOR, srv.LastRequest().Response)
}

// Switching to CBOR must not change the objects callers get.
func TestCBORDecodesAsJSON(t *testing.T) {
	ctx := context.Background()

	cborServer := cbortest.NewServer(t)
	cborServer.SetCBOR(true)

	jsonServer := cbortest.NewServer(t)

	cborClient := probedClient(t, cborServer)
	jsonClient := newClient(t, jsonServer.URL)

	fromCBOR, err := widgets(cborClient).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, runtime.ContentTypeCBOR, cborServer.LastRequest().Response)

	fromJSON, err := widgets(jsonClient).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, runtime.ContentTypeJSON, jsonServer.LastRequest().Response)

	assert.Equal(t, fromJSON, fromCBOR)
	assert.Equal(t, "Widget", fromCBOR.Items[0].GetKind(), "items of typed lists get the kind of the list")

	oneFromCBOR, err := widgets(cborClient).Get(ctx, "widget-1", metav1.GetOptions{})
	require.NoError(t, err)

	oneFromJSON, err := widgets(jsonClient).Get(ctx, "widget-1", metav1.GetOptions{})
	require.NoError(t, err)

	assert.Equal(t, oneFromJSON, oneFromCBOR)
}

func TestCBORPreservesJSONNumberTypes(t *testing.T) {
	obj := newWidget("numbers", map[string]any{
		"whole":    float64(3),
		"fraction": 3.25,
		"large":    math.Nextafter(float64(math.MaxInt64), 0),
		"limits":   []any{int64(math.MinInt64), int64(math.MaxInt64), uint64(math.MaxUint64), -float64(1 << 63)},
	})
	encodedCBOR, err := runtime.Encode(unstructuredEncoder, obj)
	require.NoError(t, err)

	encodedJSON, err := runtime.Encode(unstructured.UnstructuredJSONScheme, obj)
	require.NoError(t, err)

	var fromCBOR, fromJSON unstructured.Unstructured

	_, _, err = newSerializer(unstructuredCreater{}, unstructuredTyper{}).Decode(encodedCBOR, nil, &fromCBOR)
	require.NoError(t, err)

	_, _, err = unstructured.UnstructuredJSONScheme.Decode(encodedJSON, nil, &fromJSON)
	require.NoError(t, err)
	require.Equal(t, fromJSON, fromCBOR)

	whole, found, err := unstructured.NestedInt64(fromCBOR.Object, "spec", "whole")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, int64(3), whole)

	fraction, found, err := unstructured.NestedFloat64(fromCBOR.Object, "spec", "fraction")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, 3.25, fraction)
}

// A CBOR Status must become the same API error as a JSON one.
func TestErrorStatus(t *testing.T) {
	srv := cbortest.NewServer(t)
	srv.SetCBOR(true)

	_, err := widgets(probedClient(t, srv)).Get(context.Background(), "missing", metav1.GetOptions{})

	assert.True(t, apierrors.IsNotFound(err), err)
	assert.Equal(t, runtime.ContentTypeCBOR, srv.LastRequest().Response)
}

func TestWatch(t *testing.T) {
	cbortest.ForEachCBORFeatureCombination(t, func(t *testing.T) {
		status := &metav1.Status{
			TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
			Status:   metav1.StatusFailure,
			Reason:   metav1.StatusReasonExpired,
			Message:  "resource version expired",
			Code:     http.StatusGone,
		}

		srv := cbortest.NewServer(t)
		srv.SetCBOR(true)
		srv.SetWidgets(1)
		srv.SetWidgetDepth(150)
		srv.SetWatchError(status)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		resource := widgets(probedClient(t, srv))
		obj, err := resource.Get(ctx, "widget-0", metav1.GetOptions{})
		require.NoError(t, err)

		list, err := resource.List(ctx, metav1.ListOptions{})
		require.NoError(t, err)
		require.Equal(t, []unstructured.Unstructured{*obj}, list.Items)

		w, err := resource.Watch(ctx, metav1.ListOptions{})
		require.NoError(t, err)

		defer w.Stop()

		var events []watch.Event

		for event := range w.ResultChan() {
			events = append(events, event)
		}

		require.Equal(t, []watch.Event{
			{Type: watch.Added, Object: obj},
			{Type: watch.Error, Object: status},
		}, events)

		watched, ok := events[0].Object.(*unstructured.Unstructured)
		require.True(t, ok)

		whole, found, err := unstructured.NestedInt64(watched.Object, "spec", "whole")
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, int64(3), whole)
		assert.Equal(t, runtime.ContentTypeCBORSequence, srv.LastRequest().Response)
	})
}

func newWidget(name string, spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "example.com/v1",
		"kind":       "Widget",
		"metadata":   map[string]any{"name": name},
		"spec":       spec,
	}}
}

// probedClient returns a client that sends CBOR bodies.
func probedClient(t *testing.T, srv *cbortest.Server) *Client {
	t.Helper()

	c := newClient(t, srv.URL)

	support, err := c.Probe(context.Background())
	require.NoError(t, err)
	require.Equal(t, ResponsesAndRequests, support)

	return c
}

// lastTwo returns the last two requests the server received.
func lastTwo(srv *cbortest.Server) (cbortest.Request, cbortest.Request) {
	requests := srv.Requests()

	return requests[len(requests)-2], requests[len(requests)-1]
}

func TestCreateSendsCBORAfterProbe(t *testing.T) {
	featuretesting.SetFeatureDuringTest(t, features.ClientsAllowCBOR, true)
	featuretesting.SetFeatureDuringTest(t, features.ClientsPreferCBOR, true)

	ctx := context.Background()

	srv := cbortest.NewServer(t)
	srv.SetCBOR(true)

	c := newClient(t, srv.URL)
	obj := newWidget("new", map[string]any{"replicas": int64(3), "ratio": 0.5, "tags": []any{"a"}})

	_, err := widgets(c).Create(ctx, obj, metav1.CreateOptions{})
	require.NoError(t, err)
	assert.Equal(t, runtime.ContentTypeJSON, srv.LastRequest().ContentType, "before Probe the client talks JSON")
	assert.Equal(t, runtime.ContentTypeJSON, srv.LastRequest().Response, "before Probe the client talks JSON")

	support, err := c.Probe(ctx)
	require.NoError(t, err)
	require.Equal(t, ResponsesAndRequests, support)

	created, err := widgets(c).Create(ctx, obj, metav1.CreateOptions{})
	require.NoError(t, err)
	assert.Equal(t, runtime.ContentTypeCBOR, srv.LastRequest().ContentType)
	assert.Equal(t, runtime.ContentTypeCBOR, srv.LastRequest().Response)
	assert.Equal(t, obj.Object["spec"], created.Object["spec"])

	resource := widgets(c)
	updated, err := resource.Update(ctx, obj, metav1.UpdateOptions{})
	require.NoError(t, err)
	assert.Equal(t, obj, updated)
	assert.Equal(t, http.MethodPut, srv.LastRequest().Method)
	assert.Equal(t, cbortest.WidgetsPath+"/new", srv.LastRequest().Path)
	assert.Equal(t, runtime.ContentTypeCBOR, srv.LastRequest().ContentType)

	updated, err = resource.UpdateStatus(ctx, obj, metav1.UpdateOptions{})
	require.NoError(t, err)
	assert.Equal(t, obj, updated)
	assert.Equal(t, http.MethodPut, srv.LastRequest().Method)
	assert.Equal(t, cbortest.WidgetsPath+"/new/status", srv.LastRequest().Path)
	assert.Equal(t, runtime.ContentTypeCBOR, srv.LastRequest().ContentType)

	_, err = resource.Apply(ctx, obj.GetName(), obj, metav1.ApplyOptions{FieldManager: "test"})
	require.NoError(t, err)
	assert.Equal(t, string(types.ApplyYAMLPatchType), srv.LastRequest().ContentType)
	assert.Equal(t, runtime.ContentTypeCBOR, srv.LastRequest().Response)

	mergePatch, err := runtime.Encode(unstructured.UnstructuredJSONScheme, obj)
	require.NoError(t, err)

	_, err = resource.Patch(ctx, obj.GetName(), types.MergePatchType, mergePatch, metav1.PatchOptions{})
	require.NoError(t, err)
	assert.Equal(t, string(types.MergePatchType), srv.LastRequest().ContentType)

	patch, err := runtime.Encode(unstructuredEncoder, obj)
	require.NoError(t, err)
	_, err = resource.Patch(ctx, obj.GetName(), types.ApplyCBORPatchType, patch, metav1.PatchOptions{FieldManager: "test"})
	require.NoError(t, err)
	assert.Equal(t, string(types.ApplyCBORPatchType), srv.LastRequest().ContentType)
}

func TestCBORWritePreservesTopLevelItems(t *testing.T) {
	for _, contentType := range []string{runtime.ContentTypeJSON, runtime.ContentTypeCBOR} {
		t.Run(contentType, func(t *testing.T) {
			srv := cbortest.NewServer(t)
			srv.SetCBOR(contentType == runtime.ContentTypeCBOR)

			ctx := context.Background()
			c := newClient(t, srv.URL)
			_, err := c.Probe(ctx)
			require.NoError(t, err)

			resource := widgets(c)

			for name, items := range map[string]any{
				"array-items": []any{map[string]any{"name": "first"}},
				"null-items":  nil,
			} {
				t.Run(name, func(t *testing.T) {
					obj := newWidget(name, map[string]any{"enabled": true})
					obj.Object["items"] = items

					created, err := resource.Create(ctx, obj, metav1.CreateOptions{})
					require.NoError(t, err)
					assert.Equal(t, contentType, srv.LastRequest().ContentType)
					assert.Equal(t, obj, created)

					obj.SetLabels(map[string]string{"updated": "true"})

					updated, err := resource.Update(ctx, obj, metav1.UpdateOptions{})
					require.NoError(t, err)
					assert.Equal(t, contentType, srv.LastRequest().ContentType)
					assert.Equal(t, obj, updated)
				})
			}
		})
	}
}

// An API server that stops reading CBOR answers 415: the request is sent
// again in JSON, and later bodies go in JSON.
func TestCreateFallsBackToJSONOnUnsupportedMediaType(t *testing.T) {
	ctx := context.Background()

	srv := cbortest.NewServer(t)
	srv.SetCBOR(true)

	c := probedClient(t, srv)
	obj := newWidget("new", map[string]any{"replicas": int64(3)})

	srv.SetCBOR(false)

	_, err := widgets(c).Create(ctx, obj, metav1.CreateOptions{})
	require.NoError(t, err)

	rejected, repeated := lastTwo(srv)
	assert.Equal(t, runtime.ContentTypeCBOR, rejected.ContentType)
	assert.Equal(t, http.StatusUnsupportedMediaType, rejected.Status)
	assert.Equal(t, runtime.ContentTypeJSON, repeated.ContentType)
	assert.Equal(t, http.StatusCreated, repeated.Status)

	_, err = widgets(c).Create(ctx, obj, metav1.CreateOptions{})
	require.NoError(t, err)
	assert.Equal(t, runtime.ContentTypeJSON, srv.LastRequest().ContentType)
}

// During an upgrade Probe may reach an API server of v1.36 and a later request
// an older one, which rejects a large CBOR body with 400. The request is sent
// again in JSON, and later bodies go in JSON.
func TestCreateFallsBackToJSONOnOlderAPIServer(t *testing.T) {
	ctx := context.Background()

	srv := cbortest.NewServer(t)
	srv.SetCBOR(true)

	c := probedClient(t, srv)

	srv.SetSmallBodies(true)

	labels := make(map[string]any, largeMap)
	for i := range largeMap {
		labels["label-"+strconv.Itoa(i)] = "x"
	}

	_, err := widgets(c).Create(ctx, newWidget("large", map[string]any{"labels": labels}), metav1.CreateOptions{})
	require.NoError(t, err)

	rejected, repeated := lastTwo(srv)
	assert.Equal(t, runtime.ContentTypeCBOR, rejected.ContentType)
	assert.Equal(t, http.StatusBadRequest, rejected.Status)
	assert.Equal(t, runtime.ContentTypeJSON, repeated.ContentType)
	assert.Equal(t, http.StatusCreated, repeated.Status)

	_, err = widgets(c).Create(ctx, newWidget("small", nil), metav1.CreateOptions{})
	require.NoError(t, err)
	assert.Equal(t, runtime.ContentTypeJSON, srv.LastRequest().ContentType)
}

// A request that is wrong in any format must not turn CBOR bodies off.
func TestValidationBadRequestDoesNotRetryGeneratedName(t *testing.T) {
	ctx := context.Background()

	srv := cbortest.NewServer(t)
	srv.SetCBOR(true)

	c := probedClient(t, srv)

	obj := newWidget("", nil)
	obj.SetGenerateName(cbortest.BadRequestName + "-")

	_, err := widgets(c).Create(ctx, obj, metav1.CreateOptions{})
	assert.True(t, apierrors.IsBadRequest(err), err)
	assert.Contains(t, err.Error(), http.StatusText(http.StatusBadRequest))

	rejected := srv.LastRequest()
	assert.Equal(t, runtime.ContentTypeCBOR, rejected.ContentType)
	assert.Equal(t, http.StatusBadRequest, rejected.Status)
	assert.Equal(t, 1, srv.RequestsTo(cbortest.WidgetsPath))

	_, err = widgets(c).Create(ctx, newWidget("good", nil), metav1.CreateOptions{})
	require.NoError(t, err)
	assert.Equal(t, runtime.ContentTypeCBOR, srv.LastRequest().ContentType)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestTransientJSONRetryErrorKeepsCBORBodies(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			support := &atomic.Int32{}
			support.Store(int32(ResponsesAndRequests))

			statuses := []int{http.StatusBadRequest, status, http.StatusOK}

			var contentTypes []string

			transport := bodyTransport{
				support:   support,
				fallbacks: make(map[string]writeFallback),
				now:       time.Now,
				next: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					defer req.Body.Close()

					require.Less(t, len(contentTypes), len(statuses))

					code := statuses[len(contentTypes)]
					contentTypes = append(contentTypes, req.Header.Get("Content-Type"))

					resp := &http.Response{StatusCode: code, Body: http.NoBody}
					if code == http.StatusBadRequest {
						resp.Header = http.Header{"Content-Type": []string{runtime.ContentTypeJSON}}
						resp.Body = io.NopCloser(strings.NewReader(`{"kind":"Status","apiVersion":"v1","reason":"BadRequest",
							"message":"Widget in version \"v1\" cannot be handled as a Widget: cbor: exceeded max nested level 64","code":400}`))
					}

					return resp, nil
				}),
			}

			for _, want := range []int{status, http.StatusOK} {
				body := strings.NewReader(`{"apiVersion":"example.com/v1","kind":"Widget"}`)
				req := httptest.NewRequest(http.MethodPut, cbortest.WidgetsPath+"/widget-0/status", body)
				req.Header.Set("Content-Type", runtime.ContentTypeJSON)
				req.Header.Set("Accept", acceptHeader)

				resp, err := transport.RoundTrip(req)
				require.NoError(t, err)
				assert.Equal(t, want, resp.StatusCode)
				assert.NoError(t, resp.Body.Close())
			}

			assert.Equal(t, []string{runtime.ContentTypeCBOR, runtime.ContentTypeJSON, runtime.ContentTypeCBOR}, contentTypes)
		})
	}
}

func TestWriteFallbackIsScopedToAPIGroupVersionAndExpires(t *testing.T) {
	const prefix = "/proxy/apis/v1"

	now := time.Now()
	support := &atomic.Int32{}
	support.Store(int32(ResponsesAndRequests))

	var contentTypes []string

	transport := bodyTransport{
		support:    support,
		pathPrefix: prefix,
		fallbacks:  make(map[string]writeFallback),
		now:        func() time.Time { return now },
		next: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			defer req.Body.Close()

			mediaType := req.Header.Get("Content-Type")
			contentTypes = append(contentTypes, mediaType)
			code := http.StatusCreated

			if strings.Contains(req.URL.Path, "/legacy.example/v1/") && mediaType == runtime.ContentTypeCBOR && len(contentTypes) == 1 {
				code = http.StatusUnsupportedMediaType
			}

			return &http.Response{StatusCode: code, Body: http.NoBody}, nil
		}),
	}

	send := func(resourcePath string) {
		t.Helper()

		req := httptest.NewRequest(http.MethodPost, prefix+resourcePath, strings.NewReader(`{"apiVersion":"example.com/v1","kind":"Widget"}`))
		req.Header.Set("Accept", acceptHeader)
		req.Header.Set("Content-Type", runtime.ContentTypeJSON)

		resp, err := transport.RoundTrip(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusCreated, resp.StatusCode)
	}

	send("/apis/legacy.example/v1/namespaces/default/widgets")
	send("/apis/legacy.example/v1/namespaces/default/gadgets")
	send("/apis/legacy.example/v2/namespaces/default/widgets")
	send("/api/v1/namespaces/default/configmaps")

	now = now.Add(writeFallbackTTL)

	send("/apis/legacy.example/v1/namespaces/default/widgets")

	assert.Equal(t, []string{
		runtime.ContentTypeCBOR, runtime.ContentTypeJSON,
		runtime.ContentTypeJSON, runtime.ContentTypeCBOR,
		runtime.ContentTypeCBOR, runtime.ContentTypeCBOR,
	}, contentTypes)
}

func TestOnlyOneWriteTriesCBORAfterCooldown(t *testing.T) {
	const scope = "apis/example.com/v1"

	now := time.Now()
	support := &atomic.Int32{}
	support.Store(int32(ResponsesAndRequests))

	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)

	var cborRequests atomic.Int32

	transport := bodyTransport{
		support:   support,
		fallbacks: map[string]writeFallback{scope: {retryAfter: now}},
		now:       func() time.Time { return now },
		next: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			_ = req.Body.Close()

			if req.Header.Get("Content-Type") == runtime.ContentTypeCBOR {
				if cborRequests.Add(1) == 1 {
					close(started)
				}

				select {
				case <-release:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}

				return &http.Response{StatusCode: http.StatusUnsupportedMediaType, Body: http.NoBody}, nil
			}

			return &http.Response{StatusCode: http.StatusCreated, Body: http.NoBody}, nil
		}),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	send := func() error {
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, cbortest.WidgetsPath,
			strings.NewReader(`{"apiVersion":"example.com/v1","kind":"Widget"}`))
		req.Header.Set("Accept", acceptHeader)
		req.Header.Set("Content-Type", runtime.ContentTypeJSON)

		resp, err := transport.RoundTrip(req)
		if err != nil {
			return fmt.Errorf("send test write: %w", err)
		}

		if err := resp.Body.Close(); err != nil {
			return fmt.Errorf("close test response: %w", err)
		}

		if resp.StatusCode != http.StatusCreated {
			return fmt.Errorf("expected 201, got %d", resp.StatusCode)
		}

		return nil
	}

	go func() { done <- send() }()

	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("CBOR trial did not start")
	}

	for range 8 {
		require.NoError(t, send(), "writes should continue while the CBOR trial runs")
	}

	close(release)
	require.NoError(t, <-done)
	require.NoError(t, send(), "writes should remain on JSON after a failed trial")
	assert.Equal(t, int32(1), cborRequests.Load())
}

// probeOnUse plans calls of Probe without waiting between them and returns
// the errors they report.
func probeOnUse(t *testing.T, c *Client) <-chan error {
	t.Helper()
	t.Cleanup(SetRetryIntervals(time.Nanosecond, time.Nanosecond))

	results := make(chan error, 100)

	c.ProbeOnUse(func(_ Support, err error) { results <- err })

	return results
}

// nextResult uses the client, which starts a planned call of Probe, and
// returns what the call reports.
func nextResult(t *testing.T, c *Client, results <-chan error) error {
	t.Helper()

	_, _ = widgets(c).List(context.Background(), metav1.ListOptions{})

	select {
	case err := <-results:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Probe was not called again")

		return nil
	}
}

// An API server that could not be asked is asked again while the client is
// used, and the same client switches to CBOR once the server answers.
func TestProbeOnUseSwitchesToCBOR(t *testing.T) {
	ctx := context.Background()

	srv := cbortest.NewServer(t)
	srv.SetCBOR(true)
	srv.SetUnavailable(true)

	c := newClient(t, srv.URL)

	_, err := c.Probe(ctx)
	require.Error(t, err)

	results := probeOnUse(t, c)

	require.Error(t, nextResult(t, c, results), "the server is still unavailable")
	require.Error(t, nextResult(t, c, results), "the server is still unavailable")

	srv.SetUnavailable(false)

	require.NoError(t, nextResult(t, c, results))

	_, err = widgets(c).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Equal(t, runtime.ContentTypeCBOR, srv.LastRequest().Response)

	_, err = widgets(c).Create(ctx, newWidget("new", nil), metav1.CreateOptions{})
	require.NoError(t, err)
	assert.Equal(t, runtime.ContentTypeCBOR, srv.LastRequest().ContentType)
}

func TestProbeOnUseRechecksAfterUpgrade(t *testing.T) {
	srv := cbortest.NewServer(t)

	c := newClient(t, srv.URL)
	results := probeOnUse(t, c)

	require.NoError(t, nextResult(t, c, results))
	assert.Equal(t, None, Support(c.support.Load()))

	srv.SetCBOR(true)

	require.NoError(t, nextResult(t, c, results))
	assert.Equal(t, ResponsesAndRequests, Support(c.support.Load()))
}

func TestProbeOnUseWaitsForTheIntervalBeforeRetrying(t *testing.T) {
	srv := cbortest.NewServer(t)
	srv.SetUnavailable(true)

	c := newClient(t, srv.URL)
	results := make(chan error, 1)

	c.ProbeOnUse(func(_ Support, err error) { results <- err })

	assert.Zero(t, srv.RequestsTo(cbortest.SelfSubjectReviewPath))
	require.Error(t, nextResult(t, c, results))

	_, _ = widgets(c).List(context.Background(), metav1.ListOptions{})

	assert.Equal(t, 1, srv.RequestsTo(cbortest.SelfSubjectReviewPath))
}
