package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type emptyThenReader struct {
	remainingEmptyReads int
	reader              io.Reader
}

func (r *emptyThenReader) Read(p []byte) (int, error) {
	if r.remainingEmptyReads > 0 {
		r.remainingEmptyReads--
		return 0, nil
	}
	return r.reader.Read(p)
}

type noProgressReader struct {
	reads int
}

func (r *noProgressReader) Read([]byte) (int, error) {
	r.reads++
	return 0, nil
}

type readCountingBody struct {
	reads int
}

func (b *readCountingBody) Read([]byte) (int, error) {
	b.reads++
	return 0, io.EOF
}

func (*readCountingBody) Close() error { return nil }

func TestDeclaredShortPOSTIsRejectedBeforeReading(t *testing.T) {
	body := &readCountingBody{}
	g := regGateway(t, "http://127.0.0.1:9/dns-query", nil)
	req := httptest.NewRequest(http.MethodPost, "/dns-query", body)
	req.ContentLength = minDNSMessageBytes - 1
	req.Header.Set("Content-Type", "application/dns-message")
	rec := httptest.NewRecorder()

	g.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	if body.reads != 0 {
		t.Fatalf("gateway read a declared short request body %d times, want no reads", body.reads)
	}
	if got := rec.Header().Get("Connection"); got != "close" {
		t.Fatalf("Connection = %q, want close for unread request body", got)
	}
	if got := len(g.activeSlots); got != 0 {
		t.Fatalf("active slots after rejection = %d, want 0", got)
	}
}

func TestReadDNSMessageRetriesTransientEmptyReads(t *testing.T) {
	want := []byte("valid dns test")
	reader := &emptyThenReader{
		remainingEmptyReads: 3,
		reader:              bytes.NewReader(want),
	}
	pooled := make([]byte, maxDNSMessageBytes+1)

	got, err := readDNSMessage(reader, &pooled)
	if err != nil {
		t.Fatalf("readDNSMessage: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("readDNSMessage = %q, want %q", got, want)
	}
	if reader.remainingEmptyReads != 0 {
		t.Fatalf("remaining empty reads = %d, want 0", reader.remainingEmptyReads)
	}
}

func TestReadDNSMessageBoundsConsecutiveEmptyReads(t *testing.T) {
	reader := &noProgressReader{}
	pooled := make([]byte, maxDNSMessageBytes+1)

	_, err := readDNSMessage(reader, &pooled)
	if !errors.Is(err, io.ErrNoProgress) {
		t.Fatalf("readDNSMessage error = %v, want %v", err, io.ErrNoProgress)
	}
	if reader.reads != maxConsecutiveEmptyReads {
		t.Fatalf("Read calls = %d, want %d", reader.reads, maxConsecutiveEmptyReads)
	}
}

// regGateway is a gateway with the default limits, the given client (nil
// for the production client) and a 5 s upstream timeout.
func regGateway(t testing.TB, backend string, client *http.Client) *gateway {
	return newTestGateway(t, gatewayOptions{BackendURL: backend, Client: client, UpstreamTimeout: 5 * time.Second})
}

// asyncBodyTransport returns an error immediately and reads the request
// body only later, from another goroutine, as a real transport may do
// (early response, cancellation, failed write).
type asyncBodyTransport struct {
	got chan []byte
}

func (t *asyncBodyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	go func() {
		time.Sleep(50 * time.Millisecond)
		b, _ := io.ReadAll(req.Body)
		_ = req.Body.Close()
		t.got <- b
	}()
	return nil, errors.New("backend down")
}

// The body handed to the transport must not alias the pooled read buffer:
// after the handler returns, other requests reuse the pool, and a transport
// that reads the body late must still see the original bytes.
func TestTransportBodyIsNotAliasedToPool(t *testing.T) {
	tr := &asyncBodyTransport{got: make(chan []byte, 1)}
	g := regGateway(t, "http://127.0.0.1:9/dns-query", &http.Client{Transport: tr})
	want := bytes.Repeat([]byte{0xAB}, 32)
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, postReq(bytes.NewReader(want)))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadGateway)
	}
	// Churn the pool with different bytes while the transport still holds the body.
	for i := 0; i < 64; i++ {
		b := dnsMessageBufferPool.Get().(*[]byte)
		clear((*b)[:cap(*b)])
		dnsMessageBufferPool.Put(b)
	}
	select {
	case got := <-tr.got:
		if !bytes.Equal(got, want) {
			t.Fatalf("transport read %x, want %x (body aliased pooled memory)", got, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("transport never read the body")
	}
}

func TestShutdownTimeoutCoversDefaultRequestBudget(t *testing.T) {
	requestBudget := defaultBodyReadTimeout + defaultQueueWait + defaultUpstreamTO
	if defaultShutdownTimeout <= requestBudget {
		t.Fatalf("shutdown timeout=%s does not cover default request budget=%s", defaultShutdownTimeout, requestBudget)
	}
	if defaultShutdownTimeout >= 6*time.Second {
		t.Fatalf("shutdown timeout=%s exceeds the entrypoint's 6 s gateway grace period", defaultShutdownTimeout)
	}
}

func TestServerWriteTimeoutIncludesReadBudget(t *testing.T) {
	// Shipped defaults: 2s body read + 0.1s queue + 2.5s upstream + 2s margin
	// = 6.6s, below the 8s floor, so the floor applies.
	if got := serverWriteTimeout(defaultBodyReadTimeout, defaultQueueWait, defaultUpstreamTO); got != defaultWriteTimeout {
		t.Fatalf("default budget: got %v, want %v", got, defaultWriteTimeout)
	}
	// Raised timeouts must cover body read + queue + upstream + margin:
	// 5s + 5s + 5s + 2s = 17s.
	if got, want := serverWriteTimeout(5*time.Second, 5*time.Second, 5*time.Second), 17*time.Second; got != want {
		t.Fatalf("raised budget: got %v, want %v", got, want)
	}
	// Large but individually valid durations must saturate instead of
	// overflowing into a deadline shorter than the default floor.
	maxDuration := time.Duration(1<<63 - 1)
	if got := serverWriteTimeout(maxDuration, time.Second, time.Second); got != maxDuration {
		t.Fatalf("overflowing budget: got %v, want saturated %v", got, maxDuration)
	}
}

// The backend-latency average must reflect the full exchange (headers and
// body), so a backend that answers headers quickly but stalls or truncates
// the body cannot look healthy in the gauge.
func TestBackendLatencyRecordedAfterBodyRead(t *testing.T) {
	slowBodyBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/dns-message")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush() // headers out fast; body delayed
		}
		time.Sleep(120 * time.Millisecond)
		_, _ = w.Write(make([]byte, 32))
	}))
	defer slowBodyBackend.Close()

	g := regGateway(t, slowBodyBackend.URL+"/dns-query", slowBodyBackend.Client())
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, postReq(bytes.NewReader(make([]byte, 32))))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := g.metrics.backendLatencySamples.Load(); got != 1 {
		t.Fatalf("backendLatencySamples = %d, want 1", got)
	}
	if got := g.metrics.backendLatencyNanos.Load(); got < uint64(100*time.Millisecond) {
		t.Fatalf("backendLatencyNanos = %d, want >= 100ms (must include body transfer time)", got)
	}

	brokenBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/dns-message")
		w.Header().Set("Content-Length", "64")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(make([]byte, 16)) // fewer bytes than promised: truncated body
	}))
	defer brokenBackend.Close()

	g2 := regGateway(t, brokenBackend.URL+"/dns-query", brokenBackend.Client())
	rec2 := httptest.NewRecorder()
	g2.ServeHTTP(rec2, postReq(bytes.NewReader(make([]byte, 32))))

	if rec2.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec2.Code)
	}
	if got := g2.metrics.backendLatencySamples.Load(); got != 0 {
		t.Fatalf("backendLatencySamples = %d, want 0 for a truncated body", got)
	}
}

// A slow (but allowed) POST upload must not eat the deadline reserved for the
// queue wait and the upstream timeout: a 2.5s upload followed by a 2s upstream
// timeout must still end in 504, not a dropped connection.
func TestWriteTimeoutCoversSlowBodyAndRaisedTimeouts(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(3 * time.Second) // outlives the gateway's 2s upstream timeout
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(make([]byte, 32))
	}))
	defer backend.Close()

	g := regGateway(t, backend.URL+"/dns-query", backend.Client())
	g.upstreamTimeout = 2 * time.Second
	g.queueWait = 100 * time.Millisecond
	g.bodyReadTimeout = 3 * time.Second // the trickled upload below takes ~2.5s
	ln := startRegServer(t, g)

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	msg := make([]byte, 32)
	fmt.Fprintf(conn, "POST /dns-query HTTP/1.1\r\nHost: %s\r\nContent-Type: application/dns-message\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", ln.Addr().String(), len(msg))
	// Trickle the body over ~2.5s (well under the 5s ReadTimeout, but more
	// than the 2s margin the old write-deadline formula assumed).
	for written := 0; written < len(msg); {
		n, werr := conn.Write(msg[written : written+4])
		if werr != nil {
			t.Fatalf("body write: %v", werr)
		}
		written += n
		time.Sleep(320 * time.Millisecond)
	}

	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("response: %v (connection dropped before the gateway could write 504?)", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusGatewayTimeout)
	}
}

// Only a complete, valid 2xx DNS answer may feed the backend-latency gauge.
// Every rejected or relayed-error response must leave the sample count at 0
// while still being counted as a backend error.
type immediateReadError struct{}

func (immediateReadError) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type responseTransport struct {
	status int
	body   io.ReadCloser
}

func (tr responseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: tr.status,
		Header: http.Header{
			"Content-Type": []string{"text/plain"},
			"Retry-After":  []string{"3"},
		},
		Body:    tr.body,
		Request: req,
	}, nil
}

type closeCountingBody struct {
	reader    io.Reader
	readCount int
	closed    int
}

func (b *closeCountingBody) Read(p []byte) (int, error) {
	b.readCount++
	return b.reader.Read(p)
}
func (b *closeCountingBody) Close() error {
	b.closed++
	return nil
}

type closeCountingTransport struct {
	status        int
	contentType   string
	contentLength int64
	retryAfter    string
	location      string
	body          *closeCountingBody
}

func (tr closeCountingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	header := make(http.Header)
	if tr.contentType != "" {
		header.Set("Content-Type", tr.contentType)
	}
	if tr.retryAfter != "" {
		header.Set("Retry-After", tr.retryAfter)
	}
	if tr.location != "" {
		header.Set("Location", tr.location)
	}
	return &http.Response{
		StatusCode:    tr.status,
		Header:        header,
		ContentLength: tr.contentLength,
		Body:          tr.body,
		Request:       req,
	}, nil
}

func TestReadinessRejectsDeclaredUndersizeWithoutReading(t *testing.T) {
	body := &closeCountingBody{reader: bytes.NewReader(make([]byte, minDNSMessageBytes))}
	g := regGateway(t, "http://127.0.0.1:9/dns-query", nil)
	g.readyClient = &http.Client{Transport: closeCountingTransport{
		status: http.StatusOK, contentType: "application/dns-message",
		contentLength: minDNSMessageBytes - 1, body: body,
	}}
	if g.backendReady(context.Background()) {
		t.Fatal("readiness accepted a declared undersized DNS response")
	}
	if body.readCount != 0 {
		t.Fatalf("readiness read the undersized body %d times, want no reads", body.readCount)
	}
	if body.closed != 1 {
		t.Fatalf("readiness body closed %d times, want exactly once", body.closed)
	}
}

func TestReadinessRejectsDeclaredOversizeWithoutReading(t *testing.T) {
	body := &closeCountingBody{reader: bytes.NewReader(bytes.Repeat([]byte{'x'}, maxDNSMessageBytes+1))}
	g := regGateway(t, "http://127.0.0.1:9/dns-query", nil)
	g.readyClient = &http.Client{Transport: closeCountingTransport{
		status: http.StatusOK, contentType: "application/dns-message",
		contentLength: maxDNSMessageBytes + 1, body: body,
	}}
	if g.backendReady(context.Background()) {
		t.Fatal("readiness accepted a declared oversized DNS response")
	}
	if body.readCount != 0 {
		t.Fatalf("readiness read the oversized body %d times, want no reads", body.readCount)
	}
	if body.closed != 1 {
		t.Fatalf("readiness body closed %d times, want exactly once", body.closed)
	}
}

func TestSuccessfulBackendInvalidResponseMetadataRejectedBeforeBodyRead(t *testing.T) {
	for _, tc := range []struct {
		name          string
		header        http.Header
		contentLength int64
	}{
		{
			name:          "wrong content type",
			header:        http.Header{"Content-Type": []string{"text/plain"}},
			contentLength: -1,
		},
		{
			name:          "duplicate content type",
			header:        http.Header{"Content-Type": []string{"application/dns-message", "application/dns-message"}},
			contentLength: -1,
		},
		{
			name:          "declared oversized body",
			header:        http.Header{"Content-Type": []string{"application/dns-message"}},
			contentLength: maxDNSMessageBytes + 1,
		},
		{
			name:          "declared undersized body",
			header:        http.Header{"Content-Type": []string{"application/dns-message"}},
			contentLength: minDNSMessageBytes - 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &closeCountingBody{reader: bytes.NewReader(make([]byte, minDNSMessageBytes))}
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        tc.header,
					ContentLength: tc.contentLength,
					Body:          body,
					Request:       req,
				}, nil
			})}
			g := regGateway(t, "http://127.0.0.1:9/dns-query", client)
			rec := httptest.NewRecorder()
			g.ServeHTTP(rec, postReq(bytes.NewReader(make([]byte, minDNSMessageBytes))))
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502", rec.Code)
			}
			if body.readCount != 0 {
				t.Fatalf("gateway read an invalid response body %d times, want no reads", body.readCount)
			}
			if body.closed != 1 {
				t.Fatalf("backend body closed %d times, want exactly once", body.closed)
			}
			if got := g.metrics.backendErrorTotal.Load(); got != 1 {
				t.Fatalf("backendErrorTotal = %d, want 1", got)
			}
			if got := g.metrics.backendLatencySamples.Load(); got != 0 {
				t.Fatalf("backendLatencySamples = %d, want 0", got)
			}
		})
	}
}

func TestBackendResponseBodyClosedOnce(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		contentType string
	}{
		{name: "success", status: http.StatusOK, contentType: "application/dns-message"},
		{name: "relayed error", status: http.StatusServiceUnavailable, contentType: "text/plain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &closeCountingBody{reader: bytes.NewReader(make([]byte, minDNSMessageBytes))}
			client := &http.Client{Transport: closeCountingTransport{
				status: tc.status, contentType: tc.contentType, body: body,
			}}
			g := regGateway(t, "http://127.0.0.1:9/dns-query", client)
			rec := httptest.NewRecorder()
			g.ServeHTTP(rec, postReq(bytes.NewReader(make([]byte, minDNSMessageBytes))))
			if body.closed != 1 {
				t.Fatalf("backend body closed %d times, want exactly once", body.closed)
			}
		})
	}
}

func TestBackendErrorStatusSurvivesBadBody(t *testing.T) {
	tests := []struct {
		name string
		body io.ReadCloser
	}{
		{
			name: "oversized body",
			body: io.NopCloser(bytes.NewReader(bytes.Repeat([]byte{'x'}, maxDNSMessageBytes+32))),
		},
		{
			name: "truncated body",
			body: io.NopCloser(io.MultiReader(bytes.NewReader([]byte("partial")), immediateReadError{})),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := regGateway(t, "http://127.0.0.1:9/dns-query", &http.Client{
				Transport: responseTransport{status: http.StatusServiceUnavailable, body: tc.body},
			})
			rec := httptest.NewRecorder()
			g.ServeHTTP(rec, postReq(bytes.NewReader(make([]byte, minDNSMessageBytes))))
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want upstream status %d", rec.Code, http.StatusServiceUnavailable)
			}
			if rec.Body.Len() != 0 {
				t.Fatalf("discarded malformed backend body was relayed: %d bytes", rec.Body.Len())
			}
			if got := rec.Header().Get("Content-Length"); got != "0" {
				t.Fatalf("Content-Length = %q, want 0", got)
			}
			if got := rec.Header().Get("Content-Type"); got != "" {
				t.Fatalf("discarded upstream body retained Content-Type %q", got)
			}
			if got := rec.Header().Get("Retry-After"); got != "3" {
				t.Fatalf("Retry-After = %q, want preserved value 3", got)
			}
			if got := g.metrics.backendErrorTotal.Load(); got != 1 {
				t.Fatalf("backendErrorTotal = %d, want 1", got)
			}
			if got := g.metrics.backendLatencySamples.Load(); got != 0 {
				t.Fatalf("backendLatencySamples = %d, want 0", got)
			}
		})
	}
}

func TestNon200SuccessDoesNotReadBody(t *testing.T) {
	body := &closeCountingBody{reader: bytes.NewReader([]byte("body must be discarded"))}
	g := regGateway(t, "http://127.0.0.1:9/dns-query", &http.Client{
		Transport: responseTransport{status: http.StatusPartialContent, body: body},
	})
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, postReq(bytes.NewReader(make([]byte, minDNSMessageBytes))))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	if body.readCount != 0 {
		t.Fatalf("gateway read a non-200 2xx body %d times; it must reject the status before reading", body.readCount)
	}
	if body.closed != 1 {
		t.Fatalf("backend body closed %d times, want exactly once", body.closed)
	}
}

func TestNonStandardHTTPStatusIsRejected(t *testing.T) {
	body := &closeCountingBody{reader: bytes.NewReader([]byte("ignored"))}
	client := &http.Client{Transport: closeCountingTransport{
		status: 600, contentType: "text/plain", body: body,
	}}
	g := regGateway(t, "http://127.0.0.1:9/dns-query", client)
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, postReq(bytes.NewReader(make([]byte, minDNSMessageBytes))))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 for a non-standard 6xx backend status", rec.Code)
	}
	if body.closed != 1 {
		t.Fatalf("backend body closed %d times, want exactly once", body.closed)
	}
	if got := g.metrics.backendErrorTotal.Load(); got != 1 {
		t.Fatalf("backendErrorTotal = %d, want 1", got)
	}
	if got := g.metrics.responses5xxTotal.Load(); got != 1 {
		t.Fatalf("responses5xxTotal = %d, want only the gateway's 502 counted", got)
	}
	g.countStatus(600)
	if got := g.metrics.responses5xxTotal.Load(); got != 1 {
		t.Fatalf("a non-standard 6xx response was counted as 5xx: total=%d", got)
	}
}

func TestDeclaredOversizedBackendBodiesAreRejectedWithoutReading(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		wantStatus int
	}{
		{"success answer", http.StatusOK, http.StatusBadGateway},
		{"upstream error", http.StatusServiceUnavailable, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &closeCountingBody{reader: bytes.NewReader([]byte("oversized body must not be read"))}
			client := &http.Client{Transport: closeCountingTransport{
				status: tc.status, contentType: "application/dns-message",
				contentLength: maxDNSMessageBytes + 1, retryAfter: "7", body: body,
			}}
			g := regGateway(t, "http://127.0.0.1:9/dns-query", client)
			rec := httptest.NewRecorder()
			g.ServeHTTP(rec, postReq(bytes.NewReader(make([]byte, minDNSMessageBytes))))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if body.readCount != 0 {
				t.Fatalf("gateway read the declared oversized body %d times, want no reads", body.readCount)
			}
			if body.closed != 1 {
				t.Fatalf("backend body closed %d times, want exactly once", body.closed)
			}
			if rec.Body.Len() != 0 {
				t.Fatalf("response body length = %d, want 0", rec.Body.Len())
			}
			if tc.status != http.StatusOK {
				if got := rec.Header().Get("Retry-After"); got != "7" {
					t.Fatalf("Retry-After = %q, want 7", got)
				}
				if got := rec.Header().Get("Content-Type"); got != "" {
					t.Fatalf("Content-Type = %q, want absent", got)
				}
				if got := rec.Header().Get("Content-Length"); got != "0" {
					t.Fatalf("Content-Length = %q, want 0", got)
				}
			}
			if got := g.metrics.backendErrorTotal.Load(); got != 1 {
				t.Fatalf("backendErrorTotal = %d, want 1", got)
			}
		})
	}
}

func TestBackendRedirectDoesNotReadBody(t *testing.T) {
	body := &closeCountingBody{reader: bytes.NewReader([]byte("redirect body must not be read"))}
	client := newHTTPClient(1)
	client.Transport = closeCountingTransport{
		status: http.StatusTemporaryRedirect, contentType: "text/plain",
		location: "http://example.invalid/redirect-target", body: body,
	}
	g := regGateway(t, "http://127.0.0.1:9/dns-query", client)
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, postReq(bytes.NewReader(make([]byte, minDNSMessageBytes))))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	if body.readCount != 0 {
		t.Fatalf("gateway read the redirect body %d times, want no reads", body.readCount)
	}
	if body.closed != 1 {
		t.Fatalf("redirect body closed %d times, want exactly once", body.closed)
	}
	if rec.Header().Get("Location") != "" {
		t.Fatal("redirect Location header was relayed")
	}
}

func TestBackendLatencyNotRecordedForRejectedResponses(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		contentType string
		size        int
		wantStatus  int
	}{
		{"oversize body", http.StatusOK, "application/dns-message", maxDNSMessageBytes + 1, http.StatusBadGateway},
		{"wrong content type", http.StatusOK, "text/plain", 32, http.StatusBadGateway},
		{"body shorter than DNS header", http.StatusOK, "application/dns-message", 4, http.StatusBadGateway},
		{"backend 5xx", http.StatusServiceUnavailable, "application/dns-message", 32, http.StatusServiceUnavailable},
		{"non-200 success status", http.StatusPartialContent, "application/dns-message", 32, http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				_, _ = w.Write(make([]byte, tc.size))
			}))
			defer backend.Close()

			g := regGateway(t, backend.URL+"/dns-query", backend.Client())
			rec := httptest.NewRecorder()
			g.ServeHTTP(rec, postReq(bytes.NewReader(make([]byte, 32))))

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if got := g.metrics.backendLatencySamples.Load(); got != 0 {
				t.Fatalf("backendLatencySamples = %d, want 0", got)
			}
			if got := g.metrics.backendLatencyNanos.Load(); got != 0 {
				t.Fatalf("backendLatencyNanos = %d, want 0", got)
			}
			if got := g.metrics.backendErrorTotal.Load(); got != 1 {
				t.Fatalf("backendErrorTotal = %d, want 1", got)
			}
		})
	}
}

// getBodyTransport checks the retry body the transport can request through
// GetBody: it must carry the same bytes as the original POST body and be
// obtainable more than once.
type getBodyTransport struct {
	t    *testing.T
	want []byte
}

func (tr *getBodyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.GetBody == nil {
		tr.t.Error("POST request has no GetBody; stale-connection retries would be lost")
	} else {
		for i := 0; i < 2; i++ {
			rc, err := req.GetBody()
			if err != nil {
				tr.t.Errorf("GetBody #%d: %v", i+1, err)
				continue
			}
			got, _ := io.ReadAll(rc)
			_ = rc.Close()
			if !bytes.Equal(got, tr.want) {
				tr.t.Errorf("GetBody #%d returned %x, want %x", i+1, got, tr.want)
			}
		}
	}
	_, _ = io.Copy(io.Discard, req.Body)
	_ = req.Body.Close()
	return &http.Response{
		StatusCode:    http.StatusOK,
		Header:        http.Header{"Content-Type": []string{"application/dns-message"}},
		ContentLength: 32,
		Body:          io.NopCloser(bytes.NewReader(make([]byte, 32))),
		Request:       req,
	}, nil
}

func TestPOSTRetryBodyMatchesOriginal(t *testing.T) {
	msg := []byte("0123456789abcdef")
	g := regGateway(t, "http://127.0.0.1:9/dns-query", &http.Client{Transport: &getBodyTransport{t: t, want: msg}})
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, postReq(bytes.NewReader(msg)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
}

type cancelAtEOFBody struct {
	data   []byte
	cancel context.CancelFunc
}

func (b *cancelAtEOFBody) Read(p []byte) (int, error) {
	if len(b.data) == 0 {
		b.cancel()
		return 0, io.EOF
	}
	n := copy(p, b.data)
	b.data = b.data[n:]
	return n, nil
}

func (*cancelAtEOFBody) Close() error { return nil }

type cancelAtEOFTransport struct {
	t      *testing.T
	cancel context.CancelFunc
}

func (tr cancelAtEOFTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode:    http.StatusOK,
		Header:        http.Header{"Content-Type": []string{"application/dns-message"}},
		ContentLength: -1, // The body is streamed and its size is not declared.
		Body:          &cancelAtEOFBody{data: probeResponse(tr.t, req, 0), cancel: tr.cancel},
		Request:       req,
	}, nil
}

func TestDNSAnswerCanceledAtSuccessfulBodyEndIsNotCounted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := regGateway(t, "http://127.0.0.1:9/dns-query", &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				Header:        http.Header{"Content-Type": []string{"application/dns-message"}},
				ContentLength: -1, // The test body is streaming and has no declared size.
				Body:          &cancelAtEOFBody{data: make([]byte, minDNSMessageBytes), cancel: cancel},
				Request:       req,
			}, nil
		}),
	})
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, postReq(bytes.NewReader(make([]byte, minDNSMessageBytes))).WithContext(ctx))
	if rec.Body.Len() != 0 {
		t.Fatalf("canceled client received a body: %q", rec.Body.String())
	}
	if got := g.metrics.responses2xxTotal.Load(); got != 0 {
		t.Fatalf("canceled backend answer counted as %d 2xx responses", got)
	}
	if got := g.metrics.backendLatencySamples.Load(); got != 0 {
		t.Fatalf("canceled backend answer counted as %d latency samples", got)
	}
	if got := g.metrics.backendErrorTotal.Load(); got != 0 {
		t.Fatalf("canceled backend answer counted as %d backend errors", got)
	}
}

func TestReadyProbeCanceledAtSuccessfulBodyEndWritesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := regGateway(t, "http://127.0.0.1:9/dns-query", nil)
	g.readyClient = &http.Client{Transport: cancelAtEOFTransport{t: t, cancel: cancel}}
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil).WithContext(ctx))
	if rec.Body.Len() != 0 {
		t.Fatalf("canceled client received a body: %q", rec.Body.String())
	}
	if got := g.metrics.responses2xxTotal.Load(); got != 0 {
		t.Fatalf("canceled client counted as %d 2xx responses", got)
	}
	if got := g.metrics.responses5xxTotal.Load(); got != 0 {
		t.Fatalf("canceled client counted as %d 5xx responses", got)
	}
	if got := g.metrics.readyPassTotal.Load(); got != 0 {
		t.Fatalf("canceled probe counted as %d ready probes, want 0", got)
	}
	if got := g.metrics.readyFailTotal.Load(); got != 0 {
		t.Fatalf("canceled probe counted as %d not-ready probes, want 0", got)
	}
	if !g.readyAt.IsZero() {
		t.Fatal("canceled probe poisoned the readiness cache")
	}
}

// A /readyz probe aborted because the client disconnected says nothing about
// backend health: it must not count as not_ready and no response is written.
func TestReadyProbeCanceledByClientIsNotCounted(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
	}))
	defer backend.Close()
	defer close(release)
	g := regGateway(t, backend.URL, nil)
	g.readyCacheTTL = defaultReadyCacheTTL

	ctx, cancel := context.WithCancel(context.Background())
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		g.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil).WithContext(ctx))
	}()
	<-started
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("readyz did not return after the client went away")
	}
	if got := g.metrics.readyFailTotal.Load(); got != 0 {
		t.Fatalf("canceled probe counted as %d not_ready probes, want 0", got)
	}
	if got := g.metrics.responses5xxTotal.Load(); got != 0 {
		t.Fatalf("canceled probe counted %d 5xx responses, want 0", got)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("response written for a disconnected client: %q", rec.Body.String())
	}
	if !g.readyAt.IsZero() {
		t.Fatal("canceled probe poisoned the readiness cache")
	}
}

func startRegServer(t *testing.T, g *gateway) net.Listener {
	t.Helper()
	return serveOnLoopback(t, &http.Server{
		Handler:           g,
		ReadHeaderTimeout: defaultReadHeaderTimeout,
		ReadTimeout:       defaultReadTimeout,
		WriteTimeout:      serverWriteTimeout(g.bodyReadTimeout, g.queueWait, g.upstreamTimeout),
	})
}

// A recorder can verify the Connection header but cannot prove that net/http
// skips its post-handler request-body drain. Exercise a real HTTP/1 socket
// with an incomplete, small upload: the 415 must be returned promptly and the
// server must close the connection instead of waiting for the missing bytes.
func TestHTTP1UnreadRequestBodyClosesConnectionWithoutDraining(t *testing.T) {
	g := regGateway(t, "http://127.0.0.1:9/dns-query", nil)
	ln := startRegServer(t, g)
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	// The declared body is intentionally not sent. Content-Length is below
	// net/http's small-body drain threshold, so without Connection: close the
	// server could wait for the remaining bytes before reusing the connection.
	_, err = fmt.Fprintf(conn,
		"POST /dns-query HTTP/1.1\r\nHost: %s\r\nContent-Type: text/plain\r\nContent-Length: 1024\r\n\r\n",
		ln.Addr().String(),
	)
	if err != nil {
		t.Fatalf("write request headers: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read response before unread body arrived: %v", err)
	}
	_, bodyErr := io.Copy(io.Discard, resp.Body)
	closeErr := resp.Body.Close()
	if bodyErr != nil {
		t.Fatalf("read response body: %v", bodyErr)
	}
	if closeErr != nil {
		t.Fatalf("close response body: %v", closeErr)
	}
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusUnsupportedMediaType)
	}
	if !resp.Close {
		t.Fatalf("response did not mark the HTTP/1 connection for closure: Close=%t headers=%v", resp.Close, resp.Header)
	}
	var one [1]byte
	if n, err := conn.Read(one[:]); n != 0 || err != io.EOF {
		t.Fatalf("connection after response = (%d, %v), want (0, EOF)", n, err)
	}
}

// A declared short POST must be rejected from its headers, without waiting
// for an upload that cannot possibly form a DNS message. Exercise a real
// HTTP/1 connection: a handler-only recorder cannot prove the body was not
// read or that net/http closes the connection without draining it.
func TestHTTP1DeclaredShortPOSTIsRejectedBeforeBodyRead(t *testing.T) {
	g := regGateway(t, "http://127.0.0.1:9/dns-query", nil)
	ln := startRegServer(t, g)
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	start := time.Now()
	if _, err := fmt.Fprintf(conn,
		"POST /dns-query HTTP/1.1\r\nHost: %s\r\nContent-Type: application/dns-message\r\nContent-Length: %d\r\n\r\n",
		ln.Addr().String(), minDNSMessageBytes-1); err != nil {
		t.Fatalf("write request headers: %v", err)
	}
	// Deliberately send no body bytes. The 400 must arrive immediately, not
	// after the normal POST body-read timeout.
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read early 400 response: %v", err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusBadRequest)
	}
	if !resp.Close {
		t.Fatalf("response did not close the HTTP/1 connection: headers=%v", resp.Header)
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("declared short upload was not rejected promptly: %s", elapsed)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("read response body: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("close response body: %v", err)
	}
	if got := len(g.activeSlots); got != 0 {
		t.Fatalf("active slots after rejection = %d, want 0", got)
	}
	var one [1]byte
	if n, err := conn.Read(one[:]); n != 0 || err != io.EOF {
		t.Fatalf("connection after response = (%d, %v), want (0, EOF)", n, err)
	}
}

// serveOnLoopback serves server on an ephemeral loopback port until the test ends.
func serveOnLoopback(t *testing.T, server *http.Server) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })
	go func() { _ = server.Serve(ln) }()
	return ln
}

// A POST body that is not complete within the body-read budget is rejected
// and its active slot freed, instead of being held for the whole ReadTimeout.
func TestSlowPOSTBodyIsCutOffAndFreesSlot(t *testing.T) {
	g := regGateway(t, "http://127.0.0.1:9/dns-query", nil)
	g.bodyReadTimeout = 200 * time.Millisecond
	ln := startRegServer(t, g)
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	start := time.Now()
	fmt.Fprintf(conn, "POST /dns-query HTTP/1.1\r\nHost: x\r\nContent-Type: application/dns-message\r\nContent-Length: 64\r\n\r\nabcd")
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("response: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("slow body held the request for %s", d)
	}
	deadline := time.Now().Add(time.Second)
	for len(g.activeSlots) != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := len(g.activeSlots); n != 0 {
		t.Fatalf("active slots held after cut-off: %d", n)
	}
}

// The short body deadline is cleared once the body is read: a backend that
// answers after the body-read budget has passed must still be relayed (the
// server's background read must not cancel the request).
func TestBodyDeadlineDoesNotCancelSlowBackend(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(400 * time.Millisecond)
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(make([]byte, 32))
	}))
	defer backend.Close()
	g := regGateway(t, backend.URL+"/dns-query", nil)
	g.bodyReadTimeout = 100 * time.Millisecond
	ln := startRegServer(t, g)
	client := &http.Client{Timeout: 5 * time.Second}
	for i := 0; i < 2; i++ { // second request reuses the keep-alive connection
		resp, err := client.Post("http://"+ln.Addr().String()+"/dns-query", "application/dns-message", bytes.NewReader(make([]byte, 32)))
		if err != nil {
			t.Fatalf("request %d: %v", i+1, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d: status = %d, want 200", i+1, resp.StatusCode)
		}
	}
}

// A GET has no body to clear the connection's read deadline with, so the
// server's ReadTimeout would stay armed during the handler; its background read
// would then cancel the request context and a slow-but-allowed upstream wait
// would end in an empty response. The upstream here answers after the
// ReadTimeout but well within UPSTREAM_TIMEOUT.
func TestGETUpstreamWaitOutlivesServerReadTimeout(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(600 * time.Millisecond)
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(make([]byte, 32))
	}))
	defer backend.Close()
	g := regGateway(t, backend.URL+"/dns-query", nil)
	ln := serveOnLoopback(t, &http.Server{
		Handler:           g,
		ReadHeaderTimeout: 200 * time.Millisecond,
		ReadTimeout:       300 * time.Millisecond,
		WriteTimeout:      serverWriteTimeout(g.bodyReadTimeout, g.queueWait, g.upstreamTimeout),
	})
	client := &http.Client{Timeout: 5 * time.Second}
	// 12 zero bytes as raw base64url: the smallest valid DNS message.
	resp, err := client.Get("http://" + ln.Addr().String() + "/dns-query?dns=AAAAAAAAAAAAAAAA")
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || len(body) != 32 {
		t.Fatalf("status = %d, body = %d bytes; want 200 with the 32-byte answer", resp.StatusCode, len(body))
	}
}

// A GET /dns-query that declares a body and never sends it must still be
// answered, and the connection must close right after the answer. Clearing the
// read deadline here would let net/http's post-handler drain wait indefinitely.
func TestHTTP1GETWithUnreadBodyClosesConnectionWithoutDraining(t *testing.T) {
	backend := okBackend()
	defer backend.Close()
	g := regGateway(t, backend.URL+"/dns-query", backend.Client())
	ln := startRegServer(t, g)
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	// 12 zero bytes as raw base64url: the smallest valid DNS message. The
	// declared body is intentionally not sent.
	if _, err := fmt.Fprintf(conn,
		"GET /dns-query?dns=AAAAAAAAAAAAAAAA HTTP/1.1\r\nHost: %s\r\nContent-Length: 1024\r\n\r\n",
		ln.Addr().String()); err != nil {
		t.Fatalf("write request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read response before unread body arrived: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var one [1]byte
	if n, err := conn.Read(one[:]); n != 0 || err != io.EOF {
		t.Fatalf("connection after response = (%d, %v), want (0, EOF)", n, err)
	}
}

// An unread GET body triggers an immediate HTTP/1 read deadline so net/http
// will not drain it after the handler returns. That deadline must not prevent
// the handler from completing a valid query while the backend is still within
// its own timeout.
func TestHTTP1GETWithUnreadBodyStillRelaysSlowBackendResponse(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(600 * time.Millisecond)
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(make([]byte, 32))
	}))
	defer backend.Close()
	g := regGateway(t, backend.URL+"/dns-query", backend.Client())
	ln := serveOnLoopback(t, &http.Server{
		Handler:           g,
		ReadHeaderTimeout: 200 * time.Millisecond,
		ReadTimeout:       300 * time.Millisecond,
		WriteTimeout:      serverWriteTimeout(g.bodyReadTimeout, g.queueWait, g.upstreamTimeout),
	})
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	// The declared body is deliberately not sent. The handler must still
	// complete the query after the server's 300 ms ReadTimeout has elapsed.
	if _, err := fmt.Fprintf(conn,
		"GET /dns-query?dns=AAAAAAAAAAAAAAAA HTTP/1.1\r\nHost: %s\r\nContent-Length: 1024\r\n\r\n",
		ln.Addr().String()); err != nil {
		t.Fatalf("write request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read delayed backend response: %v", err)
	}
	body, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if readErr != nil {
		t.Fatalf("read response body: %v", readErr)
	}
	if closeErr != nil {
		t.Fatalf("close response body: %v", closeErr)
	}
	if resp.StatusCode != http.StatusOK || len(body) != 32 {
		t.Fatalf("status = %d, body = %d bytes; want 200 with 32 bytes", resp.StatusCode, len(body))
	}
	if !resp.Close {
		t.Fatalf("response did not close the HTTP/1 connection: headers=%v", resp.Header)
	}
	var one [1]byte
	if n, err := conn.Read(one[:]); n != 0 || err != io.EOF {
		t.Fatalf("connection after response = (%d, %v), want (0, EOF)", n, err)
	}
}
