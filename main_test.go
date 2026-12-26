package main

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testDNSBody = "0123456789ab"

func newFixedWindowLimiter(limit int, window time.Duration) *fixedWindowLimiter {
	return newFixedWindowLimiterWithMaxKeys(limit, window, defaultRateLimitClients)
}

// newTestGateway builds a gateway through the production constructor and
// freezes the limiter clock so rate-limit windows never roll over mid-test.
func newTestGateway(t testing.TB, o gatewayOptions) *gateway {
	t.Helper()
	g, err := newGateway(o)
	if err != nil {
		t.Fatalf("newGateway: %v", err)
	}
	g.limiter.now = func() time.Time { return time.Unix(120, 0) }
	return g
}

// postReq builds a DoH POST request with the required content type.
func postReq(body io.Reader) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/dns-query", body)
	r.Header.Set("Content-Type", "application/dns-message")
	return r
}

func TestUnconsumedRequestBodiesCloseConnection(t *testing.T) {
	tests := []struct {
		name          string
		method        string
		path          string
		body          string
		contentType   string
		contentLength int64
		wantStatus    int
		setup         func(*gateway, *http.Request)
	}{
		{
			name: "wrong DoH method", method: http.MethodPut, path: "/dns-query",
			body: testDNSBody, wantStatus: http.StatusMethodNotAllowed,
		},
		{
			name: "rate limited", method: http.MethodPost, path: "/dns-query",
			body: testDNSBody, contentType: "application/dns-message", wantStatus: http.StatusTooManyRequests,
			setup: func(g *gateway, r *http.Request) {
				r.RemoteAddr = "192.0.2.1:1234"
				g.limiter.admit(testAddr("192.0.2.1"))
			},
		},
		{
			name: "active request limit", method: http.MethodPost, path: "/dns-query",
			body: testDNSBody, contentType: "application/dns-message", wantStatus: http.StatusServiceUnavailable,
			setup: func(g *gateway, _ *http.Request) { g.activeSlots <- struct{}{} },
		},
		{
			name: "unsupported content type", method: http.MethodPost, path: "/dns-query",
			body: testDNSBody, contentType: "text/plain", wantStatus: http.StatusUnsupportedMediaType,
		},
		{
			name: "declared oversized body", method: http.MethodPost, path: "/dns-query",
			body: strings.Repeat("x", maxDNSMessageBytes+1), contentType: "application/dns-message",
			contentLength: maxDNSMessageBytes + 1, wantStatus: http.StatusRequestEntityTooLarge,
		},
		{
			name: "streamed oversized body", method: http.MethodPost, path: "/dns-query",
			body: strings.Repeat("x", maxDNSMessageBytes+1), contentType: "application/dns-message",
			contentLength: -1, wantStatus: http.StatusRequestEntityTooLarge,
		},
		{
			name: "read-only endpoint ignores body", method: http.MethodGet, path: "/healthz",
			body: "ignored", wantStatus: http.StatusOK,
		},
		{
			name: "unknown route", method: http.MethodGet, path: "/unknown",
			body: "ignored", wantStatus: http.StatusNotFound,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := newTestGateway(t, gatewayOptions{
				BackendURL: "http://127.0.0.1:1", RateLimit: 1, Processing: 1,
				MaxActive: 1, UpstreamTimeout: 2 * time.Second,
				TrustedIPHeader: "X-Forwarded-For",
			})
			r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			if tc.contentLength != 0 {
				r.ContentLength = tc.contentLength
			}
			if tc.contentType != "" {
				r.Header.Set("Content-Type", tc.contentType)
			}
			if tc.setup != nil {
				tc.setup(g, r)
			}

			w := httptest.NewRecorder()
			g.ServeHTTP(w, r)
			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", w.Code, tc.wantStatus)
			}
			if got := w.Header().Get("Connection"); got != "close" {
				t.Fatalf("Connection = %q, want close for unread request body", got)
			}
		})
	}
}

func TestUnconsumedRequestBodyDoesNotCloseHTTP2Connection(t *testing.T) {
	g := newTestGateway(t, gatewayOptions{BackendURL: "http://127.0.0.1:1"})
	r := httptest.NewRequest(http.MethodGet, "/healthz", strings.NewReader("ignored"))
	r.Proto = "HTTP/2.0"
	r.ProtoMajor = 2
	r.ProtoMinor = 0

	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
	if got := w.Header().Get("Connection"); got != "" {
		t.Fatalf("HTTP/2 Connection header = %q, want none", got)
	}
}

// okBackend answers every query with testDNSBody.
func okBackend() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write([]byte(testDNSBody))
	}))
}

// testAddr parses a literal address for limiter keys.
func testAddr(s string) netip.Addr { return netip.MustParseAddr(s) }

func testGateway(t testing.TB, backend string, limit int, concurrency int) *gateway {
	t.Helper()
	return newTestGateway(t, gatewayOptions{
		BackendURL:      backend,
		RateLimit:       limit,
		Processing:      concurrency,
		MaxActive:       5000,
		UpstreamTimeout: 2 * time.Second,
		TrustedIPHeader: "X-Forwarded-For",
	})
}

func TestNormalizeListenAddr(t *testing.T) {
	tests := map[string]string{
		"8080":             ":8080",
		"+8080":            ":8080",
		" 8080 ":           ":8080",
		":8080":            ":8080",
		"127.0.0.1:8080":   "127.0.0.1:8080",
		" 127.0.0.1:8080 ": "127.0.0.1:8080",
		"[::]:8080":        "[::]:8080",
		"":                 defaultListen,
		"   ":              defaultListen,
		"0":                defaultListen,
		"-1":               defaultListen,
		"65536":            defaultListen,
		"999999999999999999999999999999999999999999": defaultListen,
	}
	for in, want := range tests {
		if got := normalizeListenAddr(in); got != want {
			t.Errorf("normalizeListenAddr(%q)=%q, want %q", in, got, want)
		}
	}
}
func TestRateLimitPerClient(t *testing.T) {
	backend := okBackend()
	defer backend.Close()
	g := testGateway(t, backend.URL, 2, 10)
	for i := 0; i < 2; i++ {
		r := postReq(strings.NewReader(testDNSBody))
		r.Header.Set("X-Forwarded-For", "192.0.2.10")
		r.ContentLength = int64(len(testDNSBody))
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("request %d: got %d, want %d", i+1, w.Code, http.StatusOK)
		}
	}
	r := postReq(strings.NewReader(testDNSBody))
	r.Header.Set("X-Forwarded-For", "192.0.2.10")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("got %d, want %d", w.Code, http.StatusTooManyRequests)
	}
	r = postReq(strings.NewReader(testDNSBody))
	r.Header.Set("X-Forwarded-For", "192.0.2.11")
	w = httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("second client got %d, want %d", w.Code, http.StatusOK)
	}
}
func TestRateLimiterClientCap(t *testing.T) {
	l := newFixedWindowLimiterWithMaxKeys(10, time.Minute, 2)
	l.now = func() time.Time { return time.Unix(120, 0) }
	if l.admit(testAddr("198.51.100.1")) != 0 {
		t.Fatal("first client denied")
	}
	if l.admit(testAddr("198.51.100.2")) != 0 {
		t.Fatal("second client denied")
	}
	if l.admit(testAddr("198.51.100.3")) == 0 {
		t.Fatal("third client exceeded key cap but was allowed")
	}
	if l.admit(testAddr("198.51.100.1")) != 0 {
		t.Fatal("existing client denied after key cap reached")
	}
}
func TestDoHContentTypeAndSize(t *testing.T) {
	backend := okBackend()
	defer backend.Close()
	g := testGateway(t, backend.URL, 100, 10)
	badType := httptest.NewRequest(http.MethodPost, "/dns-query", strings.NewReader(testDNSBody))
	badType.Header.Set("Content-Type", "text/plain")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, badType)
	if w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("bad content type: got %d", w.Code)
	}
	parameterizedType := httptest.NewRequest(http.MethodPost, "/dns-query", strings.NewReader(testDNSBody))
	parameterizedType.Header.Set("Content-Type", "application/dns-message; charset=utf-8")
	w = httptest.NewRecorder()
	g.ServeHTTP(w, parameterizedType)
	if w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("parameterized content type: got %d, want %d", w.Code, http.StatusUnsupportedMediaType)
	}
	duplicateType := httptest.NewRequest(http.MethodPost, "/dns-query", strings.NewReader(testDNSBody))
	duplicateType.Header.Add("Content-Type", "application/dns-message")
	duplicateType.Header.Add("Content-Type", "text/plain")
	w = httptest.NewRecorder()
	g.ServeHTTP(w, duplicateType)
	if w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("duplicate content types: got %d, want %d", w.Code, http.StatusUnsupportedMediaType)
	}
	tooLarge := postReq(strings.NewReader(strings.Repeat("a", maxDNSMessageBytes+1)))
	tooLarge.ContentLength = maxDNSMessageBytes + 1
	w = httptest.NewRecorder()
	g.ServeHTTP(w, tooLarge)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize body: got %d", w.Code)
	}
}
func TestStrictDoHContentTypeUsesHTTPOptionalWhitespace(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{value: "application/dns-message", want: true},
		{value: "APPLICATION/DNS-MESSAGE", want: true},
		{value: " \tapplication/dns-message\t ", want: true},
		{value: "application/dnſ-message", want: false},
		{value: "\u00a0application/dns-message", want: false},
		{value: "application/dns-message\u00a0", want: false},
	} {
		header := make(http.Header)
		header.Set("Content-Type", tc.value)
		if got := isStrictDoHContentType(header); got != tc.want {
			t.Errorf("Content-Type %q accepted=%t, want %t", tc.value, got, tc.want)
		}
	}
	header := make(http.Header)
	header.Add("Content-Type", "application/dns-message")
	header.Add("Content-Type", "application/dns-message")
	if isStrictDoHContentType(header) {
		t.Fatal("duplicate identical Content-Type values were accepted")
	}
}

func TestBackendDuplicateDoHContentTypeRejected(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Content-Type", "application/dns-message")
		w.Header().Add("Content-Type", "text/plain")
		_, _ = w.Write([]byte(testDNSBody))
	}))
	defer backend.Close()
	g := testGateway(t, backend.URL, 100, 10)
	w := httptest.NewRecorder()
	g.ServeHTTP(w, postReq(strings.NewReader(testDNSBody)))
	if w.Code != http.StatusBadGateway {
		t.Fatalf("duplicate backend content types: got %d, want %d", w.Code, http.StatusBadGateway)
	}
}

func TestDoHGETParameterValidation(t *testing.T) {
	valid := base64.RawURLEncoding.EncodeToString([]byte(testDNSBody))
	if !isValidDoHGetParameter(valid) {
		t.Fatal("valid raw base64url parameter rejected")
	}
	if isValidDoHGetParameter("AQ==") {
		t.Fatal("padded base64url parameter accepted")
	}
	if isValidDoHGetParameter(strings.Repeat("A", base64.RawURLEncoding.EncodedLen(maxDNSMessageBytes)+1)) {
		t.Fatal("oversize base64url parameter accepted")
	}
	if isValidDoHGetParameter("AAAA") {
		t.Fatal("3-byte payload below the 12-byte DNS header accepted")
	}
	if isValidDoHGetParameter(strings.Repeat("A", 15)+"=") || isValidDoHGetParameter("AAAAAAAAAAAAAAA!") {
		t.Fatal("invalid alphabet accepted")
	}
	if isValidDoHGetParameter(strings.Repeat("A", 17)+"B") || isValidDoHGetParameter(strings.Repeat("A", 18)+"B") {
		t.Fatal("non-zero unused Base64URL trailing bits accepted")
	}
	if !isValidDoHGetParameter(strings.Repeat("A", 18)) || !isValidDoHGetParameter(strings.Repeat("A", 19)) {
		t.Fatal("canonical Base64URL values with two- or three-character final groups rejected")
	}
	if !isValidDoHGetParameter(base64.RawURLEncoding.EncodeToString(make([]byte, maxDNSMessageBytes))) {
		t.Fatal("max-size payload rejected")
	}
}
func TestDoHGETParameterValidationAllocs(t *testing.T) {
	valid := base64.RawURLEncoding.EncodeToString([]byte(testDNSBody + testDNSBody))
	if !isValidDoHGetParameter(valid) {
		t.Fatal("valid raw base64url parameter rejected")
	}
	allocs := testing.AllocsPerRun(1000, func() {
		if !isValidDoHGetParameter(valid) {
			t.Fatal("valid raw base64url parameter rejected during allocation check")
		}
	})
	if allocs != 0 {
		t.Fatalf("validation allocated %.2f times per call, want 0", allocs)
	}
}
func TestProcessingConcurrencyQueues(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
			<-release
		default:
		}
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write([]byte(testDNSBody))
	}))
	defer backend.Close()
	g := testGateway(t, backend.URL, 100, 1)
	// The second request must queue behind the first. A wider wait keeps a
	// loaded runner from turning the 50 ms hold into a 503.
	g.queueWait = 2 * time.Second
	var wg sync.WaitGroup
	firstDone := make(chan struct{})
	secondDone := make(chan struct{})
	wg.Add(2)
	go func() {
		defer wg.Done()
		r := postReq(strings.NewReader(testDNSBody))
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Errorf("first request: got %d, want %d", w.Code, http.StatusOK)
		}
		close(firstDone)
	}()
	<-entered
	go func() {
		defer wg.Done()
		r := postReq(strings.NewReader(testDNSBody))
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Errorf("queued request: got %d, want %d", w.Code, http.StatusOK)
		}
		close(secondDone)
	}()
	select {
	case <-secondDone:
		t.Fatal("second request completed before processing slot was released")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-firstDone
	<-secondDone
	wg.Wait()
}
func TestActiveRequestCap(t *testing.T) {
	backend := okBackend()
	defer backend.Close()
	g := newTestGateway(t, gatewayOptions{
		BackendURL:       backend.URL,
		RateLimit:        100000,
		RateLimitClients: 16,
		MaxActive:        1,
		Processing:       1,
		QueueWait:        time.Second,
		UpstreamTimeout:  2 * time.Second,
		TrustedIPHeader:  "X-Forwarded-For",
	})
	g.activeSlots <- struct{}{}
	defer func() { <-g.activeSlots }()
	r := postReq(strings.NewReader(testDNSBody))
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("got %d, want %d", w.Code, http.StatusServiceUnavailable)
	}
}
func TestBackendPoolSizing(t *testing.T) {
	transport := newHTTPClient(defaultConcurrency).Transport.(*http.Transport)
	if transport.MaxIdleConnsPerHost != defaultConcurrency {
		t.Fatalf("MaxIdleConnsPerHost=%d, want %d", transport.MaxIdleConnsPerHost, defaultConcurrency)
	}
	if transport.MaxConnsPerHost != defaultConcurrency {
		t.Fatalf("MaxConnsPerHost=%d, want %d", transport.MaxConnsPerHost, defaultConcurrency)
	}
	transport = newHTTPClient(200).Transport.(*http.Transport)
	if transport.MaxIdleConns != 200 || transport.MaxIdleConnsPerHost != 200 || transport.MaxConnsPerHost != 200 {
		t.Fatalf("pool sizes=%d/%d/%d, want 200/200/200", transport.MaxIdleConns, transport.MaxIdleConnsPerHost, transport.MaxConnsPerHost)
	}
	if g := testGateway(t, "http://127.0.0.1:1", 100, 3); cap(g.processingSlots) != 3 || g.client.Transport.(*http.Transport).MaxConnsPerHost != 3 {
		t.Fatal("constructor did not size the backend pool from MAX_CONCURRENT_REQUESTS")
	}
}
func TestActiveRequestBurstCapacity(t *testing.T) {
	const burst = 128
	const processingCap = 8
	backendRelease := make(chan struct{})
	backendEntered := make(chan struct{}, burst)
	var backendMu sync.Mutex
	backendActive := 0
	backendPeak := 0
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendMu.Lock()
		backendActive++
		if backendActive > backendPeak {
			backendPeak = backendActive
		}
		backendMu.Unlock()
		backendEntered <- struct{}{}
		<-backendRelease
		backendMu.Lock()
		backendActive--
		backendMu.Unlock()
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write([]byte(testDNSBody))
	}))
	defer backend.Close()
	g := newTestGateway(t, gatewayOptions{
		BackendURL:       backend.URL,
		RateLimit:        100000,
		RateLimitClients: burst,
		MaxActive:        burst,
		Processing:       processingCap,
		QueueWait:        10 * time.Second,
		UpstreamTimeout:  5 * time.Second,
		TrustedIPHeader:  "X-Forwarded-For",
	})
	var wg sync.WaitGroup
	results := make(chan int, burst)
	wg.Add(burst)
	for i := 0; i < burst; i++ {
		go func() {
			defer wg.Done()
			r := postReq(strings.NewReader(testDNSBody))
			r.Header.Set("X-Forwarded-For", "198.18.0.1")
			w := httptest.NewRecorder()
			g.ServeHTTP(w, r)
			results <- w.Code
		}()
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(g.activeSlots) < burst && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := len(g.activeSlots); got != burst {
		t.Fatalf("active slots reached %d, want %d", got, burst)
	}
	for i := 0; i < processingCap; i++ {
		select {
		case <-backendEntered:
		case <-time.After(2 * time.Second):
			t.Fatalf("only %d backend requests entered; want %d", i, processingCap)
		}
	}
	backendMu.Lock()
	peak := backendPeak
	backendMu.Unlock()
	if peak > processingCap {
		t.Fatalf("backend peak concurrency=%d, want <= %d", peak, processingCap)
	}
	close(backendRelease)
	wg.Wait()
	close(results)
	ok := 0
	for code := range results {
		if code == http.StatusOK {
			ok++
		}
	}
	if ok != burst {
		t.Fatalf("successful requests=%d, want %d", ok, burst)
	}
	if got := len(g.activeSlots); got != 0 {
		t.Fatalf("active slots after completion=%d, want 0", got)
	}
	backendMu.Lock()
	finalActive := backendActive
	backendMu.Unlock()
	if finalActive != 0 {
		t.Fatalf("backend active requests after completion=%d, want 0", finalActive)
	}
}
func TestHealthEndpoint(t *testing.T) {
	g := testGateway(t, "http://127.0.0.1:1", 100, 1)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	g.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d", w.Code)
	}
	if got := w.Header().Get("Connection"); got == "close" {
		t.Fatalf("bodyless HTTP/1 request unexpectedly closed its connection")
	}
	body, _ := io.ReadAll(w.Result().Body)
	if string(body) != "ok\n" {
		t.Fatalf("body=%q", body)
	}
}

type failingReader struct {
	readErr error
}

func (r failingReader) Read([]byte) (int, error) { return 0, r.readErr }
func (r failingReader) Close() error             { return nil }
func TestResponseConnectionHeaderTokensAreStripped(t *testing.T) {
	src := make(http.Header)
	src.Add("Connection", "X-Request-Token, X-Another")
	src.Set("X-Request-Token", "secret")
	src.Set("X-Another", "secret2")
	src.Set("Proxy-Connection", "keep-alive")
	src.Set("X-Keep", "safe")
	dst := make(http.Header)
	copyResponseHeaders(dst, src)
	if dst.Get("X-Request-Token") != "" || dst.Get("X-Another") != "" {
		t.Fatalf("connection-token response headers leaked: %v", dst)
	}
	if dst.Get("Proxy-Connection") != "" {
		t.Fatalf("legacy hop-by-hop response header leaked: %v", dst)
	}
	if dst.Get("X-Keep") != "safe" {
		t.Fatalf("ordinary response header lost: %v", dst)
	}
}
func TestKoyebClientIPUsesLastXForwardedFor(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/dns-query?dns=AA", nil)
	r.Header.Set("X-Forwarded-For", "198.51.100.10, 203.0.113.10")
	g := testGateway(t, "http://127.0.0.1:1", 100, 1)
	got := g.clientIP(r).String()
	if got != "203.0.113.10" {
		t.Fatalf("got %q, want last X-Forwarded-For address", got)
	}
}
func TestPOSTReadErrorRejected(t *testing.T) {
	var called atomic.Bool
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called.Store(true)
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write([]byte(testDNSBody))
	}))
	defer backend.Close()
	g := testGateway(t, backend.URL, 100, 10)
	r := httptest.NewRequest(http.MethodPost, "/dns-query", nil)
	r.Body = failingReader{readErr: errors.New("synthetic read failure")}
	r.ContentLength = -1 // unknown length: the body must be read and fail
	r.Header.Set("Content-Type", "application/dns-message")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("got %d, want %d", w.Code, http.StatusBadRequest)
	}
	if got := w.Header().Get("Connection"); got != "close" {
		t.Fatalf("Connection = %q, want close after an unread body error", got)
	}
	if called.Load() {
		t.Fatal("backend was called after request body read failure")
	}
}

// A POST body that fails because the client went away gets no response and is
// not counted: nobody can read it (README, /dns-query).
func TestPOSTBodyErrorAfterDisconnectIsNotCounted(t *testing.T) {
	g := testGateway(t, "http://127.0.0.1:1/dns-query", 100, 10)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := postReq(failingReader{readErr: errors.New("synthetic disconnect")}).WithContext(ctx)
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, r)
	if rec.Body.Len() != 0 {
		t.Fatalf("response body written for a disconnected client: %q", rec.Body.String())
	}
	if got := g.metrics.responses4xxTotal.Load(); got != 0 {
		t.Fatalf("disconnected client counted as %d 4xx responses, want 0", got)
	}
}

func TestPOSTTimeoutAfterDisconnectIsNotCounted(t *testing.T) {
	g := testGateway(t, "http://127.0.0.1:1/dns-query", 100, 10)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := postReq(failingReader{readErr: os.ErrDeadlineExceeded}).WithContext(ctx)
	r.ContentLength = -1 // Force the body-read path rather than the declared-length check.
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, r)
	if rec.Body.Len() != 0 {
		t.Fatalf("response body written for a disconnected client: %q", rec.Body.String())
	}
	if got := g.metrics.responses4xxTotal.Load(); got != 0 {
		t.Fatalf("timed-out disconnected client counted as %d 4xx responses, want 0", got)
	}
}
func probeResponse(t *testing.T, r *http.Request, rcode byte) []byte {
	dns := r.URL.Query().Get("dns")
	if dns == "" {
		t.Errorf("readiness probe did not send a dns parameter")
		return nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(dns)
	if err != nil || len(decoded) <= 12 {
		t.Errorf("readiness probe sent an unparseable dns parameter: %q", dns)
		return nil
	}
	resp := make([]byte, 12, len(decoded)+16)
	copy(resp, decoded[:2])
	resp[2] = 0x81
	resp[3] = 0x80 | rcode
	resp[5] = 0x01
	resp = append(resp, decoded[12:]...)
	if rcode == 0 {
		// One answer: A 127.0.0.1, name compressed to the question.
		resp[7] = 0x01
		resp = append(resp, 0xc0, 0x0c, 0, 1, 0, 1, 0, 0, 0, 0, 0, 4, 127, 0, 0, 1)
	}
	return resp
}
func TestReadyEndpointTracksBackend(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(probeResponse(t, r, 0))
	}))
	g := testGateway(t, backend.URL, 100, 10)
	w := httptest.NewRecorder()
	g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("live backend: got %d", w.Code)
	}
	backend.Close()
	w = httptest.NewRecorder()
	g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("dead backend: got %d, want %d", w.Code, http.StatusServiceUnavailable)
	}
}
func TestReadyEndpointRejectsDuplicateContentType(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Content-Type", "application/dns-message")
		w.Header().Add("Content-Type", "text/plain")
		_, _ = w.Write(probeResponse(t, r, 0))
	}))
	defer backend.Close()
	g := testGateway(t, backend.URL, 100, 10)
	w := httptest.NewRecorder()
	g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("duplicate readiness content types: got %d, want %d", w.Code, http.StatusServiceUnavailable)
	}
}

func TestMetricsEndpoint(t *testing.T) {
	g := testGateway(t, "http://127.0.0.1:1", 100, 1)
	g.metrics.requestsTotal.Add(7)
	g.metrics.queueWaitSamples.Add(2)
	g.metrics.queueWaitNanos.Add(uint64(150 * time.Millisecond))
	g.metrics.backendLatencySamples.Add(5)
	w := httptest.NewRecorder()
	g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("got %d, want %d", w.Code, http.StatusOK)
	}
	body := w.Body.String()
	for _, want := range []string{
		"doh_gateway_requests_total 7",
		"doh_gateway_queue_timeout_total",
		"doh_gateway_ready_probe_total{result=\"ready\"}",
		"doh_gateway_queue_wait_seconds_total 0.150000",
		"doh_gateway_queue_wait_samples_total 2",
		"doh_gateway_backend_latency_samples_total 5",
		"# HELP doh_gateway_backend_latency_seconds_total Total time from request send until the body is fully read for MosDNS responses that pass the gateway's HTTP status, media-type and DNS-message size checks.",
		"# HELP doh_gateway_backend_latency_samples_total MosDNS response bodies that pass the gateway's HTTP status, media-type and DNS-message size checks.",
		"doh_gateway_build_info{version=",
		`doh_gateway_responses_total{class="2xx"}`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q in %s", want, body)
		}
	}
	if strings.Contains(body, "3xx") {
		t.Fatal("metrics still expose the always-zero 3xx series")
	}
}
func TestMaxSizeResponseAccepted(t *testing.T) {
	boundaryBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(make([]byte, maxDNSMessageBytes))
	}))
	defer boundaryBackend.Close()
	g := testGateway(t, boundaryBackend.URL, 100, 10)
	w := httptest.NewRecorder()
	r := postReq(strings.NewReader(testDNSBody))
	g.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("max-size response: got %d, want %d", w.Code, http.StatusOK)
	}
}
func TestGETPreservesExistingBackendQuery(t *testing.T) {
	payload := []byte(testDNSBody)
	encoded := base64.RawURLEncoding.EncodeToString(payload)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("static") != "yes" {
			t.Errorf("backend lost its static query param: %q", r.URL.RawQuery)
		}
		if r.URL.Query().Get("dns") != encoded {
			t.Errorf("backend got dns=%q, want %q", r.URL.Query().Get("dns"), encoded)
		}
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(payload)
	}))
	defer backend.Close()
	g := testGateway(t, backend.URL+"?static=yes", 100, 10)
	w := httptest.NewRecorder()
	g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/dns-query?dns="+encoded, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("got %d", w.Code)
	}
}
func TestGETValidBase64URL(t *testing.T) {
	payload := []byte(testDNSBody)
	encoded := base64.RawURLEncoding.EncodeToString(payload)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("dns") != encoded {
			t.Errorf("backend got dns=%q, want %q", r.URL.Query().Get("dns"), encoded)
		}
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(payload)
	}))
	defer backend.Close()
	g := testGateway(t, backend.URL, 100, 10)
	w := httptest.NewRecorder()
	g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/dns-query?dns="+encoded, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("got %d", w.Code)
	}
	if got := w.Body.Bytes(); string(got) != string(payload) {
		t.Fatalf("body=%x, want %x", got, payload)
	}
}
func TestFixedWindowResets(t *testing.T) {
	l := newFixedWindowLimiter(1, time.Minute)
	l.now = func() time.Time { return time.Unix(120, 0) }
	if l.admit(testAddr("198.51.100.1")) != 0 {
		t.Fatal("first request denied")
	}
	if l.admit(testAddr("198.51.100.1")) == 0 {
		t.Fatal("second request allowed in same window")
	}
	l.now = func() time.Time { return time.Unix(180, 0) }
	if l.admit(testAddr("198.51.100.1")) != 0 {
		t.Fatal("request denied after window reset")
	}
}
func TestFixedWindowRetryAfter(t *testing.T) {
	l := newFixedWindowLimiter(1, time.Minute)
	l.now = func() time.Time { return time.Unix(125, 0) }
	if got := l.admit(testAddr("198.51.100.20")); got != 0 {
		t.Fatalf("first request denied (retry-after=%d)", got)
	}
	if got := l.admit(testAddr("198.51.100.20")); got != 55 {
		t.Fatalf("retry-after=%d, want 55", got)
	}
	l.now = func() time.Time { return time.Unix(179, 0) }
	if got := l.admit(testAddr("198.51.100.20")); got != 1 {
		t.Fatalf("retry-after=%d, want 1", got)
	}
	// A new client rejected by the key cap gets the same window-based value.
	capped := newFixedWindowLimiterWithMaxKeys(10, time.Minute, 1)
	capped.now = func() time.Time { return time.Unix(125, 0) }
	capped.admit(testAddr("198.51.100.1"))
	if got := capped.admit(testAddr("198.51.100.2")); got != 55 {
		t.Fatalf("key-cap retry-after=%d, want 55", got)
	}
}
func TestFixedWindowRetryAfterDoesNotOverflowForLargeWindows(t *testing.T) {
	const maxDurationNanos int64 = 1<<63 - 1
	remaining := maxDurationNanos
	want := remaining / int64(time.Second)
	if remaining%int64(time.Second) != 0 {
		want++
	}
	maxInt := int64(math.MaxInt)
	if want > maxInt {
		want = maxInt
	}
	if got := secondsToWindowEnd(0, maxDurationNanos); int64(got) != want {
		t.Fatalf("large-window Retry-After=%d, want %d", got, want)
	}
}

func TestSlowBodyDoesNotHoldProcessingSlot(t *testing.T) {
	backend := okBackend()
	defer backend.Close()
	g := testGateway(t, backend.URL, 100, 1)
	pr, pw := io.Pipe()
	slow := postReq(pr)
	slow.Header.Set("X-Forwarded-For", "192.0.2.50")
	slowDone := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, slow)
		slowDone <- w.Code
	}()
	fast := postReq(strings.NewReader(testDNSBody))
	fast.Header.Set("X-Forwarded-For", "192.0.2.51")
	fastDone := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, fast)
		fastDone <- w.Code
	}()
	select {
	case code := <-fastDone:
		if code != http.StatusOK {
			t.Fatalf("fast request got %d, want %d", code, http.StatusOK)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("fast request blocked behind a client that is still sending its body")
	}
	if _, err := pw.Write([]byte(testDNSBody)); err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()
	select {
	case code := <-slowDone:
		if code != http.StatusOK {
			t.Fatalf("slow request got %d, want %d", code, http.StatusOK)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("slow request never completed")
	}
}
func TestPOSTShortBodyRejected(t *testing.T) {
	var hits int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write([]byte(testDNSBody))
	}))
	defer backend.Close()
	g := testGateway(t, backend.URL, 100, 10)
	r := postReq(strings.NewReader(testDNSBody[:11]))
	// Exercise the actual short-body read path, not the declared-length fast reject.
	r.ContentLength = -1
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("got %d, want %d", w.Code, http.StatusBadRequest)
	}
	if atomic.LoadInt32(&hits) != 0 {
		t.Fatal("backend was called for a body shorter than a DNS header")
	}
}
func TestClientHeadersAreNotForwarded(t *testing.T) {
	seen := make(chan http.Header, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Clone()
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write([]byte(testDNSBody))
	}))
	defer backend.Close()
	g := testGateway(t, backend.URL, 100, 10)
	r := postReq(strings.NewReader(testDNSBody))
	r.Header.Set("Cookie", "session=secret")
	r.Header.Set("Authorization", "Bearer secret")
	r.Header.Set("X-Forwarded-For", "203.0.113.5")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d", w.Code)
	}
	got := <-seen
	if got.Get("Cookie") != "" || got.Get("Authorization") != "" {
		t.Fatalf("client credentials leaked upstream: %v", got)
	}
	// MosDNS does not use the client address, so the gateway sends none.
	if got.Get("X-Forwarded-For") != "" || got.Get("Accept") != "application/dns-message" {
		t.Fatalf("unexpected upstream headers: %v", got)
	}
}
func TestRateLimitKeyGroupsIPv6By64(t *testing.T) {
	key := func(s string) netip.Addr { return rateLimitKey(netip.MustParseAddr(s)) }
	if a, b := key("2001:db8:1:2::1"), key("2001:db8:1:2:ffff::9"); a != b {
		t.Fatalf("same /64 produced different keys: %v vs %v", a, b)
	}
	if key("2001:db8:1:2::1") == key("2001:db8:1:3::1") {
		t.Fatal("different /64 networks share a key")
	}
	if got := key("198.51.100.7"); got != testAddr("198.51.100.7") {
		t.Fatalf("IPv4 key changed: %v", got)
	}
	if got := rateLimitKey(netip.Addr{}); got.IsValid() {
		t.Fatalf("undeterminable client got key %v, want the zero Addr", got)
	}
}
func TestClientIPHeaderTrust(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/dns-query?dns=AA", nil)
	r.Header.Set("X-Forwarded-For", "203.0.113.9")
	r.Header.Set("X-Real-IP", "203.0.113.8")
	// With no CLIENT_IP_HEADER configured, the header is never consulted.
	g := testGateway(t, "http://127.0.0.1:1", 100, 1)
	g.trustedIPHeader = ""
	if got := g.clientIP(r).String(); got != "192.0.2.1" {
		t.Fatalf("with header trust disabled got %q, want the socket peer", got)
	}
	// Only the configured header is trusted: X-Real-IP is client-controlled
	// unless the proxy strips it, so a missing or invalid trusted value falls
	// back to the socket peer.
	for _, xff := range []string{"", "not-an-ip"} {
		r = httptest.NewRequest(http.MethodGet, "/dns-query?dns=AA", nil)
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		r.Header.Set("X-Real-IP", "203.0.113.8")
		if got := g.clientIP(r).String(); got != "192.0.2.1" {
			t.Fatalf("XFF=%q: got %q, want the socket peer (X-Real-IP must not be trusted)", xff, got)
		}
	}
}

// The trusted header is honored only when the socket peer is inside one of
// the trusted proxy ranges; a direct client with a spoofed header falls back
// to its own address.
func TestClientIPRequiresTrustedProxy(t *testing.T) {
	g := testGateway(t, "http://127.0.0.1:1", 100, 1)
	trusted, err := netip.ParsePrefix("10.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	g.trustProxyCIDRs = []netip.Prefix{trusted.Masked()}
	g.trustedIPHeader = "X-Forwarded-For"

	r := httptest.NewRequest(http.MethodGet, "/dns-query?dns=AA", nil)
	r.Header.Set("X-Forwarded-For", "203.0.113.7")
	if got := g.clientIP(r).String(); got != "192.0.2.1" {
		t.Fatalf("direct client with spoofed header got %q, want its socket peer", got)
	}

	r = httptest.NewRequest(http.MethodGet, "/dns-query?dns=AA", nil)
	r.RemoteAddr = "10.1.2.3:5555"
	r.Header.Set("X-Forwarded-For", "203.0.113.7")
	if got := g.clientIP(r).String(); got != "203.0.113.7" {
		t.Fatalf("trusted proxy peer got %q, want the header address", got)
	}

	// An invalid header value from a trusted peer still falls back.
	r = httptest.NewRequest(http.MethodGet, "/dns-query?dns=AA", nil)
	r.RemoteAddr = "10.1.2.3:5555"
	r.Header.Set("X-Forwarded-For", "not-an-ip")
	if got := g.clientIP(r).String(); got != "10.1.2.3" {
		t.Fatalf("invalid header value got %q, want the proxy's own address", got)
	}

	// IPv6 proxies are matched with an IPv6 prefix.
	g.trustProxyCIDRs = []netip.Prefix{netip.MustParsePrefix("2001:db8::/32")}
	r = httptest.NewRequest(http.MethodGet, "/dns-query?dns=AA", nil)
	r.RemoteAddr = "[2001:db8:1::1]:5555"
	r.Header.Set("X-Forwarded-For", "203.0.113.7")
	if got := g.clientIP(r).String(); got != "203.0.113.7" {
		t.Fatalf("IPv6 trusted proxy got %q, want the header address", got)
	}
}

func TestParseTrustedProxyPrefixes(t *testing.T) {
	if prefixes, err := parseTrustedProxyPrefixes(""); err != nil || prefixes != nil {
		t.Fatalf("empty list: %v %v", prefixes, err)
	}
	prefixes, err := parseTrustedProxyPrefixes(" 10.0.0.0/8, 2001:db8::/32 ,")
	if err != nil {
		t.Fatal(err)
	}
	if len(prefixes) != 2 || prefixes[0].String() != "10.0.0.0/8" || prefixes[1].String() != "2001:db8::/32" {
		t.Fatalf("got %v", prefixes)
	}
	if _, err := parseTrustedProxyPrefixes("10.0.0.0/8,bogus"); err == nil {
		t.Fatal("invalid CIDR accepted")
	}
	for _, empty := range []string{",", ", ,", " , , "} {
		if prefixes, err := parseTrustedProxyPrefixes(empty); err == nil || prefixes != nil {
			t.Fatalf("effectively empty CIDR list %q was not rejected: prefixes=%v err=%v", empty, prefixes, err)
		}
	}
}

func TestSocketClientIPRejectsMalformedRemoteAddress(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	r.RemoteAddr = "not-a-socket-address"
	if got := socketClientIP(r); got.IsValid() {
		t.Fatalf("socketClientIP(%q) = %s, want the invalid zero Addr", r.RemoteAddr, got)
	}
}

// A zoned link-local proxy address must still match its trusted prefix. netip
// prefixes never contain a zoned address, so the zone is stripped first.
func TestClientIPTrustsZonedProxyPeer(t *testing.T) {
	g := testGateway(t, "http://127.0.0.1:1", 100, 1)
	g.trustProxyCIDRs = []netip.Prefix{netip.MustParsePrefix("fe80::/10")}
	g.trustedIPHeader = "X-Forwarded-For"
	r := httptest.NewRequest(http.MethodGet, "/dns-query?dns=AA", nil)
	r.RemoteAddr = "[fe80::1%eth0]:5555"
	r.Header.Set("X-Forwarded-For", "203.0.113.7")
	if got := g.clientIP(r).String(); got != "203.0.113.7" {
		t.Fatalf("zoned trusted proxy got %q, want the header address", got)
	}
}

func TestEnvStringTrimsValuesAndUsesFallback(t *testing.T) {
	const key = "MOSDNS_TEST_ENV_STRING"
	t.Setenv(key, "  configured-value \t")
	if got := envString(key, "fallback"); got != "configured-value" {
		t.Fatalf("envString trimmed value = %q, want configured-value", got)
	}
	t.Setenv(key, " \t ")
	if got := envString(key, "fallback"); got != "fallback" {
		t.Fatalf("envString blank value = %q, want fallback", got)
	}
}
func TestReadyEndpointCachesResult(t *testing.T) {
	var hits int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(probeResponse(t, r, 0))
	}))
	defer backend.Close()
	g := testGateway(t, backend.URL, 100, 10)
	g.readyCacheTTL = time.Minute
	for i := 0; i < 3; i++ {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("probe %d: got %d", i+1, w.Code)
		}
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("backend probed %d times, want 1 (cached)", got)
	}
}
func TestMetricsCountGatewayGeneratedResponses(t *testing.T) {
	g := testGateway(t, "http://127.0.0.1:1", 100, 1)
	bad := httptest.NewRequest(http.MethodPost, "/dns-query", strings.NewReader(testDNSBody))
	bad.Header.Set("Content-Type", "text/plain")
	g.ServeHTTP(httptest.NewRecorder(), bad)
	if got := g.metrics.responses4xxTotal.Load(); got != 1 {
		t.Fatalf("4xx count=%d, want 1", got)
	}
	dead := postReq(strings.NewReader(testDNSBody))
	w := httptest.NewRecorder()
	g.ServeHTTP(w, dead)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("dead backend: got %d, want %d", w.Code, http.StatusBadGateway)
	}
	if got := g.metrics.responses5xxTotal.Load(); got != 1 {
		t.Fatalf("5xx count=%d, want 1", got)
	}
}
func TestBackendRedirectIsNotFollowed(t *testing.T) {
	var followed int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&followed, 1)
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write([]byte(testDNSBody))
	}))
	defer target.Close()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer backend.Close()
	g := testGateway(t, backend.URL, 100, 10)
	r := postReq(strings.NewReader(testDNSBody))
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("redirecting backend: got %d, want %d", w.Code, http.StatusBadGateway)
	}
	if w.Header().Get("Location") != "" {
		t.Fatalf("Location header relayed to the client: %v", w.Header())
	}
	if atomic.LoadInt32(&followed) != 0 {
		t.Fatal("gateway followed a backend redirect")
	}
	if got := g.metrics.backendErrorTotal.Load(); got != 1 {
		t.Fatalf("backend errors=%d, want 1", got)
	}
}
func TestUpstreamTimeoutMapsTo504(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write([]byte(testDNSBody))
	}))
	defer backend.Close()
	g := testGateway(t, backend.URL, 100, 10)
	g.upstreamTimeout = 50 * time.Millisecond
	r := postReq(strings.NewReader(testDNSBody))
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != http.StatusGatewayTimeout {
		t.Fatalf("got %d, want %d", w.Code, http.StatusGatewayTimeout)
	}
}
func TestClientDisconnectIsNotABackendError(t *testing.T) {
	started := make(chan struct{})
	backendRelease := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
		case <-backendRelease:
		}
	}))
	defer backend.Close()
	g := testGateway(t, backend.URL, 100, 10)
	ctx, cancel := context.WithCancel(context.Background())
	r := postReq(strings.NewReader(testDNSBody)).WithContext(ctx)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		g.ServeHTTP(w, r)
	}()
	<-started
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not return after the client went away")
	}
	close(backendRelease)
	if got := g.metrics.backendErrorTotal.Load(); got != 0 {
		t.Fatalf("client disconnect counted as %d backend errors, want 0", got)
	}
}
func TestQueueCancellationWinsWhenTimerAlsoReady(t *testing.T) {
	g := testGateway(t, "http://127.0.0.1:1", 100, 1)
	g.processingSlots <- struct{}{} // Keep every processing slot occupied.
	g.queueWait = 0                 // Make the queue timer ready immediately.

	for i := 0; i < 64; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // Both the request context and zero-duration timer are ready.
		req := postReq(strings.NewReader(testDNSBody)).WithContext(ctx)
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, req)
		if rec.Body.Len() != 0 {
			t.Fatalf("attempt %d wrote a response after cancellation: body=%q", i, rec.Body.String())
		}
	}
	if got := g.metrics.queueTimeoutTotal.Load(); got != 0 {
		t.Fatalf("queue timeouts = %d, want 0 for canceled requests", got)
	}
	if got := g.metrics.responses5xxTotal.Load(); got != 0 {
		t.Fatalf("canceled queue requests wrote %d 5xx responses, want 0", got)
	}
}

func TestQueueTimeoutReturns503(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
			<-release
		default:
		}
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write([]byte(testDNSBody))
	}))
	defer backend.Close()
	g := testGateway(t, backend.URL, 100, 1)
	g.queueWait = 50 * time.Millisecond
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		r := postReq(strings.NewReader(testDNSBody))
		g.ServeHTTP(httptest.NewRecorder(), r)
	}()
	<-entered
	r := postReq(strings.NewReader(testDNSBody))
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("got %d, want %d", w.Code, http.StatusServiceUnavailable)
	}
	if got := w.Header().Get("Retry-After"); got != "1" {
		t.Errorf("Retry-After=%q, want %q", got, "1")
	}
	if got := g.metrics.queueTimeoutTotal.Load(); got != 1 {
		t.Errorf("queue timeouts=%d, want 1", got)
	}
	close(release)
	<-firstDone
}
func TestWrongMethodAdvertisesAllowedMethods(t *testing.T) {
	g := testGateway(t, "http://127.0.0.1:1", 100, 1)
	for _, tc := range []struct {
		path  string
		allow string
	}{
		{"/healthz", "GET, HEAD"},
		{"/readyz", "GET, HEAD"},
		{"/metrics", "GET, HEAD"},
		{"/dns-query", "GET, POST"},
	} {
		method := http.MethodPost
		if tc.path == "/dns-query" {
			method = http.MethodPut
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest(method, tc.path, nil))
		if w.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s: got %d, want %d", tc.path, w.Code, http.StatusMethodNotAllowed)
		}
		if got := w.Header().Get("Allow"); got != tc.allow {
			t.Fatalf("%s: Allow=%q, want %q", tc.path, got, tc.allow)
		}
	}
}
func TestRateLimitedResponseIsPlainText(t *testing.T) {
	backend := okBackend()
	defer backend.Close()
	g := testGateway(t, backend.URL, 1, 10)
	var w *httptest.ResponseRecorder
	for i := 0; i < 2; i++ {
		r := postReq(strings.NewReader(testDNSBody))
		w = httptest.NewRecorder()
		g.ServeHTTP(w, r)
	}
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("second request: got %d, want %d", w.Code, http.StatusTooManyRequests)
	}
	if got := w.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Fatalf("Content-Type=%q, want text/plain", got)
	}
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("429 without Retry-After")
	}
}
func TestRelayedResponseSetsContentLength(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(make([]byte, 3000))
	}))
	defer backend.Close()
	g := testGateway(t, backend.URL, 100, 10)
	r := postReq(strings.NewReader(testDNSBody))
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d, want %d", w.Code, http.StatusOK)
	}
	if got := w.Header().Get("Content-Length"); got != "3000" {
		t.Fatalf("Content-Length=%q, want 3000", got)
	}
	if w.Body.Len() != 3000 {
		t.Fatalf("body length=%d, want 3000", w.Body.Len())
	}
}
func TestLimiterReadsClockUnderLock(t *testing.T) {
	l := newFixedWindowLimiter(1, time.Minute)
	l.now = func() time.Time {
		if l.mu.TryLock() {
			l.mu.Unlock()
			t.Error("limiter clock was read without holding the mutex")
		}
		return time.Unix(120, 0)
	}
	if l.admit(testAddr("198.51.100.1")) != 0 {
		t.Fatal("first request denied")
	}
}
func TestBackendRequestURL(t *testing.T) {
	for _, tc := range []struct {
		name    string
		backend string
		dns     string
		want    string
	}{
		{"plain without dns", "http://127.0.0.1:8081/dns-query", "", "http://127.0.0.1:8081/dns-query"},
		{"plain with dns", "http://127.0.0.1:8081/dns-query", "AAAA", "http://127.0.0.1:8081/dns-query?dns=AAAA"},
		{"existing query is kept", "http://127.0.0.1:8081/dns-query?static=yes", "AAAA", "http://127.0.0.1:8081/dns-query?dns=AAAA&static=yes"},
		{"existing dns is replaced", "http://127.0.0.1:8081/dns-query?dns=old&static=yes", "AAAA", "http://127.0.0.1:8081/dns-query?dns=AAAA&static=yes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newTestGateway(t, gatewayOptions{BackendURL: tc.backend})
			if got := g.backendRequestURL(tc.dns); got != tc.want {
				t.Fatalf("backendRequestURL(%q)=%q want %q", tc.dns, got, tc.want)
			}
		})
	}
	for _, bad := range []string{
		"",
		"127.0.0.1:8081",
		"ftp://127.0.0.1/dns-query",
		"http:///dns-query",
		"http://user:pass@127.0.0.1:8081/dns-query",
		"http://127.0.0.1:8081/dns-query#fragment",
		"http://127.0.0.1:8081/dns-query#",
		"http://127.0.0.1:0/dns-query",
		"http://127.0.0.1:/dns-query",
		"http://127.0.0.1:65536/dns-query",
		"http://127.0.0.1:8081/dns query",
		"http://127.0.0.1:8081/dns-query?token=%ZZ",
		"http://127.0.0.1:8081/dns%ZZ-query",
		"http://127.0.0.1%ZZ:8081/dns-query",
		"http://127.0.0.1:8081/dns-query?token=a;b",
		"http://127.0.0.1:8081/dns\u00a0query",
		"http://127.0.0.1:8081/dns\u0090query",
	} {
		if _, err := newGateway(gatewayOptions{BackendURL: bad}); err == nil {
			t.Errorf("newGateway accepted invalid backend %q", bad)
		}
	}
}

func TestBackendURLSchemeIsCaseInsensitive(t *testing.T) {
	g, err := newGateway(gatewayOptions{BackendURL: "HTTP://127.0.0.1:8081/dns-query"})
	if err != nil {
		t.Fatalf("newGateway rejected a case-insensitive HTTP scheme: %v", err)
	}
	if got := g.backendBase.Scheme; got != "http" {
		t.Fatalf("normalized scheme = %q, want http", got)
	}
	if got := g.backendPlain; got != "http://127.0.0.1:8081/dns-query" {
		t.Fatalf("normalized backend URL = %q", got)
	}
}

func TestBackendURLErrorsDoNotLeakCredentials(t *testing.T) {
	for _, raw := range []string{
		"http://user:secret-password@example.test/dns-query?token=query-secret",
		"http://127.0.0.1:8081/dns-query?token=query-secret#fragment-secret",
	} {
		_, err := newGateway(gatewayOptions{BackendURL: raw})
		if err == nil {
			t.Fatalf("newGateway accepted invalid backend URL %q", raw)
		}
		for _, secret := range []string{"secret-password", "query-secret", "fragment-secret"} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("backend validation error leaked %q: %v", secret, err)
			}
		}
	}
}

func TestEnvInt(t *testing.T) {
	const key = "MOSDNS_TEST_ENV_INT"
	tests := []struct {
		name     string
		value    string
		fallback int
		want     int
	}{
		{name: "empty uses default", value: "", fallback: 23, want: 23},
		{name: "positive integer with whitespace", value: " 42 ", fallback: 23, want: 42},
		{name: "zero uses default", value: "0", fallback: 23, want: 23},
		{name: "negative uses default", value: "-1", fallback: 23, want: 23},
		{name: "malformed uses default", value: "not-an-integer", fallback: 23, want: 23},
		{name: "overflow uses default", value: "99999999999999999999999999999999999", fallback: 23, want: 23},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(key, tc.value)
			if got := envInt(key, tc.fallback); got != tc.want {
				t.Fatalf("envInt(%q, %d) = %d, want %d", tc.value, tc.fallback, got, tc.want)
			}
		})
	}
}

func TestEnvDuration(t *testing.T) {
	const key = "MOSDNS_TEST_ENV_DURATION"
	tests := []struct {
		name     string
		value    string
		fallback time.Duration
		want     time.Duration
	}{
		{name: "empty uses default", value: "", fallback: 7 * time.Second, want: 7 * time.Second},
		{name: "positive duration with whitespace", value: " 250ms ", fallback: time.Second, want: 250 * time.Millisecond},
		{name: "zero uses default", value: "0", fallback: 7 * time.Second, want: 7 * time.Second},
		{name: "negative uses default", value: "-1s", fallback: 7 * time.Second, want: 7 * time.Second},
		{name: "malformed uses default", value: "not-a-duration", fallback: 7 * time.Second, want: 7 * time.Second},
		{name: "overflow uses default", value: "999999999999999999999h", fallback: 7 * time.Second, want: 7 * time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(key, tc.value)
			if got := envDuration(key, tc.fallback); got != tc.want {
				t.Fatalf("envDuration(%q, %s) = %s, want %s", tc.value, tc.fallback, got, tc.want)
			}
		})
	}
}

func TestBackendURLFromEnvPreservesInvalidWhitespace(t *testing.T) {
	t.Setenv("MOSDNS_DOH_URL", "  http://127.0.0.1:8081/dns-query  ")
	got := backendURLFromEnv()
	if got != "  http://127.0.0.1:8081/dns-query  " {
		t.Fatalf("backendURLFromEnv trimmed malformed input: %q", got)
	}
	if _, err := newGateway(gatewayOptions{BackendURL: got}); err == nil {
		t.Fatal("newGateway accepted whitespace from MOSDNS_DOH_URL")
	}
	t.Setenv("MOSDNS_DOH_URL", "")
	if got := backendURLFromEnv(); got != defaultBackend {
		t.Fatalf("empty environment value = %q, want default %q", got, defaultBackend)
	}
}

// blockingWriter simulates a client that is not reading: the first body Write
// blocks until release is closed.
type blockingWriter struct {
	h       http.Header
	inWrite chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingWriter) Header() http.Header { return b.h }
func (b *blockingWriter) WriteHeader(int)     {}
func (b *blockingWriter) Write(p []byte) (int, error) {
	b.once.Do(func() { close(b.inWrite) })
	<-b.release
	return len(p), nil
}
func TestSlowReadingClientDoesNotHoldProcessingSlot(t *testing.T) {
	backend := okBackend()
	defer backend.Close()
	g := testGateway(t, backend.URL, 100, 1)
	bw := &blockingWriter{h: make(http.Header), inWrite: make(chan struct{}), release: make(chan struct{})}
	slowDone := make(chan struct{})
	go func() {
		defer close(slowDone)
		r := postReq(strings.NewReader(testDNSBody))
		g.ServeHTTP(bw, r)
	}()
	select {
	case <-bw.inWrite:
	case <-time.After(2 * time.Second):
		t.Fatal("slow client's response was never written")
	}
	r := postReq(strings.NewReader(testDNSBody))
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("request behind a slow-reading client got %d, want %d", w.Code, http.StatusOK)
	}
	close(bw.release)
	<-slowDone
	if got := len(g.processingSlots); got != 0 {
		t.Fatalf("processing slots held after completion=%d, want 0", got)
	}
}

func TestGETInvalidParameterRejected(t *testing.T) {
	g := testGateway(t, "http://127.0.0.1:1", 100, 10)
	valid := base64.RawURLEncoding.EncodeToString([]byte(testDNSBody))
	for _, q := range []string{
		"dns=not-base64!", "dns=AQ%3D%3D", "dns=", "other=1",
		"dns=" + valid + "&dns=" + valid,
		"dns=" + valid + "&dns=",
		"dns=&dns=" + valid,
		"dns=%ZZ",
		"dns=" + valid + "&dns=%ZZ",
		"dns=" + valid + "&other=%ZZ",
	} {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/dns-query?"+q, nil))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want %d", q, w.Code, http.StatusBadRequest)
		}
	}
}
func TestReadyEndpointRejectsUnusableAnswers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(t *testing.T, r *http.Request) []byte
	}{
		// NXDOMAIN means the local readiness rule is missing and the probe
		// leaked to the public upstreams.
		{"nxdomain", func(t *testing.T, r *http.Request) []byte { return probeResponse(t, r, 3) }},
		{"servfail", func(t *testing.T, r *http.Request) []byte { return probeResponse(t, r, 2) }},
		{"non-query opcode", func(t *testing.T, r *http.Request) []byte {
			resp := probeResponse(t, r, 0)
			resp[2] |= 0x08 // A response to a QUERY must echo opcode zero.
			return resp
		}},
		{"truncated response flag", func(t *testing.T, r *http.Request) []byte {
			resp := probeResponse(t, r, 0)
			resp[2] |= 0x02 // DNS TC bit: the response is not complete.
			return resp
		}},
		{"reserved Z flag", func(t *testing.T, r *http.Request) []byte {
			resp := probeResponse(t, r, 0)
			resp[3] |= 0x40 // The reserved DNS header Z bit must be zero.
			return resp
		}},
		{"bare header without question", func(t *testing.T, r *http.Request) []byte {
			resp := probeResponse(t, r, 0)
			if len(resp) >= 12 {
				resp = resp[:12]
			}
			return resp
		}},
		{"mismatched id", func(t *testing.T, r *http.Request) []byte {
			resp := probeResponse(t, r, 0)
			if len(resp) >= 2 {
				resp[0], resp[1] = 0xff, 0xff
			}
			return resp
		}},
		{"noerror without answer", func(t *testing.T, r *http.Request) []byte {
			resp := probeResponse(t, r, 0)
			resp[7] = 0
			return resp
		}},
		{"answer count without an answer record", func(t *testing.T, r *http.Request) []byte {
			query, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
			if err != nil {
				t.Error(err)
				return nil
			}
			return probeResponse(t, r, 0)[:len(query)]
		}},
		{"answer count includes a missing second record", func(t *testing.T, r *http.Request) []byte {
			resp := probeResponse(t, r, 0)
			resp[7] = 2 // ANCOUNT says two records, but only one is present.
			return resp
		}},
		{"unexpected authority section", func(t *testing.T, r *http.Request) []byte {
			resp := probeResponse(t, r, 0)
			resp[9] = 1 // NSCOUNT must be zero for this local probe.
			return resp
		}},
		{"unexpected additional section", func(t *testing.T, r *http.Request) []byte {
			resp := probeResponse(t, r, 0)
			resp[11] = 1 // ARCOUNT must be zero for this local probe.
			return resp
		}},
		{"trailing bytes after answer", func(t *testing.T, r *http.Request) []byte {
			return append(probeResponse(t, r, 0), 0)
		}},
		{"single label containing dotted probe text", func(t *testing.T, r *http.Request) []byte {
			resp := probeResponse(t, r, 0)
			query, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
			if err != nil {
				t.Error(err)
				return nil
			}
			answerStart := 12 + len(query[12:])
			name := []byte(readinessProbeName)
			// The owner name is one valid DNS label whose bytes happen to
			// contain dots; it is not the three-label readiness name.
			bad := make([]byte, 0, len(resp)+len(name))
			bad = append(bad, resp[:answerStart]...)
			bad = append(bad, byte(len(name)))
			bad = append(bad, name...)
			bad = append(bad, 0)
			bad = append(bad, resp[answerStart+2:]...)
			return bad
		}},
		{"wrong local A answer", func(t *testing.T, r *http.Request) []byte {
			resp := probeResponse(t, r, 0)
			resp[len(resp)-1] = 2
			return resp
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/dns-message")
				_, _ = w.Write(tc.build(t, r))
			}))
			defer backend.Close()
			g := testGateway(t, backend.URL, 100, 10)
			w := httptest.NewRecorder()
			g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			if w.Code != http.StatusServiceUnavailable {
				t.Fatalf("got %d, want %d", w.Code, http.StatusServiceUnavailable)
			}
		})
	}
}
func TestReadinessOwnerNameUsesASCIIOnlyCaseFold(t *testing.T) {
	originalLabels := readinessProbeLabels
	readinessProbeLabels = []string{"ready", "dns", "test"}
	defer func() { readinessProbeLabels = originalLabels }()

	query, wantID := buildReadinessDNSQuery(0x1234)
	question := query[12:]
	msg := make([]byte, 12)
	msg[0], msg[1] = byte(wantID>>8), byte(wantID)
	msg[2], msg[3] = 0x81, 0x80 // QR + standard QUERY response + NOERROR
	msg[5], msg[7] = 1, 1       // one question and one answer
	msg = append(msg, question...)
	for _, label := range []string{"ready", "dns", "teſt"} {
		labelBytes := []byte(label)
		msg = append(msg, byte(len(labelBytes)))
		msg = append(msg, labelBytes...)
	}
	msg = append(msg, 0, 0, 1, 0, 1, 0, 0, 0, 0, 0, 4, 127, 0, 0, 1)

	if isUsableDNSProbeResponse(msg, wantID, question) {
		t.Fatal("readiness accepted the Unicode long-s lookalike for ASCII label 'test'")
	}
}

func TestReadinessQueryAsksForTheLocalName(t *testing.T) {
	q, id := buildReadinessDNSQuery(0x1234)
	if id != 0x1234 || q[0] != 0x12 || q[1] != 0x34 {
		t.Fatalf("DNS transaction ID is not network byte order: %x", q[:2])
	}
	var labels []string
	for i := 12; q[i] != 0; i += int(q[i]) + 1 {
		labels = append(labels, string(q[i+1:i+1+int(q[i])]))
	}
	if got := strings.Join(labels, "."); got != readinessProbeName {
		t.Fatalf("probe asks for %q, want %q", got, readinessProbeName)
	}
}
func TestConcurrentReadyzShareOneProbe(t *testing.T) {
	var hits atomic.Int32
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		<-release
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(probeResponse(t, r, 0))
	}))
	defer backend.Close()
	g := testGateway(t, backend.URL, 100, 10)
	g.readyCacheTTL = time.Minute
	const n = 8
	codes := make(chan int, n)
	for i := 0; i < n; i++ {
		go func() {
			w := httptest.NewRecorder()
			g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			codes <- w.Code
		}()
	}
	time.Sleep(100 * time.Millisecond)
	close(release)
	for i := 0; i < n; i++ {
		if c := <-codes; c != http.StatusOK {
			t.Fatalf("readyz got %d", c)
		}
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("backend probed %d times, want 1 shared probe", got)
	}
}
func TestConcurrentReadyzShareOneProbeWithCacheDisabled(t *testing.T) {
	var hits atomic.Int32
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		<-release
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(probeResponse(t, r, 0))
	}))
	defer backend.Close()
	g := testGateway(t, backend.URL, 100, 10)
	g.readyCacheTTL = 0
	const n = 8
	codes := make(chan int, n)
	for i := 0; i < n; i++ {
		go func() {
			w := httptest.NewRecorder()
			g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			codes <- w.Code
		}()
	}
	deadline := time.Now().Add(2 * time.Second)
	for hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := hits.Load(); got != 1 {
		close(release)
		t.Fatalf("initial shared probe count = %d, want 1", got)
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	for i := 0; i < n; i++ {
		if c := <-codes; c != http.StatusOK {
			t.Fatalf("readyz got %d, want %d", c, http.StatusOK)
		}
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("backend probed %d times with cache disabled, want one shared probe", got)
	}
}

func TestLimiterDropsOversizedMapAtRollover(t *testing.T) {
	l := newFixedWindowLimiter(1, time.Minute)
	l.now = func() time.Time { return time.Unix(120, 0) }
	for i := 0; i <= limiterShrinkThreshold; i++ {
		l.admit(netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)}))
	}
	before := l.counts
	l.now = func() time.Time { return time.Unix(180, 0) }
	l.admit(testAddr("203.0.113.1"))
	if len(l.counts) != 1 {
		t.Fatalf("counts after rollover=%d, want 1", len(l.counts))
	}
	probe := testAddr("203.0.113.2")
	before[probe] = 1
	if _, shared := l.counts[probe]; shared {
		t.Fatal("limiter kept the oversized map after a spike")
	}
}
func TestBackendNosniffHeaderIsNotDuplicated(t *testing.T) {
	src := http.Header{"X-Content-Type-Options": {"nosniff"}, "Cache-Control": {"max-age=30"}}
	dst := http.Header{"X-Content-Type-Options": {"nosniff"}}
	copyResponseHeaders(dst, src)
	if got := dst.Values("X-Content-Type-Options"); len(got) != 1 {
		t.Fatalf("X-Content-Type-Options=%v, want one value", got)
	}
	if dst.Get("Cache-Control") != "max-age=30" {
		t.Fatal("Cache-Control from MosDNS not relayed")
	}
}
func TestIPv4MappedClientIsUnmapped(t *testing.T) {
	g := testGateway(t, "http://127.0.0.1:1", 100, 1)
	r := httptest.NewRequest(http.MethodGet, "/dns-query", nil)
	r.Header.Set("X-Forwarded-For", "::ffff:198.51.100.9")
	got := g.clientIP(r)
	if got.String() != "198.51.100.9" || rateLimitKey(got) != testAddr("198.51.100.9") {
		t.Fatalf("got %s / %s", got, rateLimitKey(got))
	}
}

// dnsQueryParam must agree with url.ParseQuery for every query shape the GET
// handler can receive: it accepts a query exactly when url.ParseQuery yields
// one dns value, and returns that value. The direct fast path, multiple pairs,
// escapes and the error cases that must keep returning 400 are all covered.
func TestDNSQueryParamMatchesParseQuery(t *testing.T) {
	for _, raw := range []string{
		"", "dns", "dns=", "dns=AAAA", "dns=a=b", "dns=a%20b", "dns=a+b",
		"dns=a;b", "dns=a&dns=b", "dns=a&x=1", "x=1&dns=a", "dns=a&", "dns=%ZZ", "dns=AA;",
	} {
		values, parseErr := url.ParseQuery(raw)
		wantOK := parseErr == nil && len(values["dns"]) == 1
		got, ok := dnsQueryParam(raw)
		if ok != wantOK {
			t.Errorf("%q: ok=%v, want %v", raw, ok, wantOK)
			continue
		}
		if ok && got != values["dns"][0] {
			t.Errorf("%q: value=%q, want %q", raw, got, values["dns"][0])
		}
	}
}

// A failed readiness probe is cached for at most readyFailCacheTTL (1 s), even
// when the success TTL is longer, so a recovering backend is seen within a second.
func TestReadyFailureVerdictExpiresAfterOneSecond(t *testing.T) {
	var hits atomic.Int32
	var healthy atomic.Bool
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if !healthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(probeResponse(t, r, 0))
	}))
	defer backend.Close()
	g := testGateway(t, backend.URL, 100, 10)
	g.readyCacheTTL = time.Minute
	probe := func() int {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		return w.Code
	}
	if got := probe(); got != http.StatusServiceUnavailable {
		t.Fatalf("unhealthy backend: got %d, want %d", got, http.StatusServiceUnavailable)
	}
	healthy.Store(true)
	if got := probe(); got != http.StatusServiceUnavailable {
		t.Fatalf("failure not cached within 1 s: got %d, want cached %d", got, http.StatusServiceUnavailable)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("backend probed %d times while the failure was cached, want 1", got)
	}
	// Age the failed verdict past its 1 s TTL instead of sleeping.
	g.readyMu.Lock()
	g.readyAt = time.Now().Add(-2 * time.Second)
	g.readyMu.Unlock()
	if got := probe(); got != http.StatusOK {
		t.Fatalf("recovered backend not seen after the failure TTL: got %d, want %d", got, http.StatusOK)
	}
}

// probeMessage builds a DNS response that echoes question and carries one answer
// with the given owner bytes, type, class and rdata.
func probeMessage(id uint16, question, owner []byte, typ, class uint16, rdata []byte) []byte {
	msg := []byte{byte(id >> 8), byte(id), 0x81, 0x80, 0, 1, 0, 1, 0, 0, 0, 0}
	msg = append(msg, question...)
	msg = append(msg, owner...)
	msg = append(msg, byte(typ>>8), byte(typ), byte(class>>8), byte(class), 0, 0, 0, 0)
	msg = append(msg, byte(len(rdata)>>8), byte(len(rdata)))
	return append(msg, rdata...)
}

// The readiness answer must be exactly the local A record: wrong type, class,
// echoed question, owner name or a malformed owner name must all be rejected.
func TestReadinessAnswerMustBeExactlyTheLocalARecord(t *testing.T) {
	query, id := buildReadinessDNSQuery(0x1234)
	question := query[12:]
	pointerToQuestion := []byte{0xc0, 0x0c}
	loopback := []byte{127, 0, 0, 1}
	if !isUsableDNSProbeResponse(probeMessage(id, question, pointerToQuestion, 1, 1, loopback), id, question) {
		t.Fatal("well-formed local A answer rejected")
	}
	otherQuestion := append([]byte(nil), question...)
	otherQuestion[1] = 'R' // first label "ready" with a changed letter: not what was asked
	truncatedOwner := probeMessage(id, question, nil, 1, 1, loopback)[:12+len(question)]
	truncatedOwner = append(truncatedOwner, 0xc0) // compression pointer cut off at message end
	for _, tc := range []struct {
		name string
		msg  []byte
	}{
		{"AAAA type", probeMessage(id, question, pointerToQuestion, 28, 1, loopback)},
		{"CH class", probeMessage(id, question, pointerToQuestion, 1, 3, loopback)},
		{"question not echoed", probeMessage(id, otherQuestion, pointerToQuestion, 1, 1, loopback)},
		{"owner label longer than the message", probeMessage(id, question, []byte{0x3f, 'r'}, 1, 1, loopback)},
		{"owner pointer points forward", probeMessage(id, question, []byte{0xc0, 0x32}, 1, 1, loopback)},
		{"reserved owner label type 0x40", probeMessage(id, question, []byte{0x40, 0x00}, 1, 1, loopback)},
		{"owner pointer truncated at message end", truncatedOwner},
	} {
		if isUsableDNSProbeResponse(tc.msg, id, question) {
			t.Errorf("%s: accepted as the readiness answer", tc.name)
		}
	}
}

// Base64URL text of length 4n+1 cannot encode any byte sequence, so it is never
// a valid DoH GET parameter.
func TestDoHGETParameterRejectsImpossibleLength(t *testing.T) {
	for _, n := range []int{5, 13, 17, 21} {
		if isValidDoHGetParameter(strings.Repeat("A", n)) {
			t.Errorf("length %d (4n+1) accepted as a DoH GET parameter", n)
		}
	}
}

// Retry-After is the whole seconds left in the window and is never 0, including
// at window boundaries and for clocks before the Unix epoch.
func TestSecondsToWindowEndBoundaries(t *testing.T) {
	const window = int64(time.Minute)
	for _, tc := range []struct {
		name string
		now  int64
		want int
	}{
		{"window start", 0, 60},
		{"one nanosecond before the window ends", window - 1, 1},
		{"exact second inside the window", 30 * int64(time.Second), 30},
		{"negative clock, one nanosecond before a window start", -1, 1},
		{"negative clock at a window start", -window, 60},
	} {
		if got := secondsToWindowEnd(tc.now, window); got != tc.want {
			t.Errorf("%s: secondsToWindowEnd(%d) = %d, want %d", tc.name, tc.now, got, tc.want)
		}
	}
}
