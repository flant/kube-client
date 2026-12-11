package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsclient "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset/typed/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"

	"github.com/flant/kube-client/internal/cbor/cbortest"
)

var configMapsGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

func TestCBORIntegration(t *testing.T) {
	kubeconfig := os.Getenv("KUBE_CLIENT_CBOR_TEST_KUBECONFIG")
	if kubeconfig == "" {
		t.Skip("set KUBE_CLIENT_CBOR_TEST_KUBECONFIG to run against a test kube-apiserver")
	}

	enabled, err := strconv.ParseBool(os.Getenv("KUBE_CLIENT_CBOR_TEST_ENABLED"))
	require.NoError(t, err, "set KUBE_CLIENT_CBOR_TEST_ENABLED to match the server's CBORServingAndStorage gate")

	adminConfig, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	require.NoError(t, err)

	admin, err := kubernetes.NewForConfig(adminConfig)
	require.NoError(t, err)

	version, err := admin.Discovery().ServerVersion()
	require.NoError(t, err)
	require.Equal(t, "1", version.Major)
	require.Contains(t, []string{"35", "36"}, version.Minor)

	t.Logf("kube-apiserver %s with CBORServingAndStorage=%t", version.GitVersion, enabled)
	t.Setenv("FLANT_KUBE_CLIENT_IN_MEMORY_DISCOVERY_CACHE", "1")

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	cfg, namespace, widgets := cborIntegrationServiceAccount(ctx, t, admin, adminConfig)
	t.Run("negotiation", func(t *testing.T) {
		testRealCBORNegotiation(ctx, t, cfg, namespace, widgets, enabled, version.Minor == "36")
	})

	t.Run("probe failure", func(t *testing.T) {
		testRealCBORFallback(ctx, t, cfg, namespace)
	})
}

func cborIntegrationServiceAccount(ctx context.Context, t *testing.T, admin *kubernetes.Clientset, adminConfig *rest.Config) (*rest.Config, string, schema.GroupVersionResource) {
	t.Helper()

	ns, err := admin.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "kube-client-cbor-"},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		assert.NoError(t, admin.CoreV1().Namespaces().Delete(ctx, ns.Name, metav1.DeleteOptions{}))
	})

	const name = "probe"

	widgets := createCBORIntegrationCRD(ctx, t, adminConfig, ns.Name+".example.com")

	accounts := admin.CoreV1().ServiceAccounts(ns.Name)
	_, err = accounts.Create(ctx, &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: name},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	_, err = admin.RbacV1().Roles(ns.Name).Create(ctx, &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get", "list", "watch", "create", "update"}},
			{APIGroups: []string{widgets.Group}, Resources: []string{widgets.Resource}, Verbs: []string{"get", "create", "update"}},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	_, err = admin.RbacV1().RoleBindings(ns.Name).Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: name, Namespace: ns.Name}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	token, err := accounts.CreateToken(ctx, name, &authv1.TokenRequest{}, metav1.CreateOptions{})
	require.NoError(t, err)

	cfg := rest.AnonymousClientConfig(adminConfig)
	cfg.BearerToken = token.Status.Token

	serviceClient, err := kubernetes.NewForConfig(cfg)
	require.NoError(t, err)

	review, err := serviceClient.AuthenticationV1().SelfSubjectReviews().Create(ctx, &authv1.SelfSubjectReview{}, metav1.CreateOptions{})
	require.NoError(t, err)
	require.Equal(t, "system:serviceaccount:"+ns.Name+":"+name, review.Status.UserInfo.Username)

	require.Eventually(t, func() bool {
		_, err := serviceClient.CoreV1().ConfigMaps(ns.Name).List(ctx, metav1.ListOptions{})
		return err == nil
	}, 5*time.Second, 50*time.Millisecond, "wait for the namespaced role binding")

	return cfg, ns.Name, widgets
}

type cborTestRoundTripper func(*http.Request) (*http.Response, error)

func (fn cborTestRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

type cborTestExchange struct {
	path     string
	request  string
	response string
	status   int
}

func testRealCBORNegotiation(ctx context.Context, t *testing.T, cfg *rest.Config, namespace string, widgets schema.GroupVersionResource, enabled, largeBodies bool) {
	t.Helper()

	cfg = rest.CopyConfig(cfg)

	exchanges := make(chan cborTestExchange, 32)
	probes := make(chan cborTestExchange, 2)

	cfg.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return cborTestRoundTripper(func(req *http.Request) (*http.Response, error) {
			resp, err := next.RoundTrip(req)
			if err == nil {
				request, _, _ := mime.ParseMediaType(req.Header.Get("Content-Type"))
				response, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))

				exchange := cborTestExchange{
					path:     req.URL.Path,
					request:  request,
					response: response,
					status:   resp.StatusCode,
				}

				if exchange.path == cbortest.SelfSubjectReviewPath {
					probes <- exchange
				} else {
					exchanges <- exchange
				}
			}

			return resp, err
		})
	})

	c := New()
	c.WithRestConfig(cfg)
	require.NoError(t, c.Init())

	require.Empty(t, probes, "Init must not probe")
	require.Empty(t, exchanges, "Init must not make requests")

	cms := c.Dynamic().Resource(configMapsGVR).Namespace(namespace)
	list, err := cms.List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	require.Equal(t, runtime.ContentTypeJSON, (<-exchanges).response)

	probe := waitForCBORProbe(ctx, t, probes)
	require.Equal(t, cbortest.SelfSubjectReviewPath, probe.path)
	require.Equal(t, runtime.ContentTypeCBOR, probe.request)

	switch {
	case !enabled:
		require.Contains(t, []int{http.StatusNotAcceptable, http.StatusUnsupportedMediaType}, probe.status)

		if probe.status == http.StatusUnsupportedMediaType {
			fallback := waitForCBORProbe(ctx, t, probes)
			require.Equal(t, runtime.ContentTypeJSON, fallback.request)
			require.Equal(t, http.StatusNotAcceptable, fallback.status)
		}
	case !largeBodies:
		require.Equal(t, http.StatusBadRequest, probe.status)

		fallback := waitForCBORProbe(ctx, t, probes)
		require.Equal(t, cbortest.SelfSubjectReviewPath, fallback.path)
		require.Equal(t, runtime.ContentTypeJSON, fallback.request)
		require.Equal(t, runtime.ContentTypeCBOR, fallback.response)
		require.Equal(t, http.StatusCreated, fallback.status)
	default:
		require.Equal(t, http.StatusCreated, probe.status)
		require.Equal(t, runtime.ContentTypeCBOR, probe.response)
	}

	readType, watchType, writeType := runtime.ContentTypeJSON, runtime.ContentTypeJSON, runtime.ContentTypeJSON
	if enabled {
		readType, watchType = runtime.ContentTypeCBOR, runtime.ContentTypeCBORSequence
		if largeBodies {
			writeType = runtime.ContentTypeCBOR
		}
	}

	if enabled {
		require.Eventually(t, func() bool {
			_, err := cms.List(ctx, metav1.ListOptions{})

			return err == nil && (<-exchanges).response == readType
		}, 5*time.Second, 10*time.Millisecond)
	}

	stream, err := cms.Watch(ctx, metav1.ListOptions{ResourceVersion: list.GetResourceVersion()})
	require.NoError(t, err)
	require.Equal(t, watchType, (<-exchanges).response)

	defer stream.Stop()

	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "cbor-probe"},
		"data":       map[string]any{"value": "before"},
	}}
	created, err := cms.Create(ctx, obj, metav1.CreateOptions{})
	require.NoError(t, err)

	creation := <-exchanges
	require.Equal(t, writeType, creation.request)
	require.Equal(t, readType, creation.response)

	require.Equal(t, created, readCBORWatchEvent(ctx, t, stream, watch.Added))
	stream.Stop()

	watchList, err := cms.Watch(ctx, metav1.ListOptions{
		FieldSelector:        "metadata.name=" + created.GetName(),
		SendInitialEvents:    ptr.To(true),
		AllowWatchBookmarks:  true,
		ResourceVersionMatch: metav1.ResourceVersionMatchNotOlderThan,
	})
	require.NoError(t, err)
	require.Equal(t, watchType, (<-exchanges).response)

	defer watchList.Stop()

	require.Equal(t, created, readCBORWatchEvent(ctx, t, watchList, watch.Added))

	bookmark := readCBORWatchEvent(ctx, t, watchList, watch.Bookmark)
	require.NotEmpty(t, bookmark.GetResourceVersion())
	require.Equal(t, "true", bookmark.GetAnnotations()[metav1.InitialEventsAnnotationKey])

	require.NoError(t, unstructured.SetNestedField(created.Object, "after", "data", "value"))

	updated, err := cms.Update(ctx, created, metav1.UpdateOptions{})
	require.NoError(t, err)

	update := <-exchanges
	require.Equal(t, writeType, update.request)
	require.Equal(t, readType, update.response)
	require.Equal(t, updated, readCBORWatchEvent(ctx, t, watchList, watch.Modified))

	fetched, err := cms.Get(ctx, updated.GetName(), metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, readType, (<-exchanges).response)
	require.Equal(t, updated, fetched)

	testCBORIntegrationCRDWrite(ctx, t, c, namespace, widgets, writeType, exchanges)
}

func waitForCBORProbe(ctx context.Context, t *testing.T, probes <-chan cborTestExchange) cborTestExchange {
	t.Helper()

	select {
	case probe := <-probes:
		return probe
	case <-ctx.Done():
		t.Fatal("dynamic client did not probe for CBOR")

		return cborTestExchange{}
	}
}

func readCBORWatchEvent(ctx context.Context, t *testing.T, stream watch.Interface, eventType watch.EventType) *unstructured.Unstructured {
	t.Helper()

	select {
	case event, open := <-stream.ResultChan():
		require.True(t, open, "watch closed before %s", eventType)
		require.Equal(t, eventType, event.Type, event.Object)

		obj, ok := event.Object.(*unstructured.Unstructured)
		require.True(t, ok, "unexpected watch object %T", event.Object)

		return obj
	case <-ctx.Done():
		t.Fatalf("real kube-apiserver did not send a %s event", eventType)

		return nil
	}
}

func createCBORIntegrationCRD(ctx context.Context, t *testing.T, cfg *rest.Config, group string) schema.GroupVersionResource {
	t.Helper()

	apiExt, err := apiextensionsclient.NewForConfig(cfg)
	require.NoError(t, err)

	crds := apiExt.CustomResourceDefinitions()
	gvr := schema.GroupVersionResource{Group: group, Version: "v1", Resource: "widgets"}
	crd, err := crds.Create(ctx, &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: gvr.Resource + "." + group},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: group,
			Names: apiextensionsv1.CustomResourceDefinitionNames{Kind: "Widget", Plural: gvr.Resource},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name: gvr.Version, Served: true, Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
					Type: "object",
					Properties: map[string]apiextensionsv1.JSONSchemaProps{
						"items": {
							Type: "array", Nullable: true,
							Items: &apiextensionsv1.JSONSchemaPropsOrArray{Schema: &apiextensionsv1.JSONSchemaProps{
								Type: "object",
								Properties: map[string]apiextensionsv1.JSONSchemaProps{
									"name": {Type: "string"},
								},
							}},
						},
					},
				}},
			}},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		assert.NoError(t, crds.Delete(ctx, crd.Name, metav1.DeleteOptions{}))
	})

	require.Eventually(t, func() bool {
		current, err := crds.Get(ctx, crd.Name, metav1.GetOptions{})
		if err != nil {
			return false
		}

		for _, condition := range current.Status.Conditions {
			if condition.Type == apiextensionsv1.Established && condition.Status == apiextensionsv1.ConditionTrue {
				return true
			}
		}

		return false
	}, 10*time.Second, 100*time.Millisecond, "wait for the Widget CRD to be established")

	return gvr
}

func testCBORIntegrationCRDWrite(ctx context.Context, t *testing.T, c *Client, namespace string, gvr schema.GroupVersionResource, writeType string, exchanges <-chan cborTestExchange) {
	t.Helper()

	resource := c.Dynamic().Resource(gvr).Namespace(namespace)
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gvr.GroupVersion().String(),
		"kind":       "Widget",
		"metadata":   map[string]any{"name": "null-items"},
		"items":      nil,
	}}
	created, err := resource.Create(ctx, obj, metav1.CreateOptions{FieldValidation: metav1.FieldValidationStrict})
	require.NoError(t, err)
	require.Equal(t, writeType, (<-exchanges).request)
	require.Contains(t, created.Object, "items")
	require.Nil(t, created.Object["items"])

	created.SetLabels(map[string]string{"updated": "true"})

	updated, err := resource.Update(ctx, created, metav1.UpdateOptions{FieldValidation: metav1.FieldValidationStrict})
	require.NoError(t, err)
	require.Equal(t, writeType, (<-exchanges).request)
	require.Contains(t, updated.Object, "items")
	require.Nil(t, updated.Object["items"])

	stored, err := resource.Get(ctx, obj.GetName(), metav1.GetOptions{})
	require.NoError(t, err)

	<-exchanges

	require.Equal(t, updated, stored)
}

func testRealCBORFallback(ctx context.Context, t *testing.T, cfg *rest.Config, namespace string) {
	t.Helper()

	for _, failure := range []struct {
		name   string
		code   int
		reason metav1.StatusReason
	}{
		{name: "forbidden", code: http.StatusForbidden, reason: metav1.StatusReasonForbidden},
		{name: "not found", code: http.StatusNotFound, reason: metav1.StatusReasonNotFound},
		{name: "timeout"},
	} {
		t.Run(failure.name, func(t *testing.T) {
			cfg := rest.CopyConfig(cfg)

			var reviews atomic.Int32

			listMedia := make(chan string, 1)
			probeDone := make(chan struct{}, 1)

			cfg.Wrap(func(next http.RoundTripper) http.RoundTripper {
				return cborTestRoundTripper(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path != cbortest.SelfSubjectReviewPath {
						resp, err := next.RoundTrip(req)
						if err == nil && req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/configmaps") {
							mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
							listMedia <- mediaType
						}

						return resp, err
					}

					reviews.Add(1)

					defer func() { probeDone <- struct{}{} }()

					if req.Body != nil {
						_ = req.Body.Close()
					}

					// Limit the injected fault to SelfSubjectReview. Resource
					// requests use the real API and the same ServiceAccount.
					if failure.code == 0 {
						<-req.Context().Done()
						return nil, req.Context().Err()
					}

					body, err := json.Marshal(metav1.Status{
						TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"},
						Status:   metav1.StatusFailure,
						Code:     int32(failure.code),
						Reason:   failure.reason,
						Message:  http.StatusText(failure.code),
					})
					if err != nil {
						return nil, fmt.Errorf("encode simulated SelfSubjectReview status: %w", err)
					}

					return &http.Response{
						StatusCode: failure.code,
						Header:     http.Header{"Content-Type": []string{runtime.ContentTypeJSON}},
						Body:       io.NopCloser(strings.NewReader(string(body))),
						Request:    req,
					}, nil
				})
			})

			c := New()
			c.WithRestConfig(cfg)
			require.NoError(t, c.Init())
			require.Zero(t, reviews.Load())

			_, err := c.Dynamic().Resource(configMapsGVR).Namespace(namespace).List(ctx, metav1.ListOptions{})
			require.NoError(t, err)
			require.Equal(t, runtime.ContentTypeJSON, <-listMedia)

			select {
			case <-probeDone:
				require.Equal(t, int32(1), reviews.Load())
			case <-ctx.Done():
				t.Fatal("CBOR probe did not finish")
			}
		})
	}
}
