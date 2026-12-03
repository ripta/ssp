package s3

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/ripta/ssp/internal/proxytest"
	"github.com/ripta/ssp/proxy"
)

const (
	testBucket    = "test-bucket"
	testRegion    = "us-test-1"
	testRequestID = "REQ123"
)

// newTestHandler builds a handler whose client sends path-style requests to endpoint. Retries are
// off, so a failed request fails once instead of backing off.
func newTestHandler(endpoint string, hc *http.Client, opts proxy.Options) *handler {
	cfg := aws.Config{
		Region:      testRegion,
		Credentials: credentials.NewStaticCredentialsProvider("AKIDTEST", "SECRETTEST", ""),
		HTTPClient:  hc,
		Retryer:     func() aws.Retryer { return aws.NopRetryer{} },
	}

	c := s3.NewFromConfig(cfg, withQuietChecksumSkips, func(o *s3.Options) {
		o.BaseEndpoint = aws.String(endpoint)
		o.UsePathStyle = true
	})

	return &handler{Client: c, Region: testRegion, Bucket: testBucket, Options: opts}
}

const noSuchKeyXML = `<?xml version="1.0" encoding="UTF-8"?>
<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message><RequestId>REQ123</RequestId></Error>`

// accessDeniedXML follows the message S3 sends for a denied request. It names the caller's role,
// the account ID, and the bucket, none of which may reach the client.
const accessDeniedXML = `<?xml version="1.0" encoding="UTF-8"?>
<Error><Code>AccessDenied</Code><Message>User: arn:aws:sts::123456789012:assumed-role/ssp-reader/i-0abc123 is not authorized to perform: s3:GetObject on resource: "arn:aws:s3:::test-bucket/secret.txt" because no identity-based policy allows the s3:GetObject action</Message><RequestId>REQ123</RequestId></Error>`

const rootListingXML = `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
<Name>test-bucket</Name><Prefix></Prefix><Delimiter>/</Delimiter><KeyCount>2</KeyCount><MaxKeys>1000</MaxKeys><IsTruncated>false</IsTruncated>
<Contents><Key>top.txt</Key><LastModified>2026-01-02T03:04:05.000Z</LastModified><ETag>&quot;t1&quot;</ETag><Size>3</Size><StorageClass>STANDARD</StorageClass></Contents>
<CommonPrefixes><Prefix>sub/</Prefix></CommonPrefixes>
</ListBucketResult>`

const subListingXML = `<?xml version="1.0" encoding="UTF-8"?>
<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">
<Name>test-bucket</Name><Prefix>sub/</Prefix><Delimiter>/</Delimiter><KeyCount>2</KeyCount><MaxKeys>1000</MaxKeys><IsTruncated>false</IsTruncated>
<Contents><Key>sub/a.txt</Key><LastModified>2026-01-02T03:04:05.000Z</LastModified><ETag>&quot;a1&quot;</ETag><Size>5</Size><StorageClass>STANDARD</StorageClass></Contents>
<CommonPrefixes><Prefix>sub/deeper/</Prefix></CommonPrefixes>
</ListBucketResult>`

// fakeObject is one object in a fakeS3 bucket. Its headers go out on both HEAD and GET. A nonzero
// ErrorStatus answers every request for it with that status and ErrorXML instead.
type fakeObject struct {
	Body    string
	Headers map[string]string

	ErrorStatus int
	ErrorXML    string
}

// fakeS3 answers path-style HeadObject, GetObject, and ListObjectsV2 requests for testBucket.
// Listings maps a ListObjectsV2 prefix to the XML body returned for it.
type fakeS3 struct {
	Objects  map[string]fakeObject
	Listings map[string]string
}

func (f fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest, ok := strings.CutPrefix(r.URL.Path, "/"+testBucket)
	if !ok {
		http.Error(w, "unknown bucket", http.StatusBadRequest)
		return
	}

	w.Header().Set("X-Amz-Request-Id", testRequestID)

	if r.URL.Query().Get("list-type") == "2" {
		body, ok := f.Listings[r.URL.Query().Get("prefix")]
		if !ok {
			http.Error(w, "unexpected listing prefix", http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, body)
		return
	}

	obj, ok := f.Objects[strings.TrimPrefix(rest, "/")]
	if !ok {
		obj = fakeObject{ErrorStatus: http.StatusNotFound, ErrorXML: noSuchKeyXML}
	}

	if obj.ErrorStatus != 0 {
		if r.Method == http.MethodHead {
			w.WriteHeader(obj.ErrorStatus)
			return
		}

		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(obj.ErrorStatus)
		_, _ = io.WriteString(w, obj.ErrorXML)
		return
	}

	for k, v := range obj.Headers {
		w.Header().Set(k, v)
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(obj.Body)))

	if r.Method == http.MethodGet {
		_, _ = io.WriteString(w, obj.Body)
	}
}

var testBucketContents = fakeS3{
	Objects: map[string]fakeObject{
		"file.txt": {
			Body: "hello world",
			Headers: map[string]string{
				"Cache-Control":       "max-age=60",
				"Content-Disposition": "inline",
				"Content-Language":    "en",
				"Content-Type":        "text/plain",
				"ETag":                `"abc123"`,
				"Expires":             "Fri, 01 Jan 2027 00:00:00 GMT",
				"Last-Modified":       "Fri, 02 Jan 2026 03:04:05 GMT",
				"X-Amz-Meta-Color":    "blue",
				"X-Amz-Version-Id":    "v1",
			},
		},
		"partial.txt": {
			Body:    "hello",
			Headers: map[string]string{"Content-Type": "text/plain", "Content-Range": "bytes 0-4/10"},
		},
		"empty.txt": {
			Headers: map[string]string{"Content-Type": "text/plain"},
		},
		"moved.html": {
			Headers: map[string]string{"X-Amz-Website-Redirect-Location": "/new.html"},
		},
		"dir": {
			Headers: map[string]string{"Content-Type": "application/x-directory"},
		},
		"withindex/index.html": {
			Body:    "<p>index</p>",
			Headers: map[string]string{"Content-Type": "text/html"},
		},
		"secret.txt": {
			ErrorStatus: http.StatusForbidden,
			ErrorXML:    accessDeniedXML,
		},
		"users/alice/page.txt": {
			Body:    "page",
			Headers: map[string]string{"Content-Type": "text/plain"},
		},
	},
	Listings: map[string]string{
		"":     rootListingXML,
		"sub/": subListingXML,
	},
}

type serveHTTPTest struct {
	Name    string
	Path    string
	Options proxy.Options

	WantStatus int
	WantHeader map[string]string

	// WantBody is compared exactly, unless WantBodyContains is set.
	WantBody         string
	WantBodyContains []string
}

var autoindexOn = true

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
			"ETag":                `"abc123"`,
			"Expires":             "Fri, 01 Jan 2027 00:00:00 GMT",
			"Last-Modified":       "Fri, 02 Jan 2026 03:04:05 GMT",
			"X-Amz-Meta-Color":    "blue",
			"X-Amz-Version-Id":    "v1",
		},
		WantBody: "hello world",
	},
	{
		Name:       "missing object is a 404 without the S3 message",
		Path:       "/nope.txt",
		WantStatus: http.StatusNotFound,
		WantBody:   "Not Found\n",
	},
	{
		Name:       "access denied hides the caller's role, account, and bucket",
		Path:       "/secret.txt",
		WantStatus: http.StatusForbidden,
		WantBody:   "Forbidden\n",
	},
	{
		Name:       "website redirect",
		Path:       "/moved.html",
		WantStatus: http.StatusTemporaryRedirect,
		WantHeader: map[string]string{"Location": "/new.html"},
	},
	{
		Name:       "directory marker redirects to a trailing slash",
		Path:       "/dir",
		WantStatus: http.StatusTemporaryRedirect,
		WantHeader: map[string]string{"Location": "/dir/"},
	},
	{
		Name:       "empty object",
		Path:       "/empty.txt",
		WantStatus: http.StatusNoContent,
	},
	{
		Name:       "content range from S3",
		Path:       "/partial.txt",
		WantStatus: http.StatusPartialContent,
		WantHeader: map[string]string{"Content-Range": "bytes 0-4/10", "Content-Length": "5"},
		WantBody:   "hello",
	},
	{
		Name:       "index file in a subdirectory",
		Path:       "/withindex/",
		Options:    proxy.Options{IndexFiles: []string{"index.html"}},
		WantStatus: http.StatusOK,
		WantHeader: map[string]string{"Content-Type": "text/html"},
		WantBody:   "<p>index</p>",
	},
	{
		Name:       "repeated slashes in a key collapse, as from an s3_prefix ending in a slash",
		Path:       "/users//alice//page.txt",
		WantStatus: http.StatusOK,
		WantBody:   "page",
	},
	{
		Name:       "dot-dot segments in a key resolve, as the pre-GA SDK did",
		Path:       "/users/bob/../alice/page.txt",
		WantStatus: http.StatusOK,
		WantBody:   "page",
	},
	{
		Name:       "index lookup collapses repeated slashes",
		Path:       "/withindex//",
		Options:    proxy.Options{IndexFiles: []string{"index.html"}},
		WantStatus: http.StatusOK,
		WantBody:   "<p>index</p>",
	},
	{
		Name:       "subdirectory listing",
		Path:       "/sub/",
		Options:    proxy.Options{IndexFiles: []string{"index.html"}, Autoindex: &autoindexOn},
		WantStatus: http.StatusOK,
		WantHeader: map[string]string{"Content-Type": "text/html; charset=utf-8"},
		WantBodyContains: []string{
			`<a href="deeper/">deeper/</a>`,
			`<a href="a.txt">a.txt</a> <em>5 bytes</em>`,
		},
	},
	{
		Name:       "root listing",
		Path:       "/",
		Options:    proxy.Options{IndexFiles: []string{"index.html"}, Autoindex: &autoindexOn},
		WantStatus: http.StatusOK,
		WantBodyContains: []string{
			`<a href="sub/">sub/</a>`,
			`<a href="top.txt">top.txt</a> <em>3 bytes</em>`,
		},
	},
	{
		Name:       "listing denied without autoindex",
		Path:       "/sub/",
		Options:    proxy.Options{IndexFiles: []string{"index.html"}},
		WantStatus: http.StatusForbidden,
		WantBody:   "Could not find a valid index file. Additionally, directory listing was denied.\n",
	},
}

func serveFakeRequest(t *testing.T, fake fakeS3, hc func(*httptest.Server) *http.Client, tt serveHTTPTest) *http.Response {
	t.Helper()

	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	h := newTestHandler(srv.URL, hc(srv), tt.Options)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tt.Path, nil))

	return rec.Result()
}

// TestServeHTTP pins the HTTP responses the handler builds from S3 responses: status codes,
// passthrough headers, error text, redirects, index files, and listings. It catches a client or SDK
// change that drops a header, remaps an error status, or reshapes a listing.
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

			if tt.WantBodyContains == nil {
				if string(body) != tt.WantBody {
					t.Errorf("body = %q, want %q", body, tt.WantBody)
				}
				return
			}

			for _, want := range tt.WantBodyContains {
				if !strings.Contains(string(body), want) {
					t.Errorf("body %q does not contain %q", body, want)
				}
			}
		})
	}
}

// TestServeHTTPRootIndex checks that a request for the bucket root finds an index file stored at the
// top level of the bucket, whose key has no leading slash.
func TestServeHTTPRootIndex(t *testing.T) {
	fake := fakeS3{Objects: map[string]fakeObject{
		"index.html": {Body: "<p>root</p>", Headers: map[string]string{"Content-Type": "text/html"}},
	}}

	resp := serveFakeRequest(t, fake, (*httptest.Server).Client, serveHTTPTest{
		Path:    "/",
		Options: proxy.Options{IndexFiles: []string{"index.html"}},
	})

	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading response body: %v", err)
	}
	if got, want := string(body), "<p>root</p>"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

// TestServeHTTPUnreachable checks that a transport failure, which carries no S3 status, becomes a
// 503 rather than leaking the error text.
func TestServeHTTPUnreachable(t *testing.T) {
	srv := httptest.NewServer(testBucketContents)
	srv.Close()

	h := newTestHandler(srv.URL, srv.Client(), proxy.Options{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/file.txt", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
	if got, want := rec.Body.String(), "Service Unavailable\n"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

// TestServeHTTPClosesObjectBody checks that no S3 response body is left open once the handler
// returns, on every path through serveFile. An unclosed GetObject body pins its connection, so a
// handler that skips Close on any early return leaks one connection per request.
func TestServeHTTPClosesObjectBody(t *testing.T) {
	for _, tt := range serveHTTPTests {
		t.Run(tt.Name, func(t *testing.T) {
			tracker := &proxytest.BodyTracker{}
			serveFakeRequest(t, testBucketContents, tracker.Client, tt)

			if n := tracker.Open(); n != 0 {
				t.Errorf("%d S3 response bodies left open", n)
			}
		})
	}
}

// TestServeHTTPClosesObjectBodyOnWriteError covers the copy-error return, where the client
// disconnects mid-download and the rest of the S3 body is never read.
func TestServeHTTPClosesObjectBodyOnWriteError(t *testing.T) {
	srv := httptest.NewServer(testBucketContents)
	t.Cleanup(srv.Close)

	tracker := &proxytest.BodyTracker{}
	h := newTestHandler(srv.URL, tracker.Client(srv), proxy.Options{})
	h.ServeHTTP(&proxytest.FailingWriter{}, httptest.NewRequest(http.MethodGet, "/file.txt", nil))

	if n := tracker.Open(); n != 0 {
		t.Errorf("%d S3 response bodies left open", n)
	}
}
