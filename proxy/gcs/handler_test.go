package gcs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"cloud.google.com/go/storage"
	"google.golang.org/api/option"
	raw "google.golang.org/api/storage/v1"

	"github.com/ripta/ssp/proxy"
)

const (
	testBucket = "test-bucket"

	jsonObjectPrefix = "/storage/v1/b/" + testBucket + "/o/"
	xmlObjectPrefix  = "/" + testBucket + "/"
)

// leakyMessage carries the details a real GCS error message names: the bucket, the object, the
// service account, and its project. Every error the fake sends uses it, so an exact body check also
// proves none of it reaches the client.
const leakyMessage = "ssp-reader@secret-project.iam.gserviceaccount.com does not have storage.objects.get access to the Google Cloud Storage object test-bucket/secret.txt."

const xmlErrorFormat = `<?xml version='1.0' encoding='UTF-8'?><Error><Code>AccessDenied</Code><Message>Access denied.</Message><Details>%s</Details></Error>`

// newTestHandler builds a handler whose client sends both JSON and XML requests to endpoint. Retries
// are off, so a failed request fails once instead of backing off.
func newTestHandler(t *testing.T, endpoint string, hc *http.Client, opts proxy.Options) *handler {
	t.Helper()

	c, err := storage.NewClient(context.Background(),
		option.WithEndpoint(endpoint+"/storage/v1/"),
		option.WithoutAuthentication(),
		option.WithHTTPClient(hc),
	)
	if err != nil {
		t.Fatalf("creating storage client: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	c.SetRetry(storage.WithPolicy(storage.RetryNever))
	return &handler{Client: c, Bucket: testBucket, Options: opts}
}

// fakeObject is one object in a fakeGCS bucket. A nonzero MetadataStatus fails the JSON metadata
// lookup with that status. A nonzero ReadStatus lets the lookup succeed and fails the XML media
// download instead, as when the object changes between the two requests.
type fakeObject struct {
	Body  string
	Attrs raw.Object

	MetadataStatus int
	ReadStatus     int
}

// fakeGCS answers JSON object metadata lookups and XML media downloads for testBucket, keyed by
// object name.
type fakeGCS map[string]fakeObject

type jsonError struct {
	Error jsonErrorBody `json:"error"`
}

type jsonErrorBody struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (f fakeGCS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if name, ok := strings.CutPrefix(r.URL.Path, jsonObjectPrefix); ok {
		f.serveMetadata(w, name)
		return
	}

	if name, ok := strings.CutPrefix(r.URL.Path, xmlObjectPrefix); ok {
		f.serveMedia(w, name)
		return
	}

	http.Error(w, "unexpected request "+r.URL.Path, http.StatusBadRequest)
}

func (f fakeGCS) serveMetadata(w http.ResponseWriter, name string) {
	obj, ok := f[name]

	status := obj.MetadataStatus
	if !ok {
		status = http.StatusNotFound
	}

	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	if status != 0 {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(jsonError{Error: jsonErrorBody{Code: status, Message: leakyMessage}})
		return
	}

	attrs := obj.Attrs
	attrs.Bucket = testBucket
	attrs.Name = name
	attrs.Generation = 1
	attrs.Size = uint64(len(obj.Body))
	_ = json.NewEncoder(w).Encode(&attrs)
}

func (f fakeGCS) serveMedia(w http.ResponseWriter, name string) {
	obj, ok := f[name]

	status := obj.ReadStatus
	if !ok {
		status = http.StatusNotFound
	}

	if status != 0 {
		w.Header().Set("Content-Type", "application/xml; charset=UTF-8")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, xmlErrorFormat, leakyMessage)
		return
	}

	w.Header().Set("Content-Type", obj.Attrs.ContentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(obj.Body)))
	w.Header().Set("X-Goog-Generation", "1")
	_, _ = io.WriteString(w, obj.Body)
}

var fileAttrs = raw.Object{
	CacheControl:       "max-age=60",
	ContentDisposition: "inline",
	ContentLanguage:    "en",
	ContentType:        "text/plain",
	TimeCreated:        "2026-01-02T03:04:05Z",
}

// noObjectHeaders lists the passthrough headers with an empty value. A failed read must not send
// any of the object's headers, so an error response checks each one is absent.
var noObjectHeaders = map[string]string{
	"Cache-Control":       "",
	"Content-Disposition": "",
	"Content-Language":    "",
	"Last-Modified":       "",
}

var testBucketContents = fakeGCS{
	"file.txt": {
		Body:  "hello world",
		Attrs: fileAttrs,
	},
	"vanishing.txt": {
		Body:       "gone soon",
		Attrs:      fileAttrs,
		ReadStatus: http.StatusNotFound,
	},
	"flaky.txt": {
		Body:       "never arrives",
		Attrs:      fileAttrs,
		ReadStatus: http.StatusInternalServerError,
	},
	"empty.txt": {
		Attrs: raw.Object{ContentType: "text/plain"},
	},
	"secret.txt": {
		MetadataStatus: http.StatusForbidden,
	},
	"broken.txt": {
		MetadataStatus: http.StatusInternalServerError,
	},
	"unmodified.txt": {
		MetadataStatus: http.StatusNotModified,
	},
}

type serveHTTPTest struct {
	Name    string
	Path    string
	Options proxy.Options

	WantStatus int
	WantHeader map[string]string
	WantBody   string
}

var serveHTTPTests = []serveHTTPTest{
	{
		Name:       "object with passthrough headers",
		Path:       "/file.txt",
		WantStatus: http.StatusOK,
		WantHeader: map[string]string{
			"Cache-Control":       "max-age=60",
			"Content-Disposition": "inline",
			"Content-Language":    "en",
			"Content-Length":      "11",
			"Content-Type":        "text/plain",
			"Last-Modified":       "Fri, 02 Jan 2026 03:04:05 GMT",
		},
		WantBody: "hello world",
	},
	{
		Name:       "empty object",
		Path:       "/empty.txt",
		WantStatus: http.StatusNoContent,
	},
	{
		Name:       "object deleted between lookup and read is a 404",
		Path:       "/vanishing.txt",
		WantStatus: http.StatusNotFound,
		WantHeader: noObjectHeaders,
		WantBody:   "Not Found\n",
	},
	{
		Name:       "read failure passes through without the GCS message",
		Path:       "/flaky.txt",
		WantStatus: http.StatusInternalServerError,
		WantHeader: noObjectHeaders,
		WantBody:   "Internal Server Error\n",
	},
	{
		Name:       "missing object is a 404",
		Path:       "/nope.txt",
		WantStatus: http.StatusNotFound,
		WantBody:   "Not Found\n",
	},
	{
		Name:       "access denied passes through without the GCS message",
		Path:       "/secret.txt",
		WantStatus: http.StatusForbidden,
		WantBody:   "Forbidden\n",
	},
	{
		Name:       "GCS server error passes through without the GCS message",
		Path:       "/broken.txt",
		WantStatus: http.StatusInternalServerError,
		WantBody:   "Internal Server Error\n",
	},
	{
		Name:       "GCS status that is not an error becomes a 503",
		Path:       "/unmodified.txt",
		WantStatus: http.StatusServiceUnavailable,
		WantBody:   "Service Unavailable\n",
	},
}

func serveFakeRequest(t *testing.T, fake fakeGCS, hc func(*httptest.Server) *http.Client, tt serveHTTPTest) *http.Response {
	t.Helper()

	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	h := newTestHandler(t, srv.URL, hc(srv), tt.Options)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tt.Path, nil))

	return rec.Result()
}

// TestServeHTTP pins the HTTP responses the handler builds from GCS responses: status codes,
// passthrough headers, and error bodies. It catches a missing object that turns into a 503, a GCS
// status that gets remapped, and a GCS error message that reaches the client.
func TestServeHTTP(t *testing.T) {
	for _, tt := range serveHTTPTests {
		t.Run(tt.Name, func(t *testing.T) {
			resp := serveFakeRequest(t, testBucketContents, (*httptest.Server).Client, tt)

			if resp.StatusCode != tt.WantStatus {
				t.Errorf("status = %d, want %d", resp.StatusCode, tt.WantStatus)
			}

			for k, want := range tt.WantHeader {
				if got := resp.Header.Get(k); got != want {
					t.Errorf("header %s = %q, want %q", k, got, want)
				}
			}

			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("reading response body: %v", err)
			}
			if string(body) != tt.WantBody {
				t.Errorf("body = %q, want %q", body, tt.WantBody)
			}
		})
	}
}

// TestServeHTTPUnreachable checks that a transport failure, which carries no GCS status, becomes a
// 503 rather than leaking the error text.
func TestServeHTTPUnreachable(t *testing.T) {
	srv := httptest.NewServer(testBucketContents)
	srv.Close()

	h := newTestHandler(t, srv.URL, srv.Client(), proxy.Options{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/file.txt", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
	if got, want := rec.Body.String(), "Service Unavailable\n"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

// bodyTracker wraps the storage client's transport and counts response bodies it handed out that
// nobody has closed yet.
type bodyTracker struct {
	base http.RoundTripper
	open atomic.Int64
}

func (b *bodyTracker) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := b.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}

	b.open.Add(1)
	resp.Body = &trackedBody{ReadCloser: resp.Body, tracker: b}
	return resp, nil
}

type trackedBody struct {
	io.ReadCloser
	tracker *bodyTracker
	once    sync.Once
}

func (t *trackedBody) Close() error {
	t.once.Do(func() { t.tracker.open.Add(-1) })
	return t.ReadCloser.Close()
}

func trackingClient(tracker *bodyTracker) func(*httptest.Server) *http.Client {
	return func(srv *httptest.Server) *http.Client {
		tracker.base = srv.Client().Transport
		return &http.Client{Transport: tracker}
	}
}

// TestServeHTTPClosesObjectBody checks that no GCS response body is left open once the handler
// returns, on every path through serveFile. An object reader that is never closed pins its
// connection, so the handler would leak one connection per download.
func TestServeHTTPClosesObjectBody(t *testing.T) {
	for _, tt := range serveHTTPTests {
		t.Run(tt.Name, func(t *testing.T) {
			tracker := &bodyTracker{}
			serveFakeRequest(t, testBucketContents, trackingClient(tracker), tt)

			if n := tracker.open.Load(); n != 0 {
				t.Errorf("%d GCS response bodies left open", n)
			}
		})
	}
}

// failingWriter is a ResponseWriter whose client went away, so every body write fails.
type failingWriter struct {
	header http.Header
}

func (f *failingWriter) Header() http.Header       { return f.header }
func (f *failingWriter) Write([]byte) (int, error) { return 0, errors.New("client went away") }
func (f *failingWriter) WriteHeader(int)           {}

// TestServeHTTPClosesObjectBodyOnWriteError covers the copy-error return, where the client
// disconnects mid-download and the rest of the object is never read.
func TestServeHTTPClosesObjectBodyOnWriteError(t *testing.T) {
	srv := httptest.NewServer(testBucketContents)
	t.Cleanup(srv.Close)

	tracker := &bodyTracker{}
	h := newTestHandler(t, srv.URL, trackingClient(tracker)(srv), proxy.Options{})
	h.ServeHTTP(&failingWriter{header: http.Header{}}, httptest.NewRequest(http.MethodGet, "/file.txt", nil))

	if n := tracker.open.Load(); n != 0 {
		t.Errorf("%d GCS response bodies left open", n)
	}
}
