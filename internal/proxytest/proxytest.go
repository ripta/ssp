// Package proxytest holds HTTP test helpers shared by the proxy handlers' tests.
package proxytest

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
)

// BodyTracker wraps a storage client's transport and counts the response bodies it handed out that
// nobody has closed yet. An unclosed body pins its connection, so a handler that skips Close leaks
// one connection per request.
type BodyTracker struct {
	base http.RoundTripper
	open atomic.Int64
}

// Client returns a client for srv whose responses the tracker counts. Its signature matches
// (*httptest.Server).Client, so either can build a test's client.
func (b *BodyTracker) Client(srv *httptest.Server) *http.Client {
	b.base = srv.Client().Transport
	return &http.Client{Transport: b}
}

// Open reports how many response bodies are still open.
func (b *BodyTracker) Open() int64 {
	return b.open.Load()
}

func (b *BodyTracker) RoundTrip(req *http.Request) (*http.Response, error) {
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
	tracker *BodyTracker
	once    sync.Once
}

func (t *trackedBody) Close() error {
	t.once.Do(func() { t.tracker.open.Add(-1) })
	return t.ReadCloser.Close()
}

// FailingWriter is a ResponseWriter whose client went away, so every body write fails. Its zero
// value is ready to use.
type FailingWriter struct {
	header http.Header
}

func (f *FailingWriter) Header() http.Header {
	if f.header == nil {
		f.header = http.Header{}
	}
	return f.header
}

func (f *FailingWriter) Write([]byte) (int, error) { return 0, errors.New("client went away") }
func (f *FailingWriter) WriteHeader(int)           {}
