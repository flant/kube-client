// Package cbor lets the dynamic client of client-go talk CBOR to API servers
// that support it, with client-go v0.32 and later.
//
// client-go itself reads and writes CBOR only while its process-wide feature
// gates ClientsAllowCBOR and ClientsPreferCBOR are on, which changes every
// client in the process, and before v0.36 its decoder rejects arrays and maps
// with more than 1024 elements, so it cannot read a list of more than 1024
// objects. This package leaves the gates alone: once the API server confirms
// CBOR, it asks for CBOR in each request, decodes it without that limit and
// converts request bodies to CBOR in the transport.
package cbor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	apicbor "k8s.io/apimachinery/pkg/runtime/serializer/cbor"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// Support is what an API server can do with CBOR.
type Support int32

const (
	// None means the API server talks only JSON.
	None Support = iota
	// Responses means the API server sends CBOR but rejects CBOR bodies with
	// more than 1024 elements in an array or map, as servers before v1.36 do.
	Responses
	// ResponsesAndRequests means the API server sends and reads CBOR.
	ResponsesAndRequests
)

const (
	probeTimeout     = 5 * time.Second
	writeFallbackTTL = 5 * time.Minute
)

// Intervals between the calls of Probe that ProbeLater makes.
var (
	retryMinInterval = 10 * time.Second
	retryMaxInterval = 5 * time.Minute
)

// SetRetryIntervals changes the intervals between background calls of Probe
// scheduled after it, and returns a function that
// restores them. It is meant for tests.
func SetRetryIntervals(minInterval, maxInterval time.Duration) func() {
	oldMin, oldMax := retryMinInterval, retryMaxInterval
	retryMinInterval, retryMaxInterval = minInterval, maxInterval

	return func() {
		retryMinInterval, retryMaxInterval = oldMin, oldMax
	}
}

// acceptHeader prefers CBOR; an API server without it answers in JSON.
const acceptHeader = "application/cbor;q=1,application/json;q=0.9"

// selfSubjectReviewPath is asked about CBOR: every authenticated user may
// create a SelfSubjectReview, and nothing is stored.
const selfSubjectReviewPath = "/apis/authentication.k8s.io/v1/selfsubjectreviews"

// largeMap is one entry more than API servers before v1.36 accept in a CBOR map.
const largeMap = 1025

// selfDescribedCBOR starts everything the CBOR encoder of apimachinery writes.
var selfDescribedCBOR = []byte{0xd9, 0xd9, 0xf7}

// unstructuredEncoder writes CBOR as the dynamic client of client-go does.
var unstructuredEncoder = apicbor.NewSerializer(unstructuredCreater{}, unstructuredTyper{})

// Client is a dynamic client that talks JSON until Probe finds that the API
// server supports CBOR. Then it asks for CBOR responses and, if the server
// reads CBOR, sends create and update bodies in CBOR.
type Client struct {
	dynamic.Interface

	rest    *rest.RESTClient
	support *atomic.Int32
	retry   *retrier
}

// NewClient creates a Client. It makes no requests.
func NewClient(config *rest.Config) (*Client, error) {
	cfg := dynamicJSONConfig(config)
	cfg.NegotiatedSerializer = newNegotiatedSerializer(cfg.NegotiatedSerializer)

	baseURL, _, err := rest.DefaultServerUrlFor(cfg)
	if err != nil {
		return nil, fmt.Errorf("determine the Kubernetes API path: %w", err)
	}

	support := &atomic.Int32{}

	cfg.Wrap(func(rt http.RoundTripper) http.RoundTripper {
		return &bodyTransport{
			next:       rt,
			support:    support,
			pathPrefix: strings.TrimSuffix(path.Clean("/"+baseURL.Path), "/"),
			fallbacks:  make(map[string]writeFallback),
			now:        time.Now,
		}
	})

	rc, err := rest.UnversionedRESTClientFor(cfg)
	if err != nil {
		return nil, fmt.Errorf("create unversioned REST client: %w", err)
	}

	c := &Client{
		rest:    rc,
		support: support,
		retry:   &retrier{},
	}
	c.retry.probe = c.Probe
	c.Interface = dynamicClient{dynamic.New(acceptCBOR{RESTClient: rc, support: c.support, retry: c.retry})}

	return c, nil
}

// NewJSONClient creates a dynamic client with JSON request and response defaults.
func NewJSONClient(config *rest.Config) (dynamic.Interface, error) {
	rc, err := rest.UnversionedRESTClientFor(dynamicJSONConfig(config))
	if err != nil {
		return nil, fmt.Errorf("create unversioned REST client: %w", err)
	}

	return dynamicClient{dynamic.New(rc)}, nil
}

func dynamicJSONConfig(config *rest.Config) *rest.Config {
	cfg := dynamic.ConfigFor(config)
	cfg.ContentType = runtime.ContentTypeJSON
	cfg.AcceptContentTypes = runtime.ContentTypeJSON
	// As dynamic.NewForConfigAndClient does: the dynamic client builds
	// absolute paths.
	cfg.GroupVersion = nil
	cfg.APIPath = "/if-you-see-this-search-for-the-break"

	return cfg
}

// ProbeOnUse checks for CBOR in the background when the dynamic client is used.
// Errors are retried with backoff; incomplete support is rechecked periodically
// until the server can handle both CBOR reads and writes.
func (c *Client) ProbeOnUse(report func(Support, error)) {
	c.retry.plan(report)
}

// Probe asks the API server what it can do with CBOR and switches c to it. It
// creates up to two SelfSubjectReviews.
//
// A 406 rejects CBOR responses. A 400 or 415 on a CBOR body is checked
// again with a JSON body to detect whether CBOR responses are supported.
func (c *Client) Probe(ctx context.Context) (Support, error) {
	// API servers before v1.36 reject this body with 400: their CBOR decoder
	// accepts at most 1024 entries in a map.
	err := c.createReview(ctx, runtime.ContentTypeCBOR, largeMap)

	switch {
	case err == nil:
		c.support.Store(int32(ResponsesAndRequests))

		return ResponsesAndRequests, nil
	case apierrors.IsNotAcceptable(err):
		c.support.Store(int32(None))
		return None, nil
	case !apierrors.IsBadRequest(err) && !apierrors.IsUnsupportedMediaType(err):
		return None, err
	}

	err = c.createReview(ctx, runtime.ContentTypeJSON, 0)

	switch {
	case err == nil:
		c.support.Store(int32(Responses))

		return Responses, nil
	case apierrors.IsNotAcceptable(err):
		c.support.Store(int32(None))
		return None, nil
	}

	return None, err
}

// createReview creates a SelfSubjectReview with a body in contentType that
// has the given number of annotations and asks for the answer in CBOR. It
// fails unless the answer is CBOR that c can decode.
func (c *Client) createReview(ctx context.Context, contentType string, annotations int) error {
	body, err := reviewBody(contentType, annotations)
	if err != nil {
		return err
	}

	result := c.rest.Post().
		AbsPath(selfSubjectReviewPath).
		// The retrier already limits probe frequency and concurrency. Keep
		// probes out of the resource requests' rate budget.
		Throttle(nil).
		MaxRetries(0).
		SetHeader("Content-Type", contentType).
		SetHeader("Accept", runtime.ContentTypeCBOR).
		Body(body).
		Do(ctx)
	if err := result.Error(); err != nil {
		return fmt.Errorf("create SelfSubjectReview with %s: %w", contentType, err)
	}

	raw, err := result.Raw()
	if err != nil {
		return fmt.Errorf("read SelfSubjectReview response: %w", err)
	}

	if !bytes.HasPrefix(raw, selfDescribedCBOR) {
		return errors.New("the API server did not answer in CBOR")
	}

	var review unstructured.Unstructured
	if err := result.Into(&review); err != nil {
		return fmt.Errorf("decode the CBOR answer of the API server: %w", err)
	}

	if review.GetKind() != "SelfSubjectReview" {
		return fmt.Errorf("the API server answered with %q instead of SelfSubjectReview", review.GetKind())
	}

	return nil
}

func reviewBody(contentType string, annotations int) ([]byte, error) {
	review := &unstructured.Unstructured{}
	review.SetAPIVersion("authentication.k8s.io/v1")
	review.SetKind("SelfSubjectReview")

	if annotations > 0 {
		values := make(map[string]string, annotations)
		for i := range annotations {
			values["kube-client-cbor-probe-"+strconv.Itoa(i)] = ""
		}

		review.SetAnnotations(values)
	}

	var encoder runtime.Encoder = unstructured.UnstructuredJSONScheme
	if contentType == runtime.ContentTypeCBOR {
		encoder = unstructuredEncoder
	}

	body, err := runtime.Encode(encoder, review)
	if err != nil {
		return nil, fmt.Errorf("encode SelfSubjectReview as %s: %w", contentType, err)
	}

	return body, nil
}

// acceptCBOR asks for CBOR in the requests of the dynamic client once the API
// server has confirmed it. client-go removes CBOR from the Accept header of a
// client while its feature gate is off, so the header is set on each request.
// Building a request also starts a due call of Probe scheduled by ProbeOnUse.
type acceptCBOR struct {
	*rest.RESTClient

	support *atomic.Int32
	retry   *retrier
}

func (c acceptCBOR) accept(req *rest.Request) *rest.Request {
	if Support(c.support.Load()) != None {
		req.SetHeader("Accept", acceptHeader)
	}

	c.retry.trigger()

	return req
}

func (c acceptCBOR) Verb(verb string) *rest.Request {
	return c.accept(c.RESTClient.Verb(verb))
}

func (c acceptCBOR) Post() *rest.Request {
	return c.Verb(http.MethodPost)
}

func (c acceptCBOR) Put() *rest.Request {
	return c.Verb(http.MethodPut)
}

func (c acceptCBOR) Patch(pt types.PatchType) *rest.Request {
	return c.accept(c.RESTClient.Patch(pt))
}

func (c acceptCBOR) Get() *rest.Request {
	return c.Verb(http.MethodGet)
}

func (c acceptCBOR) Delete() *rest.Request {
	return c.Verb(http.MethodDelete)
}

// retrier checks for full CBOR support while the dynamic client is in use.
type retrier struct {
	probe func(context.Context) (Support, error)

	planned atomic.Bool

	mu          sync.Mutex
	report      func(Support, error)
	running     bool
	next        time.Time
	interval    time.Duration
	maxInterval time.Duration
	lastSupport Support
	answered    bool
}

func (r *retrier) plan(report func(Support, error)) {
	r.mu.Lock()
	r.report = report
	r.interval = retryMinInterval
	r.maxInterval = retryMaxInterval
	r.next = time.Time{}
	r.planned.Store(true)
	r.mu.Unlock()
}

func (r *retrier) trigger() {
	if !r.planned.Load() {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.planned.Load() || r.running || time.Now().Before(r.next) {
		return
	}

	r.running = true

	go r.run()
}

func (r *retrier) run() {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()

	support, err := r.probe(ctx)

	r.mu.Lock()
	r.running = false
	report := r.report

	switch {
	case err != nil:
		r.next = time.Now().Add(min(wait.Jitter(r.interval, 0.2), r.maxInterval))
		r.interval = min(2*r.interval, r.maxInterval)
	case support == ResponsesAndRequests:
		r.planned.Store(false)
	default:
		r.next = time.Now().Add(r.maxInterval)
	}

	if err == nil {
		if r.answered && r.lastSupport == support {
			report = nil
		}

		r.answered = true
		r.lastSupport = support
	}

	r.mu.Unlock()

	if report != nil {
		report(support, err)
	}
}

// bodyTransport sends the JSON bodies of create and update requests in CBOR
// while enabled: client-go writes CBOR bodies only while its feature gate is
// on.
//
// A 415 or a recognized CBOR decoder limit error triggers a JSON retry.
// A 415, or a successful retry after a decoder limit error, starts a cooldown
// for the API group/version. One request tests CBOR again after the cooldown.
type bodyTransport struct {
	next       http.RoundTripper
	support    *atomic.Int32
	pathPrefix string
	now        func() time.Time

	mu        sync.Mutex
	fallbacks map[string]writeFallback
}

type writeFallback struct {
	retryAfter time.Time
	checking   bool
}

func (t *bodyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if Support(t.support.Load()) != ResponsesAndRequests || req.Header.Get("Accept") != acceptHeader || !isJSONWrite(req) {
		return t.next.RoundTrip(req)
	}

	resourcePath, ok := strings.CutPrefix(req.URL.Path, t.pathPrefix)
	if !ok {
		return t.next.RoundTrip(req)
	}

	scope := apiGroupVersion(resourcePath)
	if scope == "" {
		return t.next.RoundTrip(req)
	}

	allowed, trial := t.beginCBORWrite(scope)
	if !allowed {
		return t.next.RoundTrip(req)
	}

	confirmed := false

	if trial {
		defer func() { t.finishCBORTrial(scope, confirmed) }()
	}

	jsonBody, err := io.ReadAll(req.Body)
	_ = req.Body.Close()

	if err != nil {
		return nil, fmt.Errorf("read JSON request body: %w", err)
	}

	cborBody, err := jsonToCBOR(jsonBody)
	if err != nil {
		// For example, an object without a kind, which the dynamic client
		// allows: send it as it is.
		return t.next.RoundTrip(withBody(req, runtime.ContentTypeJSON, jsonBody))
	}

	resp, err := t.next.RoundTrip(withBody(req, runtime.ContentTypeCBOR, cborBody))
	if err != nil {
		return resp, err
	}

	confirmed = resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices

	switch {
	case resp.StatusCode == http.StatusUnsupportedMediaType:
		t.deferCBOR(scope)
	case resp.StatusCode == http.StatusBadRequest && isCBORLimitError(resp):
	default:
		return resp, nil
	}

	if resp.Body != nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}

	retry, err := t.next.RoundTrip(withBody(req, runtime.ContentTypeJSON, jsonBody))
	if resp.StatusCode == http.StatusBadRequest && err == nil && retry.StatusCode >= http.StatusOK && retry.StatusCode < http.StatusMultipleChoices {
		t.deferCBOR(scope)
	}

	return retry, err
}

type bufferedResponseBody struct {
	*bufio.Reader
	io.Closer
}

// isCBORLimitError matches the Kubernetes decoding error emitted by older
// servers when their CBOR decoder rejects a body before applying the write.
// Preserve the response for client-go when the status is unrelated.
func isCBORLimitError(resp *http.Response) bool {
	const maxStatusSize = 16 << 10

	if resp.Body == nil || resp.ContentLength > maxStatusSize {
		return false
	}

	var unmarshal func([]byte, any) error

	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch mediaType {
	case runtime.ContentTypeJSON:
		unmarshal = json.Unmarshal
	case runtime.ContentTypeCBOR:
		unmarshal = decodeMode.Unmarshal
	default:
		return false
	}

	reader := bufio.NewReaderSize(resp.Body, maxStatusSize+1)
	resp.Body = &bufferedResponseBody{Reader: reader, Closer: resp.Body}

	data, err := reader.Peek(maxStatusSize + 1)
	if err != io.EOF {
		return false
	}

	var status metav1.Status
	if err := unmarshal(data, &status); err != nil || status.Kind != "Status" || status.Reason != metav1.StatusReasonBadRequest {
		return false
	}

	prefix, _, ok := strings.Cut(status.Message, ": cbor: exceeded max ")

	return ok && (strings.HasPrefix(prefix, "the object provided is unrecognized (must be of type ") ||
		strings.Contains(prefix, " cannot be handled as a "))
}

// apiGroupVersion returns the API prefix through the version, without the
// namespace, resource name, or subresource.
func apiGroupVersion(requestPath string) string {
	parts := strings.SplitN(strings.TrimPrefix(requestPath, "/"), "/", 4)
	switch {
	case len(parts) >= 3 && parts[0] == "api":
		return parts[0] + "/" + parts[1]
	case len(parts) == 4 && parts[0] == "apis":
		return parts[0] + "/" + parts[1] + "/" + parts[2]
	default:
		return ""
	}
}

// beginCBORWrite reports whether to send CBOR and whether this write is the
// one allowed to try CBOR after an expired cooldown.
func (t *bodyTransport) beginCBORWrite(scope string) (bool, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	fallback, ok := t.fallbacks[scope]
	if !ok {
		return true, false
	}

	if fallback.checking || t.now().Before(fallback.retryAfter) {
		return false, false
	}

	fallback.checking = true
	t.fallbacks[scope] = fallback

	return true, true
}

func (t *bodyTransport) finishCBORTrial(scope string, confirmed bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.fallbacks[scope].checking {
		return
	}

	if confirmed {
		delete(t.fallbacks, scope)
		return
	}

	t.fallbacks[scope] = writeFallback{retryAfter: t.now().Add(writeFallbackTTL)}
}

func (t *bodyTransport) deferCBOR(scope string) {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.fallbacks[scope] = writeFallback{retryAfter: t.now().Add(writeFallbackTTL)}
}

func isJSONWrite(req *http.Request) bool {
	if req.Method != http.MethodPost && req.Method != http.MethodPut {
		return false
	}

	if req.Body == nil || req.Body == http.NoBody {
		return false
	}

	mediaType, _, err := mime.ParseMediaType(req.Header.Get("Content-Type"))

	return err == nil && mediaType == runtime.ContentTypeJSON
}

// withBody returns a copy of req with the given body.
func withBody(req *http.Request, contentType string, body []byte) *http.Request {
	out := req.Clone(req.Context())
	out.Body = io.NopCloser(bytes.NewReader(body))
	out.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	out.ContentLength = int64(len(body))
	out.Header.Set("Content-Type", contentType)

	return out
}

// jsonToCBOR converts an object as the dynamic client of client-go does when
// it writes CBOR itself: through Unstructured.
func jsonToCBOR(data []byte) ([]byte, error) {
	var obj unstructured.Unstructured

	_, _, err := unstructured.UnstructuredJSONScheme.Decode(data, nil, &obj)
	if err != nil {
		return nil, fmt.Errorf("decode JSON request body: %w", err)
	}

	body, err := runtime.Encode(unstructuredEncoder, &obj)
	if err != nil {
		return nil, fmt.Errorf("encode request body as CBOR: %w", err)
	}

	return body, nil
}
