package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
)

const (
	// maxDNSMessageBytes bounds both DoH requests and MosDNS answers.
	maxDNSMessageBytes       = 4096
	minDNSMessageBytes       = 12
	maxConsecutiveEmptyReads = 100
	maxHeaderBytes           = 8 * 1024
	defaultListen            = ":8080"
	defaultBackend           = "http://127.0.0.1:8081/dns-query"
	defaultRateLimit         = 100
	defaultRateWindow        = 60 * time.Second
	defaultRateLimitClients  = 65536
	defaultConcurrency       = 8
	defaultMaxActiveRequests = 16
	defaultUpstreamTO        = 2500 * time.Millisecond
	defaultReadyProbeTimeout = 1 * time.Second
	defaultReadyCacheTTL     = 5 * time.Second
	readyFailCacheTTL        = 1 * time.Second
	defaultReadHeaderTimeout = 5 * time.Second
	defaultQueueWait         = 100 * time.Millisecond
	defaultReadTimeout       = 5 * time.Second
	// defaultBodyReadTimeout bounds reading one POST body (at most 4 KiB) while
	// the request holds an active slot, so slow uploads cannot pin the slots.
	defaultBodyReadTimeout = 2 * time.Second
	defaultWriteTimeout    = 8 * time.Second
	defaultIdleTimeout     = 20 * time.Second
	// The default POST budget is 2 s body read + 100 ms queue + 2.5 s
	// upstream. Five seconds covers that 4.6 s path with a small margin and
	// stays inside entrypoint.sh's 6 s gateway grace period.
	defaultShutdownTimeout = 5 * time.Second
	// limiterShrinkThreshold: above this many keys the limiter map is
	// reallocated at window rollover, because a cleared Go map keeps its memory.
	limiterShrinkThreshold = 4096
	// mosdnsServerTimeout mirrors servers[0].timeout in mosdns.yaml
	// (check-config.sh verifies that both agree). UPSTREAM_TIMEOUT must stay
	// above it so slow lookups end in a SERVFAIL answer, not a gateway 504.
	mosdnsServerTimeout = 2 * time.Second
	// readinessProbeName is answered locally by the "readiness" arbitrary
	// plugin in mosdns.yaml (check-config.sh verifies that both agree), so the
	// probe checks MosDNS itself and never depends on the public upstreams.
	readinessProbeName = "ready.doh-gateway.invalid"
)

// maxIntValue is math.MaxInt as int64, a compile-time constant. It clamps
// Retry-After on platforms where int is 32 bits (linux/arm/v7) when a valid,
// very long RATE_WINDOW exceeds the largest representable int.
const maxIntValue = int64(math.MaxInt)

var readinessProbeLabels = strings.Split(readinessProbeName, ".")

var version = "dev"
var dnsMessageBufferPool = sync.Pool{
	New: func() any {
		b := make([]byte, maxDNSMessageBytes+1)
		return &b
	},
}

// base64URLCharValue stores each Base64URL alphabet index plus one, leaving
// zero as the invalid-character sentinel. The values also let GET validation
// reject non-zero unused trailing bits without decoding or allocating.
var base64URLCharValue = func() [256]uint8 {
	var table [256]uint8
	for c := 'A'; c <= 'Z'; c++ {
		table[c] = uint8(c-'A') + 1
	}
	for c := 'a'; c <= 'z'; c++ {
		table[c] = uint8(c-'a') + 27
	}
	for c := '0'; c <= '9'; c++ {
		table[c] = uint8(c-'0') + 53
	}
	table['-'] = 63
	table['_'] = 64
	return table
}()

// fixedWindowLimiter expects limit >= 1, window > 0 and maxKeys >= 1; the
// gateway constructor applies the defaults.
type fixedWindowLimiter struct {
	mu       sync.Mutex
	limit    int
	window   time.Duration
	maxKeys  int
	windowID int64
	counts   map[netip.Addr]int
	now      func() time.Time
}

func newFixedWindowLimiterWithMaxKeys(limit int, window time.Duration, maxKeys int) *fixedWindowLimiter {
	return &fixedWindowLimiter{
		limit:   limit,
		window:  window,
		maxKeys: maxKeys,
		counts:  make(map[netip.Addr]int),
		now:     time.Now,
	}
}

// admit counts one request for key and returns 0 if it is allowed, or else
// the seconds until the current window ends (for Retry-After). The decision
// and the Retry-After value come from the same clock reading, under the lock.
func (l *fixedWindowLimiter) admit(key netip.Addr) (retryAfter int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	nowNanos := l.now().UnixNano()
	windowNanos := l.window.Nanoseconds()
	windowID := nowNanos / windowNanos
	if windowID != l.windowID {
		l.windowID = windowID
		if len(l.counts) > limiterShrinkThreshold {
			l.counts = make(map[netip.Addr]int)
		} else {
			clear(l.counts)
		}
	}
	count, exists := l.counts[key]
	if (!exists && len(l.counts) >= l.maxKeys) || count >= l.limit {
		return secondsToWindowEnd(nowNanos, windowNanos)
	}
	l.counts[key] = count + 1
	return 0
}

// secondsToWindowEnd rounds the time left in the current window up to whole
// seconds. After the adjustment above, remaining is always in [1, windowNanos],
// so the result is at least 1 and Retry-After is never 0.
func secondsToWindowEnd(nowNanos, windowNanos int64) int {
	elapsed := nowNanos % windowNanos
	if elapsed < 0 {
		elapsed += windowNanos
	}
	remaining := windowNanos - elapsed
	seconds := remaining / int64(time.Second)
	if remaining%int64(time.Second) != 0 {
		seconds++
	}
	if seconds > maxIntValue {
		return int(maxIntValue)
	}
	return int(seconds)
}

type gatewayMetrics struct {
	requestsTotal         atomic.Uint64
	rateLimitedTotal      atomic.Uint64
	activeRejectedTotal   atomic.Uint64
	queueTimeoutTotal     atomic.Uint64
	backendErrorTotal     atomic.Uint64
	responses2xxTotal     atomic.Uint64
	responses4xxTotal     atomic.Uint64
	responses5xxTotal     atomic.Uint64
	readyPassTotal        atomic.Uint64
	readyFailTotal        atomic.Uint64
	queueWaitSamples      atomic.Uint64
	queueWaitNanos        atomic.Uint64
	backendLatencySamples atomic.Uint64
	backendLatencyNanos   atomic.Uint64
}

// gatewayOptions configures newGateway. Zero values select the defaults,
// except ReadyCacheTTL, where zero disables the readiness cache.
type gatewayOptions struct {
	BackendURL           string
	Client               *http.Client
	RateLimit            int
	RateWindow           time.Duration
	RateLimitClients     int
	MaxActive            int
	Processing           int
	QueueWait            time.Duration
	UpstreamTimeout      time.Duration
	TrustedIPHeader      string
	TrustedProxyPrefixes []netip.Prefix
	ReadyCacheTTL        time.Duration
}

// readyProbe is the shared in-flight readiness probe. ok is only a verdict
// when valid is true; an aborted probe (its caller went away) says nothing
// about backend health. Fields are written by the probe owner before done is
// closed and read by waiters after <-done.
type readyProbe struct {
	done  chan struct{}
	ok    bool
	valid bool
}

type gateway struct {
	client          *http.Client
	readyClient     *http.Client
	limiter         *fixedWindowLimiter
	activeSlots     chan struct{}
	processingSlots chan struct{}
	queueWait       time.Duration
	upstreamTimeout time.Duration
	bodyReadTimeout time.Duration
	trustedIPHeader string
	// trustProxyCIDRs restricts which socket peers the trustedIPHeader
	// may come from; empty means every peer is trusted.
	trustProxyCIDRs []netip.Prefix
	metrics         gatewayMetrics
	probeSeq        atomic.Uint64
	backendBase     *url.URL
	backendPlain    string
	backendSimple   bool
	readyCacheTTL   time.Duration
	readyMu         sync.Mutex
	readyAt         time.Time
	readyOK         bool
	readyInflight   *readyProbe
}

func orInt(v, def int) int {
	if v < 1 {
		return def
	}
	return v
}

func orDuration(v, def time.Duration) time.Duration {
	if v <= 0 {
		return def
	}
	return v
}

// newGateway validates the backend URL once and applies every default, so
// the request path needs no lazy parsing or defensive fallbacks.
func newGateway(o gatewayOptions) (*gateway, error) {
	if strings.IndexFunc(o.BackendURL, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}) >= 0 {
		return nil, errors.New("invalid backend URL: whitespace or control characters are not supported")
	}
	u, err := url.Parse(o.BackendURL)
	if err != nil || u.Hostname() == "" {
		return nil, errors.New("invalid backend URL: want an absolute http(s) URL with a hostname")
	}
	// url.Parse lowercases the scheme, so HTTP:// and http:// are treated alike
	// here and in check-config.sh.
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, errors.New("invalid backend URL: want an absolute http(s) URL with a hostname")
	}
	if u.User != nil {
		return nil, errors.New("invalid backend URL: user-info is not supported")
	}
	if _, err := url.ParseQuery(u.RawQuery); err != nil {
		return nil, errors.New("invalid backend URL: malformed query string")
	}
	if strings.HasSuffix(u.Host, ":") {
		return nil, errors.New("invalid backend URL: port must not be empty")
	}
	if u.Fragment != "" || strings.Contains(o.BackendURL, "#") {
		return nil, errors.New("invalid backend URL: fragments are not supported")
	}
	if port := u.Port(); port != "" {
		portNumber, err := strconv.Atoi(port)
		if err != nil || portNumber < 1 || portNumber > 65535 {
			return nil, errors.New("invalid backend URL: port must be between 1 and 65535")
		}
	}
	processing := orInt(o.Processing, defaultConcurrency)
	g := &gateway{
		client:          o.Client,
		readyClient:     newHTTPClient(1),
		limiter:         newFixedWindowLimiterWithMaxKeys(orInt(o.RateLimit, defaultRateLimit), orDuration(o.RateWindow, defaultRateWindow), orInt(o.RateLimitClients, defaultRateLimitClients)),
		activeSlots:     make(chan struct{}, orInt(o.MaxActive, defaultMaxActiveRequests)),
		processingSlots: make(chan struct{}, processing),
		queueWait:       orDuration(o.QueueWait, defaultQueueWait),
		upstreamTimeout: orDuration(o.UpstreamTimeout, defaultUpstreamTO),
		bodyReadTimeout: defaultBodyReadTimeout,
		trustedIPHeader: o.TrustedIPHeader,
		trustProxyCIDRs: o.TrustedProxyPrefixes,
		backendBase:     u,
		backendPlain:    u.String(),
		backendSimple:   u.RawQuery == "" && !u.ForceQuery,
		readyCacheTTL:   o.ReadyCacheTTL,
	}
	if g.client == nil {
		g.client = newHTTPClient(processing)
	}
	return g, nil
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status != 0 {
		// The first status wins. Forwarding duplicates would make net/http
		// log "superfluous response.WriteHeader" for every relayed upstream
		// error response (headers copied, then the gateway's own status).
		return
	}
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the connection (read deadlines).
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (g *gateway) countStatus(status int) {
	switch {
	case status >= 200 && status < 300:
		g.metrics.responses2xxTotal.Add(1)
	case status >= 400 && status < 500:
		g.metrics.responses4xxTotal.Add(1)
	case status >= 500 && status < 600:
		g.metrics.responses5xxTotal.Add(1)
	}
}

// ready returns the (cached) readiness result. Concurrent callers share one
// in-flight probe; a waiter whose own client goes away stops waiting. A probe
// aborted by its caller's cancellation is not cached, and the waiters retry.
func (g *gateway) ready(ctx context.Context) bool {
	for {
		if ctx.Err() != nil {
			return false
		}
		g.readyMu.Lock()
		if g.readyCacheTTL > 0 && !g.readyAt.IsZero() {
			ttl := g.readyCacheTTL
			if !g.readyOK && ttl > readyFailCacheTTL {
				ttl = readyFailCacheTTL
			}
			if time.Since(g.readyAt) < ttl {
				ok := g.readyOK
				g.readyMu.Unlock()
				return ok
			}
		}
		if g.readyInflight == nil {
			probe := &readyProbe{done: make(chan struct{})}
			g.readyInflight = probe
			g.readyMu.Unlock()
			ok := g.backendReady(ctx)
			if ctx.Err() != nil {
				// A successful backend read must not turn a disconnected
				// caller's request into a response that should still be written.
				ok = false
			}
			g.readyMu.Lock()
			probe.valid = ctx.Err() == nil
			probe.ok = ok
			if probe.valid {
				// Count only completed probes. In particular, a successful backend
				// read whose owner has disconnected is not a readiness verdict.
				if ok {
					g.metrics.readyPassTotal.Add(1)
				} else {
					g.metrics.readyFailTotal.Add(1)
				}
				g.readyAt = time.Now()
				g.readyOK = ok
			}
			g.readyInflight = nil
			close(probe.done)
			g.readyMu.Unlock()
			return ok
		}
		probe := g.readyInflight
		g.readyMu.Unlock()
		select {
		case <-probe.done:
			if ctx.Err() != nil {
				return false
			}
			if probe.valid {
				// Share the verdict even when the cache is disabled.
				return probe.ok
			}
			// The probe was aborted by its own caller; probe again.
		case <-ctx.Done():
			return false
		}
	}
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rec := &statusRecorder{ResponseWriter: w}
	w = rec
	w.Header().Set("X-Content-Type-Options", "nosniff")
	defer func() { g.countStatus(rec.status) }()
	switch r.URL.Path {
	case "/healthz":
		if !allowGetHead(w, r) {
			return
		}
		writeText(w, http.StatusOK, "ok\n")
	case "/readyz":
		if !allowGetHead(w, r) {
			return
		}
		ready := g.ready(r.Context())
		if r.Context().Err() != nil {
			// The client is gone: nobody to answer, nothing to count.
			return
		}
		if !ready {
			writeText(w, http.StatusServiceUnavailable, "not ready\n")
			return
		}
		writeText(w, http.StatusOK, "ok\n")
	case "/metrics":
		if !allowGetHead(w, r) {
			return
		}
		g.serveMetrics(w)
	case "/dns-query":
		g.serveDNS(w, r)
	default:
		// The route will not consume an optional request body. Close an HTTP/1
		// connection rather than making net/http drain an untrusted body just
		// to preserve keep-alive.
		closeConnectionIfRequestBodyIsUnread(w, r)
		// Plain text like every other gateway-generated error; http.NotFound
		// would emit Go's HTML error page despite the nosniff header.
		writeText(w, http.StatusNotFound, "not found\n")
	}
}

func (g *gateway) serveDNS(w http.ResponseWriter, r *http.Request) {
	g.metrics.requestsTotal.Add(1)
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		closeConnectionIfRequestBodyIsUnread(w, r)
		methodNotAllowed(w, "GET, POST")
		return
	}
	// GET bodies are not part of DoH's GET representation and are never
	// forwarded or consumed by this handler.
	if r.Method == http.MethodGet {
		closeConnectionIfRequestBodyIsUnread(w, r)
	}
	if retryAfter := g.limiter.admit(rateLimitKey(g.clientIP(r))); retryAfter > 0 {
		closeConnectionIfRequestBodyIsUnread(w, r)
		g.metrics.rateLimitedTotal.Add(1)
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeText(w, http.StatusTooManyRequests, "rate limit exceeded\n")
		return
	}
	select {
	case g.activeSlots <- struct{}{}:
		defer func() { <-g.activeSlots }()
	default:
		closeConnectionIfRequestBodyIsUnread(w, r)
		g.metrics.activeRejectedTotal.Add(1)
		w.Header().Set("Retry-After", "1")
		writeText(w, http.StatusServiceUnavailable, "active request limit reached\n")
		return
	}
	// One controller serves the POST and GET deadline resets below.
	rc := http.NewResponseController(w)
	var body []byte
	var dnsParam string
	if r.Method == http.MethodPost {
		if !isStrictDoHContentType(r.Header) {
			closeConnectionIfRequestBodyIsUnread(w, r)
			w.WriteHeader(http.StatusUnsupportedMediaType)
			return
		}
		if r.ContentLength > maxDNSMessageBytes {
			closeConnectionIfRequestBodyIsUnread(w, r)
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		if r.ContentLength >= 0 && r.ContentLength < minDNSMessageBytes {
			// A declared short body can never be a DNS message. Reject it
			// before reading so a client cannot hold an active slot while
			// slowly delivering bytes that would still be rejected.
			closeConnectionIfRequestBodyIsUnread(w, r)
			writeText(w, http.StatusBadRequest, "invalid request body\n")
			return
		}
		// A DNS message is at most 4 KiB: do not let a slow upload hold the
		// active slot for the whole server ReadTimeout. Not every
		// ResponseWriter supports deadlines (tests), so the error is ignored.
		bodyReadDeadline := time.Now().Add(g.bodyReadTimeout)
		bodyReadDeadlineSet := rc.SetReadDeadline(bodyReadDeadline) == nil
		// Read into a pooled buffer, then keep an exact-size copy (DNS queries
		// are typically < 100 bytes) and recycle the buffer at once, so the
		// transport never references pooled memory.
		buf := dnsMessageBufferPool.Get().(*[]byte)
		raw, err := readDNSMessage(r.Body, buf)
		if err == nil {
			// Copy out of the pooled buffer before it is recycled below.
			body = bytes.Clone(raw)
			// Clear the short deadline again: once the body is consumed the
			// server keeps a background read on the connection, and a
			// deadline expiring there (during the upstream wait) would cancel
			// the request context. The server sets fresh deadlines for the
			// next request on this connection.
			_ = rc.SetReadDeadline(time.Time{})
		}
		dnsMessageBufferPool.Put(buf)
		if err != nil {
			timedOut := isTimeoutError(err)
			ownDeadlineExpired := bodyReadDeadlineSet && !time.Now().Before(bodyReadDeadline)
			if r.Context().Err() != nil && (!timedOut || !ownDeadlineExpired) {
				// A successfully applied body-read deadline also cancels the
				// server request context. Only its own expired deadline justifies
				// the 400; earlier cancellation means the client disconnected.
				return
			}
			closeConnectionIfRequestBodyIsUnread(w, r)
			writeText(w, http.StatusBadRequest, "invalid request body\n")
			return
		}
		if len(body) > maxDNSMessageBytes {
			// readDNSMessage stops after max+1 bytes. Do not let the HTTP server
			// spend time draining an arbitrarily large remainder.
			closeConnectionIfRequestBodyIsUnread(w, r)
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		if len(body) < minDNSMessageBytes {
			writeText(w, http.StatusBadRequest, "invalid request body\n")
			return
		}
	} else {
		// Exactly one dns parameter, and it must be a valid DoH GET value.
		param, ok := dnsQueryParam(r.URL.RawQuery)
		if !ok || !isValidDoHGetParameter(param) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		dnsParam = param
		// A GET without a body is already fully read. As for POST above, clear
		// the connection's read deadline: otherwise the server's ReadTimeout
		// stays armed, its background read fails when it expires and cancels
		// the request context, and a raised QUEUE_WAIT/UPSTREAM_TIMEOUT would
		// end without any gateway response. The server sets fresh deadlines for
		// the next request on this connection. A GET that carries a body keeps
		// the deadline set above instead: its body is never read, so no
		// background read runs, and net/http's post-handler drain must fail at
		// once rather than wait for bytes that may never arrive.
		if r.Body == http.NoBody {
			_ = rc.SetReadDeadline(time.Time{})
		}
	}
	queueStart := time.Now()
	select {
	case g.processingSlots <- struct{}{}:
	default:
		queueTimer := time.NewTimer(g.queueWait)
		select {
		case g.processingSlots <- struct{}{}:
			queueTimer.Stop()
		case <-queueTimer.C:
			// The timer and request cancellation may become ready together.
			// Prefer cancellation so a disconnected client is not counted as a
			// queue timeout and does not receive a response it cannot read.
			if r.Context().Err() != nil {
				return
			}
			g.metrics.queueTimeoutTotal.Add(1)
			w.Header().Set("Retry-After", "1")
			writeText(w, http.StatusServiceUnavailable, "server busy\n")
			return
		case <-r.Context().Done():
			queueTimer.Stop()
			return
		}
	}
	g.metrics.queueWaitSamples.Add(1)
	g.metrics.queueWaitNanos.Add(uint64(time.Since(queueStart)))
	// The slot bounds work against MosDNS, not the client's download speed, so it
	// is released as soon as the answer has been read (before writing it to the
	// client); a client that reads slowly then cannot starve other requests.
	slotHeld := true
	releaseSlot := func() {
		if slotHeld {
			slotHeld = false
			<-g.processingSlots
		}
	}
	defer releaseSlot()
	ctx, cancel := context.WithTimeout(r.Context(), g.upstreamTimeout)
	defer cancel()
	var reqBody io.Reader
	if body != nil {
		// bytes.Reader lets net/http set ContentLength and a GetBody for
		// stale-connection retries; body is owned by this request alone.
		reqBody = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, g.backendRequestURL(dnsParam), reqBody)
	if err != nil {
		g.metrics.backendErrorTotal.Add(1)
		writeText(w, http.StatusBadGateway, "bad upstream request\n")
		return
	}
	// No X-Forwarded-For: mosdns.yaml does not use the client address
	// (check-config.sh rejects get_user_ip_from_header), so it would be dead
	// work on every request.
	req.Header.Set("Accept", "application/dns-message")
	if r.Method == http.MethodPost {
		req.Header.Set("Content-Type", "application/dns-message")
	}
	backendStart := time.Now()
	resp, err := g.client.Do(req)
	if err != nil {
		g.failBackend(w, r, err)
		return
	}
	bodyClosed := false
	closeBody := func() {
		if !bodyClosed {
			bodyClosed = true
			_ = resp.Body.Close()
		}
	}
	defer closeBody()
	if r.Context().Err() != nil {
		// The client may disconnect after Do returns but before its response is
		// inspected. Do not classify or count a response nobody can receive.
		return
	}

	// One pooled buffer serves both the optional error body and the 2xx answer.
	respBuf := dnsMessageBufferPool.Get().(*[]byte)
	defer dnsMessageBufferPool.Put(respBuf)

	// Classify every non-200 status before reading its body. Only 200 is a
	// successful DoH response; other statuses outside the standard 4xx/5xx
	// range become 502 without waiting for a body that may never finish. An
	// upstream 4xx/5xx keeps its status even if its optional, bounded body is
	// oversized or truncated.
	// Otherwise a body read error could incorrectly turn a 503 into 502/504,
	// contrary to the gateway's status-relay contract.
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode < 400 || resp.StatusCode >= 600 {
			g.metrics.backendErrorTotal.Add(1)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		// The optional error body is read only if its declared length is within
		// the relay bound: a larger declared body is dropped unread. A body that
		// fails to read or is too long is dropped as well.
		var respBody []byte
		relayBody := false
		if resp.ContentLength <= maxDNSMessageBytes {
			var readErr error
			respBody, readErr = readDNSMessage(resp.Body, respBuf)
			if r.Context().Err() != nil {
				return
			}
			relayBody = readErr == nil && len(respBody) <= maxDNSMessageBytes
		}
		g.metrics.backendErrorTotal.Add(1)
		copyResponseHeaders(w.Header(), resp.Header)
		if !relayBody {
			// Keep useful status headers (such as Retry-After), but not the
			// representation metadata of a body that is discarded.
			respBody = nil
			stripRepresentationHeaders(w.Header())
		}
		closeBody()
		releaseSlot()
		w.Header().Set("Content-Length", strconv.Itoa(len(respBody)))
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(respBody)
		return
	}

	// Reject a malformed DoH representation from its headers alone. In
	// particular, do not let a 200 response with a wrong or ambiguous
	// Content-Type hold a processing slot while its body stalls.
	if !isStrictDoHContentType(resp.Header) || !declaredLengthInRange(resp.ContentLength) {
		g.metrics.backendErrorTotal.Add(1)
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	respBody, err := readDNSMessage(resp.Body, respBuf)
	if r.Context().Err() != nil {
		// A transport can finish the body at the same instant the client
		// disconnects. Treat that as cancellation, not a successful response.
		return
	}
	if err != nil {
		g.failBackend(w, r, err)
		return
	}
	// Take the elapsed time as soon as the body has been read, but only
	// record it once the response has passed the HTTP status, media-type and
	// body-size checks: a timeout, read error or out-of-range body must not
	// feed backend-latency metrics. Ordinary DNS wire-format parsing is left
	// to MosDNS.
	backendElapsed := time.Since(backendStart)
	// The status is 200 and the strict DoH content type was checked above.
	// Count the response only when its body is within the configured bounds.
	if len(respBody) > maxDNSMessageBytes || len(respBody) < minDNSMessageBytes {
		g.metrics.backendErrorTotal.Add(1)
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	g.metrics.backendLatencySamples.Add(1)
	g.metrics.backendLatencyNanos.Add(uint64(backendElapsed))

	// Answer fully read: free the processing slot before writing it to the
	// client. The deferred Close stays as the safety net for early returns.
	closeBody()
	releaseSlot()
	copyResponseHeaders(w.Header(), resp.Header)
	w.Header().Set("Content-Length", strconv.Itoa(len(respBody)))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(respBody)
}

func (g *gateway) failBackend(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		return
	}
	g.metrics.backendErrorTotal.Add(1)
	status := http.StatusBadGateway
	if isTimeoutError(err) {
		status = http.StatusGatewayTimeout
	}
	w.WriteHeader(status)
}

func (g *gateway) backendRequestURL(dns string) string {
	if dns == "" {
		return g.backendPlain
	}
	if g.backendSimple {
		// dns is always validated base64url (or generated by the readiness probe), so it needs no escaping.
		return g.backendPlain + "?dns=" + dns
	}
	u := *g.backendBase
	values := u.Query()
	values.Set("dns", dns)
	u.RawQuery = values.Encode()
	return u.String()
}

// readDNSMessage reads r into a buffer from dnsMessageBufferPool (capacity
// maxDNSMessageBytes+1) and returns at most that many bytes; a result longer
// than maxDNSMessageBytes means the message was too large. It tolerates short
// runs of empty reads but bounds them with maxConsecutiveEmptyReads. The result
// aliases *pooled, so it is only valid until the buffer is returned to the
// pool.
func readDNSMessage(r io.Reader, pooled *[]byte) ([]byte, error) {
	buf := (*pooled)[:0]
	emptyReads := 0
	for len(buf) < cap(buf) {
		n, err := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err != nil {
			if err == io.EOF {
				return buf, nil
			}
			return nil, err
		}
		if n == 0 {
			emptyReads++
			if emptyReads >= maxConsecutiveEmptyReads {
				return nil, io.ErrNoProgress
			}
			continue
		}
		emptyReads = 0
	}
	return buf, nil
}

// dnsQueryParam returns the value of the only dns parameter in rawQuery. It
// reports false when the query is malformed or holds zero or several dns
// values, which are exactly the cases where url.ParseQuery(rawQuery)["dns"] is
// not a single value. A query of the form "dns=<value>" whose value needs no
// decoding (no '&', '%', '+' or ';') is answered directly, which avoids building
// a parse map and a slice on the common DoH GET request. Every other query goes
// through url.ParseQuery, so accepted queries and rejections are unchanged.
func dnsQueryParam(rawQuery string) (string, bool) {
	if value, ok := strings.CutPrefix(rawQuery, "dns="); ok && !strings.ContainsAny(value, "&%+;") {
		return value, true
	}
	queryValues, err := url.ParseQuery(rawQuery)
	if err != nil || len(queryValues["dns"]) != 1 {
		return "", false
	}
	return queryValues["dns"][0], true
}

func isValidDoHGetParameter(value string) bool {
	if value == "" || len(value) > base64.RawURLEncoding.EncodedLen(maxDNSMessageBytes) {
		return false
	}
	remainder := len(value) & 3
	if remainder == 1 {
		return false
	}
	decodedLen := len(value) / 4 * 3
	if remainder == 2 {
		decodedLen++
	} else if remainder == 3 {
		decodedLen += 2
	}
	if decodedLen < minDNSMessageBytes || decodedLen > maxDNSMessageBytes {
		return false
	}
	for i := 0; i < len(value); i++ {
		if base64URLCharValue[value[i]] == 0 {
			return false
		}
	}
	// Raw Base64URL omits padding, but unused low bits in its final
	// character must still be zero. Reject alternate spellings of the same
	// byte sequence while keeping this hot-path check allocation-free.
	lastValue := base64URLCharValue[value[len(value)-1]] - 1
	if (remainder == 2 && lastValue&0x0f != 0) ||
		(remainder == 3 && lastValue&0x03 != 0) {
		return false
	}
	return true
}

// asciiEqualFold compares protocol tokens using ASCII-only case folding.
// HTTP media types, field names, and DNS label case-insensitivity are ASCII
// rules; Unicode case folding can otherwise accept non-ASCII lookalikes.
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ac, bc := a[i], b[i]
		if ac >= 'A' && ac <= 'Z' {
			ac += 'a' - 'A'
		}
		if bc >= 'A' && bc <= 'Z' {
			bc += 'a' - 'A'
		}
		if ac != bc {
			return false
		}
	}
	return true
}

func isStrictDoHContentType(header http.Header) bool {
	values := header.Values("Content-Type")
	// HTTP optional whitespace is limited to SP and HTAB. strings.TrimSpace
	// would also accept Unicode whitespace that is not valid OWS in a field.
	return len(values) == 1 && asciiEqualFold(strings.Trim(values[0], " \t"), "application/dns-message")
}

// declaredLengthInRange reports whether a declared Content-Length (-1 when
// unknown) is within the DNS message bounds, so a body can be rejected before
// it is read.
func declaredLengthInRange(n int64) bool {
	return n <= maxDNSMessageBytes && (n < 0 || n >= minDNSMessageBytes)
}

// backendReady performs a readiness check. The owner in ready records the
// result only after confirming the caller's context is still live.
func (g *gateway) backendReady(parent context.Context) bool {
	ctx, cancel := context.WithTimeout(parent, defaultReadyProbeTimeout)
	defer cancel()
	query, wantID := buildReadinessDNSQuery(g.probeSeq.Add(1))
	question := query[12:]
	probeURL := g.backendRequestURL(base64.RawURLEncoding.EncodeToString(query))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
	if err != nil {
		return false
	}
	req.Header.Set("Accept", "application/dns-message")
	resp, err := g.readyClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !isStrictDoHContentType(resp.Header) {
		return false
	}
	if !declaredLengthInRange(resp.ContentLength) {
		return false
	}
	pooled := dnsMessageBufferPool.Get().(*[]byte)
	defer dnsMessageBufferPool.Put(pooled)
	buf, err := readDNSMessage(resp.Body, pooled)
	if err != nil || !isUsableDNSProbeResponse(buf, wantID, question) {
		return false
	}
	return true
}

// buildReadinessDNSQuery builds "A readinessProbeName" with the given ID.
func buildReadinessDNSQuery(seq uint64) ([]byte, uint16) {
	id := uint16(seq)
	query := make([]byte, 12, 64)
	query[0] = byte(id >> 8)
	query[1] = byte(id)
	query[2] = 0x01
	query[5] = 0x01
	for _, part := range readinessProbeLabels {
		query = append(query, byte(len(part)))
		query = append(query, part...)
	}
	// Root label, then QTYPE A (1) and QCLASS IN (1).
	query = append(query, 0, 0, 1, 0, 1)
	return query, id
}

// loopbackAddr is the only address a readiness answer may carry.
var loopbackAddr = []byte{127, 0, 0, 1}

// isUsableDNSProbeResponse accepts only the expected local A answer: matching
// ID, standard QUERY opcode, QR set, TC and reserved Z clear, NOERROR, one
// echoed question, exactly one complete A 127.0.0.1 answer, and no
// authority/additional records or trailing bytes. A positive ANCOUNT alone is
// not sufficient: a malformed answer must not make /readyz report healthy.
func isUsableDNSProbeResponse(msg []byte, wantID uint16, question []byte) bool {
	if len(msg) < 12+len(question) {
		return false
	}
	if binary.BigEndian.Uint16(msg[:2]) != wantID {
		return false
	}
	if msg[2]&0x80 == 0 || msg[2]&0x78 != 0 || msg[2]&0x02 != 0 ||
		msg[3]&0x40 != 0 || msg[3]&0x0f != 0 {
		return false
	}
	if binary.BigEndian.Uint16(msg[4:6]) != 1 ||
		binary.BigEndian.Uint16(msg[6:8]) != 1 ||
		binary.BigEndian.Uint16(msg[8:10]) != 0 ||
		binary.BigEndian.Uint16(msg[10:12]) != 0 {
		return false
	}
	questionEnd := 12 + len(question)
	if !bytes.Equal(msg[12:questionEnd], question) {
		return false
	}

	answerLabels, rrStart, ok := decodeDNSName(msg, questionEnd)
	if !ok || len(answerLabels) != len(readinessProbeLabels) || rrStart+10 > len(msg) {
		return false
	}
	for i, want := range readinessProbeLabels {
		if !asciiEqualFold(answerLabels[i], want) {
			return false
		}
	}
	if binary.BigEndian.Uint16(msg[rrStart:rrStart+2]) != 1 || // A
		binary.BigEndian.Uint16(msg[rrStart+2:rrStart+4]) != 1 { // IN
		return false
	}
	rdataLen := int(binary.BigEndian.Uint16(msg[rrStart+8 : rrStart+10]))
	rdataStart := rrStart + 10
	if rdataLen != 4 || rdataStart+rdataLen != len(msg) {
		return false
	}
	return bytes.Equal(msg[rdataStart:rdataStart+rdataLen], loopbackAddr)
}

// decodeDNSName decodes a DNS wire-format name, following safe backward
// compression pointers and returning the offset immediately after the encoded
// name at its original location. The response is bounded to 4 KiB, and the
// step limit prevents malformed pointer chains from looping forever.
func decodeDNSName(msg []byte, offset int) ([]string, int, bool) {
	if offset < 0 || offset >= len(msg) {
		return nil, 0, false
	}
	labels := make([]string, 0, 4)
	cursor := offset
	end := 0
	jumped := false
	for steps := 0; steps < len(msg); steps++ {
		if cursor >= len(msg) {
			return nil, 0, false
		}
		length := int(msg[cursor])
		switch length & 0xc0 {
		case 0x00:
			cursor++
			if length == 0 {
				if !jumped {
					end = cursor
				}
				return labels, end, true
			}
			if cursor+length > len(msg) {
				return nil, 0, false
			}
			labels = append(labels, string(msg[cursor:cursor+length]))
			cursor += length
			if !jumped {
				end = cursor
			}
		case 0xc0:
			if cursor+1 >= len(msg) {
				return nil, 0, false
			}
			pointer := ((length & 0x3f) << 8) | int(msg[cursor+1])
			if pointer >= cursor || pointer >= len(msg) {
				return nil, 0, false
			}
			if !jumped {
				end = cursor + 2
				jumped = true
			}
			cursor = pointer
		default:
			return nil, 0, false
		}
	}
	return nil, 0, false
}

const metricsResponsesTemplate = `# HELP doh_gateway_responses_total Responses grouped by status class.
# TYPE doh_gateway_responses_total counter
doh_gateway_responses_total{class="2xx"} %d
doh_gateway_responses_total{class="4xx"} %d
doh_gateway_responses_total{class="5xx"} %d
`

const metricsReadyTemplate = `# HELP doh_gateway_ready_probe_total Readiness probes by result.
# TYPE doh_gateway_ready_probe_total counter
doh_gateway_ready_probe_total{result="ready"} %d
doh_gateway_ready_probe_total{result="not_ready"} %d
`

func (g *gateway) serveMetrics(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	m := &g.metrics
	var b strings.Builder
	b.Grow(4096)
	fmt.Fprintf(&b, "# HELP doh_gateway_build_info Gateway build information.\n# TYPE doh_gateway_build_info gauge\ndoh_gateway_build_info{version=%q} 1\n", version)
	fmt.Fprintf(&b, "# HELP doh_gateway_requests_total Total DoH requests received.\n# TYPE doh_gateway_requests_total counter\ndoh_gateway_requests_total %d\n", m.requestsTotal.Load())
	fmt.Fprintf(&b, "# HELP doh_gateway_rate_limited_total Requests rejected by the per-client rate limiter.\n# TYPE doh_gateway_rate_limited_total counter\ndoh_gateway_rate_limited_total %d\n", m.rateLimitedTotal.Load())
	fmt.Fprintf(&b, "# HELP doh_gateway_active_rejected_total Requests rejected by the active request ceiling.\n# TYPE doh_gateway_active_rejected_total counter\ndoh_gateway_active_rejected_total %d\n", m.activeRejectedTotal.Load())
	fmt.Fprintf(&b, "# HELP doh_gateway_queue_timeout_total Requests that exhausted queue wait.\n# TYPE doh_gateway_queue_timeout_total counter\ndoh_gateway_queue_timeout_total %d\n", m.queueTimeoutTotal.Load())
	fmt.Fprintf(&b, "# HELP doh_gateway_backend_error_total Backend/protocol errors observed by the gateway.\n# TYPE doh_gateway_backend_error_total counter\ndoh_gateway_backend_error_total %d\n", m.backendErrorTotal.Load())
	fmt.Fprintf(&b, metricsResponsesTemplate, m.responses2xxTotal.Load(), m.responses4xxTotal.Load(), m.responses5xxTotal.Load())
	fmt.Fprintf(&b, metricsReadyTemplate, m.readyPassTotal.Load(), m.readyFailTotal.Load())
	fmt.Fprintf(&b, "# HELP doh_gateway_queue_wait_seconds_total Total processing-slot wait time.\n# TYPE doh_gateway_queue_wait_seconds_total counter\ndoh_gateway_queue_wait_seconds_total %.6f\n", float64(m.queueWaitNanos.Load())/float64(time.Second))
	fmt.Fprintf(&b, "# HELP doh_gateway_queue_wait_samples_total Requests that obtained a processing slot.\n# TYPE doh_gateway_queue_wait_samples_total counter\ndoh_gateway_queue_wait_samples_total %d\n", m.queueWaitSamples.Load())
	fmt.Fprintf(&b, "# HELP doh_gateway_backend_latency_seconds_total Total time from request send until the body is fully read for MosDNS responses that pass the gateway's HTTP status, media-type and DNS-message size checks.\n# TYPE doh_gateway_backend_latency_seconds_total counter\ndoh_gateway_backend_latency_seconds_total %.6f\n", float64(m.backendLatencyNanos.Load())/float64(time.Second))
	fmt.Fprintf(&b, "# HELP doh_gateway_backend_latency_samples_total MosDNS response bodies that pass the gateway's HTTP status, media-type and DNS-message size checks.\n# TYPE doh_gateway_backend_latency_samples_total counter\ndoh_gateway_backend_latency_samples_total %d\n", m.backendLatencySamples.Load())
	_, _ = io.WriteString(w, b.String())
}

// headerClientIP returns the client address from the trusted header, or
// false if none can be determined. With a trusted header, the last entry of
// its last value is used (the address the trusted proxy appended). No other
// header is trusted: a missing or invalid value falls back to the socket peer.
func headerClientIP(r *http.Request, trustedHeader string) (netip.Addr, bool) {
	if values := r.Header.Values(trustedHeader); len(values) != 0 {
		value := values[len(values)-1]
		if comma := strings.LastIndexByte(value, ','); comma >= 0 {
			value = value[comma+1:]
		}
		if ip, err := netip.ParseAddr(strings.TrimSpace(value)); err == nil {
			return ip.Unmap(), true
		}
	}
	return netip.Addr{}, false
}

// socketClientIP returns the socket peer address, or the zero Addr if the
// remote address cannot be parsed. The IPv6 zone is dropped: netip prefixes
// never match a zoned address, so a proxy reached over a link-local address
// (fe80::1%eth0) would otherwise never count as a trusted proxy.
func socketClientIP(r *http.Request) netip.Addr {
	if ap, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
		return ap.Addr().WithZone("").Unmap()
	}
	return netip.Addr{}
}

// clientIP returns the address used for rate limiting. The trusted header is
// honored only when the socket peer is a trusted proxy. With TRUSTED_PROXY_CIDRS
// unset, every peer counts as trusted, so a client that can reach the gateway
// directly can rotate spoofed header values to get fresh rate-limit buckets and
// exhaust the limiter's key cap. Set TRUSTED_PROXY_CIDRS whenever the container
// is reachable other than through the proxy (see README, Configuration).
func (g *gateway) clientIP(r *http.Request) netip.Addr {
	peer := socketClientIP(r)
	if g.trustedIPHeader != "" && g.peerIsTrustedProxy(peer) {
		if ip, ok := headerClientIP(r, g.trustedIPHeader); ok {
			return ip
		}
	}
	return peer
}

func (g *gateway) peerIsTrustedProxy(peer netip.Addr) bool {
	if len(g.trustProxyCIDRs) == 0 {
		return true
	}
	for _, p := range g.trustProxyCIDRs {
		if p.Contains(peer) {
			return true
		}
	}
	return false
}

// rateLimitKey keys IPv4 clients by address and IPv6 clients by /64. An
// address that could not be determined stays the zero Addr, so all such
// clients share one bucket. netip.Addr is comparable and is used as the map key
// directly, so no string is built per request.
func rateLimitKey(ip netip.Addr) netip.Addr {
	if !ip.IsValid() || ip.Is4() {
		return ip
	}
	// 64 is always a valid IPv6 prefix length, so Prefix cannot fail here.
	p, _ := ip.WithZone("").Prefix(64)
	return p.Addr()
}

// allowGetHead reports whether r may use a read-only endpoint. Otherwise it
// writes the 405 response and returns false.
func allowGetHead(w http.ResponseWriter, r *http.Request) bool {
	closeConnectionIfRequestBodyIsUnread(w, r)
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	methodNotAllowed(w, "GET, HEAD")
	return false
}

// closeConnectionIfRequestBodyIsUnread prevents net/http from waiting for an
// unread HTTP/1 request body after an early response. In addition to marking
// the connection for closure, the read deadline makes net/http's bounded
// post-handler body drain fail immediately; the write deadline is untouched.
// HTTP/2 request bodies are scoped to their stream, so no connection-level
// close is appropriate (Connection: close would shut down the entire HTTP/2
// connection).
func closeConnectionIfRequestBodyIsUnread(w http.ResponseWriter, r *http.Request) {
	if r.ProtoMajor == 1 && r.Body != nil && r.Body != http.NoBody {
		w.Header().Set("Connection", "close")
		_ = http.NewResponseController(w).SetReadDeadline(time.Now())
	}
}

func methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func writeText(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// copyResponseHeaders relays backend headers except hop-by-hop headers,
// Content-Length (recomputed) and X-Content-Type-Options (set by the gateway).
func copyResponseHeaders(dst, src http.Header) {
	// connectionHeaderTokens returns nil when there is no Connection header;
	// reading a nil map yields false, so no separate nil check is needed.
	connectionTokens := connectionHeaderTokens(src)
	for k, values := range src {
		if isHopByHopHeader(k) || connectionTokens[http.CanonicalHeaderKey(k)] ||
			asciiEqualFold(k, "Content-Length") || asciiEqualFold(k, "X-Content-Type-Options") {
			continue
		}
		for _, v := range values {
			dst.Add(k, v)
		}
	}
}

// stripRepresentationHeaders removes metadata that would describe a body
// deliberately omitted from a relayed upstream error response.
func stripRepresentationHeaders(h http.Header) {
	for _, name := range representationHeaders {
		h.Del(name)
	}
}

// representationHeaders describe the body of a response. They are removed
// when that body is deliberately omitted.
var representationHeaders = [...]string{
	"Accept-Ranges",
	"Content-Disposition",
	"Content-Encoding",
	"Content-Language",
	"Content-Location",
	"Content-MD5",
	"Content-Range",
	"Content-Type",
	"Digest",
	"ETag",
	"Last-Modified",
}

func connectionHeaderTokens(h http.Header) map[string]bool {
	values := h.Values("Connection")
	if len(values) == 0 {
		return nil
	}
	tokens := make(map[string]bool)
	for _, value := range values {
		for _, token := range strings.Split(value, ",") {
			token = strings.TrimSpace(token)
			if token != "" {
				// Canonical form, so the relay loop can look header names up
				// directly (backend header names are already canonical).
				tokens[http.CanonicalHeaderKey(token)] = true
			}
		}
	}
	return tokens
}

// hopByHopHeaders are never relayed to the client (RFC 9110 section 7.6.1).
// Proxy-Connection is legacy, but some clients and proxies still send it.
var hopByHopHeaders = [...]string{"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

// isHopByHopHeader compares case-insensitively without allocating, because it
// runs for every relayed response header.
func isHopByHopHeader(name string) bool {
	for _, h := range hopByHopHeaders {
		if asciiEqualFold(name, h) {
			return true
		}
	}
	return false
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func noRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func envString(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func normalizeListenAddr(value string) string {
	v := strings.TrimSpace(value)
	if v == "" {
		return defaultListen
	}

	// Treat every signed decimal integer as a port candidate, including values
	// too large for strconv.Atoi. Otherwise an oversized numeric PORT would be
	// mistaken for an address and fail later in net.Listen instead of falling
	// back to the documented default.
	digits := v
	if strings.HasPrefix(digits, "+") || strings.HasPrefix(digits, "-") {
		digits = digits[1:]
	}
	isDecimalInteger := digits != ""
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			isDecimalInteger = false
			break
		}
	}
	if isDecimalInteger {
		port, err := strconv.Atoi(v)
		if err != nil || port < 1 || port > 65535 {
			return defaultListen
		}
		return ":" + strconv.Itoa(port)
	}
	return v
}

func envInt(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		log.Printf("ignoring invalid %s=%q (want an integer >= 1); using default %d", key, v, fallback)
		return fallback
	}
	return n
}

func envDuration(key string, fallback time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		log.Printf("ignoring invalid %s=%q (want a positive duration such as 100ms or 2.5s); using default %s", key, v, fallback)
		return fallback
	}
	return d
}

// newHTTPClient returns a client for the loopback MosDNS backend. Request
// deadlines come from the per-request context, so no transport-level
// timeouts are set. The idle timeout (15 s) stays below MosDNS's listener
// idle_timeout (20 s) so the client always closes an idle connection first.
func newHTTPClient(maxConns int) *http.Client {
	transport := &http.Transport{
		MaxIdleConns:        maxConns,
		MaxIdleConnsPerHost: maxConns,
		MaxConnsPerHost:     maxConns,
		IdleConnTimeout:     15 * time.Second,
		DisableCompression:  true,
	}
	return &http.Client{Transport: transport, CheckRedirect: noRedirect}
}

// serverWriteTimeout keeps the server's write deadline above the longest time
// a request may legitimately spend: reading its body, waiting for a slot, and
// waiting for MosDNS. The body-read budget is included explicitly because the
// write deadline starts when the request headers are read.
func serverWriteTimeout(bodyReadTimeout, queueWait, upstreamTimeout time.Duration) time.Duration {
	// Add from the fixed margin upward and saturate instead of allowing a
	// collection of individually valid, large timeout settings to wrap around
	// time.Duration and accidentally select the much shorter default.
	const maxDuration = time.Duration(1<<63 - 1)
	need := 2 * time.Second
	for _, budget := range [...]time.Duration{bodyReadTimeout, queueWait, upstreamTimeout} {
		if budget > maxDuration-need {
			return maxDuration
		}
		need += budget
	}
	if need > defaultWriteTimeout {
		return need
	}
	return defaultWriteTimeout
}

// backendURLFromEnv preserves non-empty input verbatim so newGateway can
// reject malformed whitespace/control characters instead of trimming them.
func backendURLFromEnv() string {
	// Do not use envString here: trimming would silently turn malformed
	// MOSDNS_DOH_URL values into valid URLs before newGateway can reject them.
	if value := os.Getenv("MOSDNS_DOH_URL"); value != "" {
		return value
	}
	return defaultBackend
}

// parseTrustedProxyPrefixes parses a comma-separated list of CIDRs for the
// peers allowed to set the trusted client-IP header. An empty list means
// every peer is trusted.
func parseTrustedProxyPrefixes(value string) ([]netip.Prefix, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	var prefixes []netip.Prefix
	for _, part := range strings.Split(value, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		p, err := netip.ParsePrefix(part)
		if err != nil {
			return nil, fmt.Errorf("invalid CIDR %q", part)
		}
		prefixes = append(prefixes, p.Masked())
	}
	if len(prefixes) == 0 {
		return nil, errors.New("at least one CIDR is required")
	}
	return prefixes, nil
}

// newHTTPServer returns the production HTTP server for g. Regression tests
// serve through this same constructor, so their timeout checks always use the
// values main runs with.
func newHTTPServer(addr string, g *gateway) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           g,
		ReadHeaderTimeout: defaultReadHeaderTimeout,
		ReadTimeout:       defaultReadTimeout,
		WriteTimeout:      serverWriteTimeout(g.bodyReadTimeout, g.queueWait, g.upstreamTimeout),
		IdleTimeout:       defaultIdleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
	}
}

func main() {
	listen := normalizeListenAddr(os.Getenv("PORT"))
	backend := backendURLFromEnv()
	limit := envInt("RATE_LIMIT", defaultRateLimit)
	window := envDuration("RATE_WINDOW", defaultRateWindow)
	processing := envInt("MAX_CONCURRENT_REQUESTS", defaultConcurrency)
	maxActive := envInt("MAX_ACTIVE_REQUESTS", defaultMaxActiveRequests)
	queueWait := envDuration("QUEUE_WAIT", defaultQueueWait)
	upstreamTimeout := envDuration("UPSTREAM_TIMEOUT", defaultUpstreamTO)
	trustedIPHeader := envString("CLIENT_IP_HEADER", "none")
	if asciiEqualFold(trustedIPHeader, "none") {
		trustedIPHeader = ""
	}
	var trustedProxyPrefixes []netip.Prefix
	if raw := envString("TRUSTED_PROXY_CIDRS", ""); raw != "" {
		var err error
		trustedProxyPrefixes, err = parseTrustedProxyPrefixes(raw)
		if err != nil {
			log.Fatalf("TRUSTED_PROXY_CIDRS: %v", err)
		}
		if trustedIPHeader == "" {
			log.Printf("warning: TRUSTED_PROXY_CIDRS is set but CLIENT_IP_HEADER is none; the proxy check has no effect")
		}
	}
	if processing > maxActive {
		log.Printf("warning: MAX_CONCURRENT_REQUESTS (%d) exceeds MAX_ACTIVE_REQUESTS (%d); requests are rejected before they can queue, so QUEUE_WAIT never applies", processing, maxActive)
	}
	if upstreamTimeout <= mosdnsServerTimeout {
		log.Printf("warning: UPSTREAM_TIMEOUT (%s) is not above the MosDNS server timeout (%s); slow lookups end in 504 instead of a SERVFAIL answer", upstreamTimeout, mosdnsServerTimeout)
	}
	g, err := newGateway(gatewayOptions{
		BackendURL:           backend,
		RateLimit:            limit,
		RateWindow:           window,
		RateLimitClients:     envInt("RATE_LIMIT_CLIENTS", defaultRateLimitClients),
		MaxActive:            maxActive,
		Processing:           processing,
		QueueWait:            queueWait,
		UpstreamTimeout:      upstreamTimeout,
		TrustedIPHeader:      trustedIPHeader,
		TrustedProxyPrefixes: trustedProxyPrefixes,
		ReadyCacheTTL:        defaultReadyCacheTTL,
	})
	if err != nil {
		log.Fatalf("MOSDNS_DOH_URL: %v", err)
	}
	server := newHTTPServer(listen, g)
	// Log only the host: valid backend query strings may contain secrets
	// such as API tokens and must not be copied into process logs.
	log.Printf("doh-gateway %s listening on %s, backend_host=%s, rate=%d/%s, active=%d, processing=%d", version, listen, g.backendBase.Host, limit, window, maxActive, processing)
	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.ListenAndServe() }()
	select {
	case err := <-serveErr:
		// Shutdown is only called in the other branch, so any return here
		// is a startup or listener failure.
		log.Printf("server failed: %v", err)
		os.Exit(1)
	case <-sigCtx.Done():
		stop()
		log.Printf("shutdown signal received, draining in-flight requests")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), defaultShutdownTimeout)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			log.Printf("graceful shutdown incomplete: %v", err)
			_ = server.Close()
		}
	}
}
