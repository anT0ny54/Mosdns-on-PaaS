# Mosdns-on-PaaS

MosDNS v4.5.3 + a custom Go DoH gateway, packaged as a single container for
PaaS platforms (Koyeb and similar). The gateway is the only public listener;
MosDNS serves plain-HTTP DNS-over-HTTPS-format queries on loopback behind it.

## Architecture

- **doh-gateway** (this repo, `main.go`): an HTTP front door that validates,
  rate-limits, queues, and forwards DoH requests to MosDNS. Runs as an
  unprivileged user (`app`), drains gracefully on SIGTERM/SIGINT (5 s). HTTP
  server limits: 5 s to read request headers, 5 s to read the whole request, 2 s
  to receive a POST body (a DNS message is at most 4 KiB; a slower upload gets
  `400` and frees its slot), 20 s keep-alive idle timeout, 8 KiB of request
  headers, and a write deadline of the full request budget — 2 s body read +
  `QUEUE_WAIT` + `UPSTREAM_TIMEOUT` + a 2 s margin — but never less than 8 s.
  With the default settings that budget is 2 + 0.1 + 2.5 + 2 = 6.6 s, so the 8 s
  floor applies; raised timeouts raise the deadline with them. The body read is
  included because the write deadline starts when the request headers arrive, so
  a slow POST upload still ends in a `503`/`504` instead of a dropped
  connection. Graceful shutdown has a separate fixed 5 s drain timeout to fit
  inside the entrypoint's 6 s gateway grace period. The shipped body-read +
  queue + upstream budget is 4.6 s and fits; raising `QUEUE_WAIT` or
  `UPSTREAM_TIMEOUT` does not extend the shutdown drain, so requests still
  running after 5 s are closed. Once a request has been fully read (the POST
  body, or a GET without a body), the gateway clears the connection's read
  deadline, so the 5 s whole-request limit cannot cancel a request that is only
  waiting in the queue or on MosDNS under a raised `QUEUE_WAIT` or
  `UPSTREAM_TIMEOUT`. A GET that carries a body is left unread; its HTTP/1
  connection gets an immediate read deadline and a close-after-response marker,
  so `net/http` does not drain the remaining body after the handler returns. The
  query can still finish and its answer can still be written before the
  connection closes. A startup warning is logged if `UPSTREAM_TIMEOUT` is not above the
  MosDNS server timeout (2 s).
- **MosDNS v4.5.3** (built from upstream in the Dockerfile): listens on
  `127.0.0.1:8081` (`/dns-query`), answers the readiness probe name locally,
  strips every EDNS0 option except ECS, answers from a cache (32768 entries, lazy
  cache 3600 s served with a 30 s reply TTL) and otherwise races two HaGeZi
  DoH upstreams, falling back to a third HaGeZi endpoint if no answer arrives
  within 400 ms.

`entrypoint.sh` starts both processes and then polls them once per second.
Signals received while the children are starting are deferred until both child
PIDs have been recorded, so a startup-time `TERM`, `INT` or `HUP` cannot leave
a later child running outside the entrypoint's supervision.
When it can read `/proc/<pid>/stat`, it requires recorded PIDs to remain live
direct children and checks process state, including zombies; if `/proc` is
unavailable or unreadable, it falls back to `kill -0`. If either child is gone,
the entrypoint stops the other and exits with status 1. The loop does not use
`wait -n`: BusyBox ash does not return from it when a child is killed by a
signal, so the container would keep running with only one process. On `TERM`,
`INT` or `HUP` it stops the gateway first (`TERM`, then `KILL` if it is still
alive after a 6 s grace period) so the gateway can drain while MosDNS is still
available, then stops MosDNS the same way (3 s grace). Together that is 9 s,
inside Docker's default 10 s stop timeout. Further `TERM`, `INT` or `HUP`
signals are ignored during teardown so they cannot interrupt child cleanup; a
signal during crash teardown also leaves the exit status at 1. The supervision
loop checks for a child exit once per second; during shutdown, each child is
polled every 0.2 s so an already-stopped child does not consume its full grace
period (BusyBox `sleep` supports fractional seconds). Teardown cancels the
one-second supervision sleep and signals MosDNS, the gateway, or the sleep
process only while its recorded PID is still a live direct child when
`/proc/<pid>/stat` is readable. This prevents a reaped PID reused by an
unrelated process from being signalled; if `/proc` is unavailable or
unreadable, ownership checking falls back to `kill -0`. If the entrypoint
exits, PID 1 (tini) exits with it and the container's remaining processes are
killed. Supervision is process-level only: it detects an *exit*, not a wedge.
If MosDNS hangs without exiting, point the platform health check at the
gateway's `/readyz` (HTTP, not just TCP). The entrypoint honours these optional
variables: `MOSDNS_CONFIG` (default `/etc/mosdns/config.yaml`), `MOSDNS_DIR`
(default `/etc/mosdns`), and `MOSDNS_BIN` / `GATEWAY_BIN` (default
`/usr/local/bin/mosdns` and `/usr/local/bin/doh-gateway`; they exist so
`test-entrypoint.sh` can substitute fake children).

## HTTP endpoints

| Path | Behavior |
|---|---|
| `GET/POST /dns-query` | DoH. POST requires exactly one `Content-Type: application/dns-message` header (ASCII case-insensitive, optional surrounding SP/HTAB only, no parameters); duplicate or conflicting values are rejected. GET requires exactly one raw (unpadded) base64url `dns` query parameter; duplicate `dns` values and malformed query-string encoding are rejected. Messages must be 12-4096 bytes. A POST with a declared `Content-Length` below 12 or above 4096 is rejected from its headers before the body is read, so a known-invalid short or oversized upload cannot hold an active request slot; an unknown-length body is checked while reading. A successful backend answer must be `200 OK` with exactly one `Content-Type: application/dns-message` header and a 12-4096-byte body; invalid media-type headers and declared out-of-range body lengths are rejected before reading the body. These are HTTP transport, media-type and size checks only: the gateway does not parse the DNS wire format of ordinary query answers; MosDNS parses DNS requests and creates the answers. The readiness probe separately validates the DNS wire format of its local response and applies the same declared 12-4096-byte length bounds before reading the body. Statuses other than `200` and standard `400`-`599` statuses become `502` immediately, while backend 4xx/5xx statuses are relayed with a bounded optional body. |
| `GET/HEAD /healthz` | Liveness. Always `200 ok` if the gateway process is up. |
| `GET/HEAD /readyz` | Readiness of the gateway **and MosDNS**, independent of the public upstreams. Sends `A ready.doh-gateway.invalid` (fixed name, incrementing transaction ID) through MosDNS, where the `readiness` plugin answers it locally before the cache, and validates the response (HTTP `200` with exactly one `Content-Type: application/dns-message` header (ASCII case-insensitive, optional surrounding SP/HTAB only), then the network-order transaction ID, QR set, TC clear, RCODE 0 (NOERROR), QDCOUNT 1, exactly one answer, zero authority/additional records, the echoed question, and a complete `A 127.0.0.1` answer whose owner name matches the probe's individual DNS labels using ASCII case-insensitivity (not merely a dot-joined string), with no trailing bytes). An NXDOMAIN, truncated response, absent/extra/malformed answer record, unexpected DNS section, trailing data, or wrong address means the local rule is missing and is reported as not ready. An upstream outage therefore does not fail the probe (DNS queries return SERVFAIL instead), so a platform health check on `/readyz` cannot restart-loop the container while HaGeZi is unreachable. Each probe has a 1 s budget and goes through a dedicated readiness client (single connection). The result is cached 5 s on success and 1 s on failure; concurrent callers share one in-flight probe, and each caller still honours its own request context: a disconnecting client stops waiting, and if it owned the probe, the probe is canceled, never cached, not counted as either `ready` or `not_ready` in `doh_gateway_ready_probe_total`, and no response is written or counted for that client. |
| `GET/HEAD /metrics` | Plain-text Prometheus exposition (`doh_gateway_*`): request (`/dns-query` only), rate-limit, active-reject, queue-timeout and backend-error counters; responses by status class (`2xx`/`4xx`/`5xx`, counting every response the gateway writes, including `/healthz`, `/readyz`, `/metrics` and `404`; the gateway never redirects and turns backend statuses other than `200` and `400`-`599` into `502`, so there is no `3xx` series; a client that disconnects mid-request, on `/dns-query` or `/readyz`, is not counted, since no response is written); readiness probe results; `doh_gateway_build_info{version="..."}`; queue-wait and backend-latency totals and sample counts (averages are left to the scraper: divide `_seconds_total` by `_samples_total`; backend latency covers only backend responses accepted by the gateway's HTTP checks: a sample is recorded after a `200` response with exactly one `application/dns-message` content type and a 12-4096-byte body has been completely read, measured from sending the request until the body was read. The gateway does not structurally parse ordinary answer DNS messages. Timeouts, truncated, oversize, wrong-type or too-short bodies, and answers other than `200` add no sample; they are counted in `doh_gateway_backend_error_total` instead). |

`/healthz`, `/readyz` and `/metrics` are served unauthenticated on the same public listener and are not subject to the rate limiter, the active-request ceiling or the processing queue (only `/dns-query` is). `/readyz` is bounded by its result cache (one local MosDNS query per 5 s on success, per 1 s on failure) and never reaches the upstreams. Concurrent `/readyz` callers share one in-flight probe even when the result cache is disabled. Block or restrict `/metrics` at the platform edge if you do not want it public.

Anything else returns `404`; a wrong method returns `405` with an `Allow` header (`GET, POST` on `/dns-query`, `GET, HEAD` on the other endpoints). If a route responds without consuming a request body — for example, an unknown route, a read-only endpoint sent a body, a rejected method, a rate/active-limit response, an unsupported content type, or an oversized upload — the gateway closes the HTTP/1 connection rather than letting the server drain the remaining client upload. HTTP/2 request bodies remain scoped to their stream and do not trigger a connection-level close. Every response generated by the gateway carries `X-Content-Type-Options: nosniff`.

`/dns-query` status codes generated by the gateway:

| Status | Cause |
|---|---|
| `400` | Malformed or missing `dns` parameter, unreadable body, or message shorter than 12 bytes. A body that fails to read because the client already disconnected gets no response and is not counted. |
| `405` | Method other than GET/POST (`Allow: GET, POST`). |
| `413` | POST body larger than 4096 bytes. |
| `415` | POST without exactly one `Content-Type: application/dns-message` value (parameters and duplicate headers are rejected). |
| `429` | Per-client rate limit exceeded (`Retry-After` = seconds to the end of the window). |
| `502` | Backend unreachable, truncated/oversize/non-DoH response, a status other than `200` or `400`-`599`, or a body shorter than the 12-byte DNS header. |
| `503` | Active-request ceiling reached, or no processing slot within `QUEUE_WAIT` (both with `Retry-After: 1`). |
| `504` | Backend response headers did not arrive within `UPSTREAM_TIMEOUT`, or a successful `200` response body timed out. If a `4xx`/`5xx` status was already received, that status is preserved even when its optional body times out. |

A 4xx/5xx from MosDNS itself is relayed to the client with its status. Its
response body is relayed only when it can be read completely within the
upstream deadline and is at most 4096 bytes; otherwise the status is preserved,
the body and its representation headers are omitted, and non-representation
headers such as `Retry-After` remain available. Backend statuses other than `200` and standard `400`-`599` responses become
`502` immediately, without waiting for their bodies. If the gateway observes client
cancellation before writing a response—while waiting for MosDNS or while
reading its answer—it returns without writing a response and does not
increment a response-status class. Once a response status has been written,
that status remains counted even if a subsequent body write fails because the
client disconnected.

Gateway-generated `429`, `503`, the `400` for a bad POST body, the `404` for an
unknown route and the `502` "bad upstream request" carry a short `text/plain` body. The other
gateway-generated errors (`400` for a bad GET parameter, `405`, `413`, `415`,
`504`, and `502` for an unreachable, oversize or non-DoH backend response) have
an empty body.

## Configuration (environment variables)

Gateway:

| Variable | Default | Meaning |
|---|---|---|
| `PORT` | `8080` | Listen address. Surrounding whitespace is trimmed and a blank value uses `:8080`. Only an ASCII decimal integer, optionally preceded by one `+` or `-`, is treated as a numeric port: values from 1–65535 (for example, `+8080`) are normalized to `:PORT`; `0`, negative or out-of-range values, and numeric values too large to parse fall back to `:8080`. Any other trimmed value is treated as a Go listen address (for example, `127.0.0.1:8080`) and is fatal at startup if invalid. |
| `MOSDNS_DOH_URL` | `http://127.0.0.1:8081/dns-query` | Backend; must be an absolute HTTP(S) URL with a hostname and, when specified, a port from 1 to 65535 (an explicit empty port is invalid). The scheme is case-insensitive and normalized to lowercase. Raw whitespace/control characters, user-info (embedded credentials), and all fragments (including an empty trailing `#`) are rejected. A non-empty environment value is validated verbatim rather than trimmed; unset or empty selects the default. The Go gateway and `check-config.sh` enforce the same URL rules. For the bundled MosDNS listener (plain HTTP), use an `http://` URL; `check-config.sh` rejects scheme mismatches. Fatal at startup if malformed. Keep it in sync with the listener in `mosdns.yaml`. |
| `RATE_LIMIT` | `100` | `/dns-query` requests per client per window. Every GET/POST that the limiter admits counts, including ones later answered with another status (for example `400`, `413`, `415`, `503` from the active-request ceiling or queue, or `504`). Requests the limiter refuses (`429`) and requests rejected with `405` do not count. |
| `RATE_WINDOW` | `60s` | Rate-limit window (fixed, clock-aligned windows). |
| `RATE_LIMIT_CLIENTS` | `65536` | Max distinct client keys per window; new clients are denied beyond this until the window rolls over. IPv6 clients are grouped by /64. |
| `MAX_ACTIVE_REQUESTS` | `16` | Hard ceiling on concurrently admitted requests (extra get `503` + `Retry-After: 1`). |
| `MAX_CONCURRENT_REQUESTS` | `8` | Requests actually executing against MosDNS at once (also the size of the backend connection pool, idle and total); the rest queue up to `QUEUE_WAIT`. A slot is released as soon as MosDNS's answer has been read, before it is written to the client, so a slow-reading client does not hold one. If it is set higher than `MAX_ACTIVE_REQUESTS`, a warning is logged at startup: requests are then rejected before they can queue, so `QUEUE_WAIT` never applies. |
| `QUEUE_WAIT` | `100ms` | Max wait for a processing slot, then `503`. |
| `UPSTREAM_TIMEOUT` | `2.5s` | Per-request backend timeout (`504` if response headers do not arrive or a successful `200` body times out; `502` for other invalid upstream responses). A received `4xx`/`5xx` status is preserved if its optional body cannot be read completely. Must stay above MosDNS `servers[0].timeout` (2 s). The server write deadline grows with it — it always covers the body-read + queue + upstream budget plus a 2 s margin, so even a slow POST upload followed by a full queue wait and an upstream timeout still ends in the intended `503`/`504` (see Architecture). |
| `CLIENT_IP_HEADER` | `none` (`X-Forwarded-For` in the shipped Dockerfile) | Set to e.g. `X-Forwarded-For` to trust a reverse proxy's client-IP header: the last entry of the last header value is used; if it is missing or not a valid IP, the socket peer is used. No other header (such as `X-Real-IP`, which clients can set themselves) is trusted. IPv4-mapped IPv6 addresses are normalised to IPv4, and IPv6 clients are rate-limited per /64. Default keys rate limits on the socket peer only (see the note below). |
| `TRUSTED_PROXY_CIDRS` | empty (every peer may set the header) | Comma-separated CIDR list of the proxy peers allowed to set `CLIENT_IP_HEADER`. When set, a header arriving from any other socket peer is ignored and that peer is rate-limited by its own address, so a client that can reach the container directly cannot rotate spoofed addresses to get fresh rate-limit buckets or exhaust the per-window client cap. Example: `TRUSTED_PROXY_CIDRS=10.0.0.0/8,2001:db8::/32`. A non-blank value is fatal at startup if any CIDR is malformed or it contains no actual CIDRs (for example, only commas); a blank value is equivalent to the empty default. The proxy's IPv6 zone identifier (for example `%eth0` on a link-local address) is ignored when matching, so a proxy reached over a zoned address is trusted by its prefix. A warning is logged if it is set while `CLIENT_IP_HEADER` is `none`. |

**Behind a PaaS proxy, set `CLIENT_IP_HEADER`.** With the default (`none`) the
rate limiter sees only the socket peer, which on Koyeb and similar platforms is
typically the platform's own proxy, so every client arriving through the same proxy
address shares one `RATE_LIMIT` bucket (100 requests per minute by default).
The shipped Dockerfile already sets `CLIENT_IP_HEADER=X-Forwarded-For` so each
real client gets its own bucket; set it back to `none` (or remove it) if the
container is not reachable solely through your trusted proxy, because the
header is otherwise spoofable. If the container can be reached both through
the proxy and directly, also set `TRUSTED_PROXY_CIDRS` to the proxy's ranges
so spoofed headers from direct clients are ignored.

Integer variables must be >= 1 and duration variables must be positive Go
durations (`100ms`, `2.5s`). An invalid value is ignored: the default is used
and a warning is logged at startup (`PORT`, `MOSDNS_DOH_URL` and `TRUSTED_PROXY_CIDRS` are the exceptions, see the table).
For safety, startup logs show only the backend host; validation errors never
include the raw URL, so query-string tokens and embedded credentials are not
copied into process logs.

The Dockerfile sets only `MOSDNS_CONFIG` (the entrypoint's own default, repeated for clarity), `MOSDNS_DOH_URL`, `UPSTREAM_TIMEOUT=2.5s`
(pinned because `check-config.sh` ties it to the MosDNS timeout), `CLIENT_IP_HEADER=X-Forwarded-For`
and the runtime tuning values `GOMAXPROCS=1` and `GOMEMLIMIT=160MiB`; everything
else, including `PORT`, `RATE_LIMIT`, `RATE_WINDOW`, `MAX_CONCURRENT_REQUESTS`,
`MAX_ACTIVE_REQUESTS` and `QUEUE_WAIT`, relies on the built-in defaults above
(the image still `EXPOSE`s 8080). The Go runtime values are ordinary environment
variables, so both the gateway and MosDNS inherit them. `GOMEMLIMIT` is a soft
limit on memory managed by each Go runtime, not a hard RSS, process, or
container-memory cap; each Go process applies the setting independently.

Client headers (Cookie, Authorization, ...) are never forwarded upstream; only
`Accept` and, for POST, `Content-Type` are set by the gateway (Go's HTTP client
adds its own `Host`, `User-Agent` and `Content-Length`). The client address is
used only for rate limiting and is not sent to MosDNS, because `mosdns.yaml`
does not use it; `check-config.sh` therefore rejects
`get_user_ip_from_header`. The answer is relayed with hop-by-hop headers (including the legacy
`Proxy-Connection`) removed and `Content-Length` recomputed from the validated body. Backend redirects are
never followed.

## MosDNS configuration

`mosdns.yaml` runs, in order: `readiness` (an `arbitrary` plugin answering
`ready.doh-gateway.invalid IN A 127.0.0.1` for `/readyz`, never cached and never
forwarded), `_edns0_filter_ecs_only`, `cache` (`cache_everything: true`,
`when_hit: _return`), then a `primary` / `secondary` fallback in `main_sequence` with `fast_fallback: 400`
(ms). `primary_fast` races `root.hagezi.org` and `wurzn.hagezi.org`;
`fallback_hagezi` is `juuri.hagezi.org`. Upstreams use pinned `dial_addr` IPs,
so no bootstrap DNS lookup is needed, but those IPs must be updated by hand if
HaGeZi renumbers its endpoints. The first `primary_fast`
upstream (`root.hagezi.org`) is trusted implicitly, and `wurzn.hagezi.org` is
set to `trusted: true` explicitly. MosDNS v4.5.3 trusts only the first
upstream of a `fast_forward` by default and drops non-NOERROR answers
(NXDOMAIN, SERVFAIL) from the others, which would reduce the race to
`root.hagezi.org` for those answers; `check-config.sh` enforces this for
every upstream after the first. The server timeout is 2 s (mirrored by `mosdnsServerTimeout` in
`main.go`). `enable_pipeline` has no effect on DoH upstreams in MosDNS v4.5.3
(it only applies to TCP/DoT) and `max_conns` already defaults to 2 for DoH, so
the file sets neither. `check-config.sh` rejects `enable_pipeline` unless the
upstream uses TCP/DoT and rejects `idle_timeout` for UDP, where MosDNS ignores
it. Supported URL schemes are `udp://`, `tcp://`, `tls://` and `https://` (the
last two are DoT and DoH); other schemes fail validation before startup. The
validator also checks optional fallback fields `stat_length`, `threshold`, and
`always_standby` when present.

Why the EDNS filter and `cache_everything`: MosDNS v4.5.3 only caches "simple"
queries unless `cache_everything` is true, and any EDNS0 OPT record (sent by
nearly every DoH client, including browsers) makes a query non-simple, so the
previous config sent almost every query upstream (~100-170 ms each).
`cache_everything` alone is not enough either, because EDNS padding and
cookies differ per query and are part of the cache key. With
`_edns0_filter_ecs_only` ahead of the cache, repeat queries are answered from
cache in under 1 ms (measured end to end through the gateway).

`check-config.sh` (requires Python 3.8+ with PyYAML; run via
`make check-config`) validates it:

- YAML structure, plugin tags/types, and supported upstream URL schemes,
  authorities and ports (`udp`, `tcp`, `tls`, `https`); upstream URLs and the
  Dockerfile backend URL share one set of URL rules (user-info, fragments, empty
  ports, query strings and percent escapes); unsupported protocols
  and transport-inapplicable `enable_pipeline`/`idle_timeout` settings are
  rejected rather than silently ignored by MosDNS. Duplicate explicit YAML
  mapping keys and malformed fallback tags are rejected; every plugin
  definition must be referenced by the configured server sequence,
  and repeated local-answer/fallback references, duplicate EDNS filters, or
  combinations of both EDNS filters are rejected;
  listener addresses, upstream URLs and the Dockerfile backend URL containing
  raw whitespace or any Unicode control characters are rejected instead of
  being normalized or partially matched; listener addresses also reject empty
  query/fragment delimiters, malformed percent escapes anywhere in a URL,
  and raw semicolons in URL query strings are rejected by static validation
  and gateway startup (rather than being silently discarded during parsing);
  malformed UTF-8 is reported cleanly;
  upstream URLs also reject embedded user-info, all fragments (including an
  empty trailing `#`), and explicit empty ports;
- the entry sequence (`servers[0].exec`) layout: optional local-answer
  (`arbitrary`/`hosts`) and at most one pre-initialized EDNS filter (choose
  `_edns0_filter_no_edns0` or `_edns0_filter_ecs_only`), then a `cache` plugin,
  then a `primary`/`secondary` fallback whose tags are `fast_forward` plugins
  with at least one upstream each (tag names are free); in a `fast_forward`
  with several upstreams, every upstream after the first must be
  `trusted: true`; fallback keys are restricted to the MosDNS v4.5.3 schema,
  and optional `stat_length`/`threshold` values must be nonnegative integers;
- `cache_everything` is true (unless `_edns0_filter_no_edns0` is used) and a
  supported EDNS filter precedes the cache; unknown `_edns0_filter_*` aliases
  are rejected instead of being treated as valid built-ins;
- an `arbitrary` plugin before the cache answers the gateway's
  `readinessProbeName` from `main.go` with exactly one ASCII class `IN` `A`
  `127.0.0.1` record (Unicode lookalikes are rejected); duplicate matching A
  records are rejected because `/readyz` requires exactly one answer RR and no
  authority/additional records;
- exactly one server with exactly one listener, which must use the `http`
  protocol and bind to loopback (an `api.http` listener, if present, must also
  be loopback); IPv6 zone identifiers are accepted only on valid IPv6 literals,
  so `%zone` suffixes on IPv4 addresses and hostnames are rejected. A zone-scoped
  IPv6 loopback listener such as `[::1%lo]:8081` is accepted on every supported
  Python version, because the zone is split off before the address is parsed;
- the Dockerfile's `MOSDNS_DOH_URL` scheme, host, port and path match that
  listener (the listener is plain HTTP, so an `https://` backend is rejected);
  backend user-info, fragments (including an empty `#`), explicit empty ports,
  and raw whitespace/control characters are rejected consistently with the
  gateway's startup validation;
- the timeout chain `fast_fallback < servers[0].timeout < UPSTREAM_TIMEOUT`,
  using `UPSTREAM_TIMEOUT` from the Dockerfile (`<number>ms`, `<number>s`,
  `<number>m` or `<number>h`) or, if unset there, `defaultUpstreamTO` from
  `main.go` (`<n> * time.Millisecond`, `<n> * time.Second`, `<n> * time.Minute`
  or `<n> * time.Hour`). Duration comparisons use exact decimal arithmetic and
  reject values above Go's maximum `time.Duration`; the check fails (rather than
  silently skipping) if neither timeout source can be read.
  `mosdnsServerTimeout` in `main.go` must equal `servers[0].timeout`;
- `get_user_ip_from_header` is not set on the listener (the gateway does not
  send the client address);
- the Go version (major.minor) agrees across `go.mod`, the Dockerfile's
  `gateway-builder` `FROM golang:...` line and every `go-version` in
  `.github/workflows/ci.yml`, and the `mosdns-builder` stage uses Go 1.19.
  This block runs only when `go.mod` is present, and its CI part only when the
  workflow file is present.

`check-config.sh` requires `main.go`, `Dockerfile` and `VERSION` beside the
config. It reads the readiness name, the server timeout, the backend URL, the
UPSTREAM_TIMEOUT default and the image version from them, so a missing file is
an error, never a silently skipped check. When PyYAML includes LibYAML, the
validator uses its C-backed safe loader while retaining the duplicate-key
check; otherwise it falls back to PyYAML's pure-Python safe loader. The same
explicit-key guard is registered on either loader: repeated explicit keys
are rejected, while YAML merge-key overrides remain supported.

The checks are written for the pinned, MosDNS v4.5.3-compatible layout. If
`MOSDNS_VERSION` is overridden at image-build time, review this script for
compatibility with the selected MosDNS release.

## Build and test

```sh
make test                    # gofmt + config checks/tests + entrypoint-test + vet + race tests
                             # requires Python 3.8+ and PyYAML for config checks
make check-config            # validate mosdns.yaml and cross-file consistency only
make check-config-test       # regression tests for the config validator
make entrypoint-test         # supervision test with fake children
make entrypoint-test-busybox # the same under BusyBox ash, the image's shell
make vet                     # go vet only
make build                   # local binary ./doh-gateway
make docker-build            # multi-stage image (MosDNS + gateway)
make run                     # local gateway on :8080 (needs a backend on :8081)
make clean                   # remove ./doh-gateway
```

`test-check-config.sh` runs 74 acceptance/rejection fixtures: 55 MosDNS YAML
fixtures, 14 Dockerfile mutation fixtures, one zone-scoped IPv6 listener and
backend pair, one Go-source timeout mutation and 3 missing-file fixtures (each
required cross-check input removed in turn).
They verify configuration validity and that the backend URL, listener settings,
build version and related cross-file values stay consistent. The timeout
boundary fixtures accept Go's exact maximum `time.Duration`
(`9223372036854.775807ms`) for the Dockerfile override and reject overflow from
both the Dockerfile override and the Go-source default. The runner copies its validator inputs into a
temporary directory and applies each mutation there; it does not edit the
checked-in configuration, Go source, or Dockerfile. Every fixture starts from
pristine copies: the Go-source timeout mutation and the no-`UPSTREAM_TIMEOUT`
Dockerfile are built in their own directories, and the IPv6-zone and
missing-file fixtures copy only unmutated inputs, so one fixture cannot leak a
mutation into another. The 14 Dockerfile mutation
fixtures and one Go-source timeout mutation are static consistency checks: they
do not build an image or invoke the Docker daemon. They run after the 55 YAML
fixtures, so a partial run that stops during YAML validation has not yet checked
the Dockerfile backend URL, version wiring, timeout range or related settings.
The fixtures run sequentially, each invoking the validator as a separate
CLI process. This preserves coverage of the public command-line path but adds
Python startup and YAML-loading overhead; on slower hosts the suite can take
several minutes. Partial fixture output is not a pass: treat the run as complete
only when the final `PASS 74/74 configuration fixtures` summary is printed.
The runner exits non-zero if the number of fixtures it ran differs from
`EXPECTED_FIXTURES` (74), so adding or removing a fixture without updating the
count fails the run.

The local image tag defaults to `mosdns-on-paas:local` (Docker image repository
names must be lowercase). Override it with `make docker-build IMAGE=your-name:tag`.

`test-entrypoint.sh` runs the real `entrypoint.sh` against fake MosDNS and
gateway processes (its cleanup signals only fakes still started by that run).
An interrupt (HUP, INT or TERM) runs the same cleanup as a normal exit, so no
temporary directory or fake child is left behind. The temporary directory is
created under `$TMPDIR` (default `/tmp`); if it cannot be created, the script
exits 1 before it writes anything.
For each scenario it checks both the exit code and that no child it recorded is
still running afterwards: the fake MosDNS and gateway, and the wrapper processes
that stand in for a missing binary. Its exit wait treats zombies as
exited before reaping them. Missing-binary scenarios also require the companion
child to have recorded its PID before verifying the missing-executable
diagnostic and that the started child was stopped. The failing-exec wrappers
wait up to two seconds for that PID record to avoid scheduler races in BusyBox ash;
a timeout exits with a diagnostic instead of leaving a wrapper running indefinitely.
Scenarios include: TERM shutdown exits 0; a
SIGKILLed MosDNS or gateway and a child that exits on its own are detected
(exit 1, the other child stopped); a TERM arriving after a child exit but
before the next supervision poll preserves exit 1; a child that ignores TERM
is KILLed after its grace period; MosDNS exiting while the gateway ignores
TERM still ends in KILL and exit 1; a TERM that arrives during that crash
teardown keeps exit 1; and a missing MosDNS or gateway binary is detected
without leaving the other child running. The eleven scenarios, including five
repeated startup-signal trials, take roughly 30 s.
`make test` runs the entrypoint suite under the host's `sh`; it does not run
BusyBox ash. CI runs `make entrypoint-test-busybox` separately because BusyBox
ash is the image's shell. Run that target locally to check the container shell,
or use `TEST_SHELL=dash sh ./test-entrypoint.sh` to test with dash.

`go test ./...` on its own does not need Python, but it needs Go 1.27 or
newer as declared in `go.mod`. If you want to use only the locally installed Go
toolchain and fail fast instead of allowing an automatic toolchain download,
run `GOTOOLCHAIN=local go test ./...`. Keep the `go.mod` directive unchanged
when testing: checking with an older Go toolchain after lowering the directive
in a disposable copy is only a compatibility check, not verification with the
project's declared build toolchain. Use Go 1.27 or newer for release validation;
do not use the adjusted copy to produce release artifacts. `make test` additionally
needs Python 3.8+ with PyYAML for the configuration checks and a C toolchain
supported by Go's race detector (for example, GCC on Linux). The local
`make test` target does not build a container or require Docker; Docker is
needed only for `make docker-build`.
The optional `make entrypoint-test-busybox` target also requires BusyBox.

`make test` runs the unit tests with `-race`, which covers the
concurrency-sensitive paths (POST buffer pool, per-client limiter, processing
queue, shared readiness probe). Environment-setting helpers have direct
coverage for integer and duration defaults, valid values, non-positive values,
malformed input and overflow, as well as string trimming and fallback behavior.
A malformed socket peer is tested to ensure address parsing returns the invalid
zero address used by the shared rate-limit bucket. The HTTP regression tests
also use real
loopback HTTP/1 connections to verify that a POST declaring fewer than 12 bytes
is rejected with `400` before any body byte arrives, closes the connection and
releases its active slot. The socket-level regression declares
`Content-Length: 11` and withholds the body, so it verifies that rejection is
header-driven rather than caused by a body-read timeout. A separate
unknown-length POST test keeps the streaming short-body check covered. A
separate HTTP/1 socket test sends a valid GET query with a declared but
intentionally unsent body and makes the backend take longer than the server's
read timeout; it verifies that the answer is still relayed and the connection
closes without draining the body. The tests also verify that unread request
bodies on other early rejections cause the connection to close instead of being
drained. Further unit tests pin behavior the README documents: a failed
`/readyz` verdict is cached for at most 1 s even when the success TTL is longer
(the test ages the cached verdict instead of sleeping); a readiness answer must
be exactly the local `A 127.0.0.1` record (wrong type, wrong class, a question
that is not echoed, an owner label longer than the message, a forward or
truncated compression pointer, or a reserved label type is rejected); Base64URL
text of length 4n+1 is never a DoH GET parameter; and `Retry-After` is whole
seconds of 1 or more at window boundaries, including for a clock before the Unix
epoch. CI
(`.github/workflows/ci.yml`) runs `make test`, the entrypoint test again under
BusyBox ash, and a full Buildx image
build (GitHub Actions layer cache, no push, image tag `mosdns-on-paas:ci`)
followed by a smoke test of the built image. It starts the container, waits for
`/readyz`, checks `/healthz`, sends a DoH query for the local readiness name
(the same QNAME/QTYPE/QCLASS as the runtime probe; CI uses transaction ID 0,
while runtime probes use incrementing IDs), checks a `404` and the `build_info`
version, and verifies with Python's `time.monotonic_ns()` timer that
`docker stop` finishes in less than 10 s. No public upstream is contacted.
It runs on every push to `main` and every pull request, has read-only
repository permissions and cancels a run that a newer push to the same ref
supersedes.

Optional hard throughput gate: `REQUIRE_5000_RPS=1 go test -run TestFiveThousandRPSTarget`
(it drives the gateway with as many concurrent workers as the default
`MAX_ACTIVE_REQUESTS`, because more in-flight requests than that are rejected
with `503` by design).
Sustained-load benchmark: `go test -run ^$ -bench BenchmarkGatewayParallelPOST -benchmem` (reports ns/op and allocations; it is not a rate gate). It is served through `newHTTPServer`, the same server configuration `main` runs. The benchmark uses a fixed worker count no larger than the gateway's active-request limit and drains each response body so HTTP keep-alive reuse is measured rather than accidentally disabled. Its test-only rate limit is set above practical benchmark volume, and its `QueueWait` is raised to 5 s so the 16 workers (sharing 8 processing slots) queue instead of being rejected with `503` on a slow host. The gate and the benchmark share one sender, `runPOSTWorkers` in `throughput_test.go`, so both exercise the same request path.

Docker build arguments (all have defaults in the Dockerfile). The builder
stages run on `$BUILDPLATFORM` and cross-compile for `TARGETARCH` (GOARM is
set only for 32-bit arm), so `docker buildx build --platform
linux/amd64,linux/arm64 .` does not run Go under emulation. The base images
(`golang:1.19.13-bookworm` for MosDNS, `golang:1.27.4-bookworm` for the gateway,
`alpine:3.25.1` for the runtime) are written literally in the `FROM` lines,
each pinned by multi-arch digest. They are not build arguments because
Dependabot cannot read ARG-templated `FROM` lines. `.github/dependabot.yml`
proposes digest and patch updates weekly; for `golang` it ignores minor and
major bumps, which keeps the MosDNS builder on Go 1.19 and leaves gateway Go
minor upgrades to a manual change of the `FROM` line, `go.mod` and `ci.yml`
together. CI's `go-version: "1.27"` follows the latest patch in that minor
line, while the Docker gateway-builder image is pinned to `1.27.4`. The
validator checks major.minor agreement rather than patch equality, so CI can
exercise a later Go 1.27 patch before the Docker image pin is deliberately
updated.

| Argument | Default | Notes |
|---|---|---|
| `MOSDNS_VERSION` | `v4.5.3` | MosDNS tag to build. |
| `MOSDNS_COMMIT` | commit of `v4.5.3` | Mandatory full SHA. The build fails before cloning if it is empty, and after cloning if the tag resolves to a different commit. |
| `GATEWAY_VERSION` | the `VERSION` file (mirrored as the Dockerfile's literal `ARG GATEWAY_VERSION` default) | Optional override for `main.version` and the image `version` label. The literal default keeps plain `docker build` (Koyeb, CI) labels correct; `check-config.sh` fails if it drifts from `VERSION`. |
| `BUILD_DATE` | `unknown` | Image `created` label. |

`make docker-build` passes `BUILD_DATE`; the checked Dockerfile
`GATEWAY_VERSION` default supplies the gateway and image version.

## Deployment

- The image exposes port `8080`; the gateway listens on `PORT` (default
  `8080`). Run it behind a TLS-terminating platform proxy; the image itself
  serves plain HTTP.
- Use `GET /readyz` as the HTTP health check: it checks the gateway and
  MosDNS but not the public upstreams, so an upstream outage does not make
  the platform restart the instance (platforms such as Koyeb restart an
  instance after repeated failed checks). `/healthz` only shows that the gateway process is up.
- Keep `CLIENT_IP_HEADER=X-Forwarded-For` (the image default) only when the
  container is reachable solely through your trusted proxy; otherwise set it to
  `none`. If the container can be reached both through the proxy and directly,
  also set `TRUSTED_PROXY_CIDRS` to the proxy's ranges so spoofed headers from
  direct clients are ignored.
- Restrict `/metrics` at the platform edge if it should not be public.
- The container runs as the unprivileged user `app`.

## Repository automation

- `.github/workflows/ci.yml` — described under *Build and test* above. It does
  not cache Go modules (the project has no dependencies and no `go.sum`).
- `.github/dependabot.yml` — weekly update PRs for the Dockerfile base images
  (digests and patch releases; no golang minor/major bumps) and the GitHub
  Actions versions.
- `.github/workflows/Keep-Alive.yml` — twice-monthly keep-alive commits, guarded
  so the job only writes to `anT0ny54/Mosdns-on-PaaS`, including on manual runs.

## Version

The gateway version lives in `VERSION` (currently 0.5.24); the Dockerfile
reads it during the build (plain `docker build`, as Koyeb does, gets it too)
and injects it with `-ldflags -X main.version=...`. The top-level
`ARG GATEWAY_VERSION` default mirrors `VERSION` so the image's
`org.opencontainers.image.version` label is correct even without a build-arg;
`check-config.sh` fails if the two ever disagree. The MosDNS version and its
commit pin are set in the Dockerfile (`ARG MOSDNS_VERSION`, `ARG
MOSDNS_COMMIT`). To bump the gateway version, update `VERSION` and the
Dockerfile's top-level `ARG GATEWAY_VERSION` default together;
`check-config.sh` fails if the two disagree. Release notes are in [`CHANGELOG.md`](CHANGELOG.md).

## 🔗 Related projects (not part of this repository)

The services below are maintained separately and are **not** part of this repository, its build pipeline, or its release cycle. They are listed here for convenience only.

### 🌐 Free DNS Services

High-performance DNS utilizing HaGeZi Blocklists (Multi Pro + TIF).

| Blocklist | DNS-over-HTTPS (DoH) |
| :--- | :--- |
| Multi Pro + TIF | `https://freedns.koyeb.app/dns-query` (Recommended) |
| Multi Pro + TIF | `https://dns.mydoh.workers.dev/dns-query` (Recommended) |
| Multi Pro + TIF | `https://dns-pi.vercel.app/api/doh/dns-query` (Recommended) |
| Multi Pro + TIF | `https://dnssix.netlify.app/api/doh/dns-query` |
| Multi Pro + TIF | `https://dns-93aca.containers.snapdeploy.app/dns-query` |
| Multi Pro + TIF | `https://doh-93aca.containers.snapdeploy.app/dns-query` |

### ⚡ Bandwidth Hero Server

A lightweight image optimization proxy designed to slash bandwidth usage and accelerate web browsing.

Bandwidth Hero Server fetches remote images, compresses them on the fly, and delivers optimized versions to the client. This significantly reduces data consumption while improving page load performance.

🖥️ **Live Demo:** [Bandwidth Hero](https://bhserv.netlify.app/).

## Supporting the Project

If you find this project useful, donations are appreciated:

- **Bitcoin**: `1HntwKxyqGCfnSGvGLMUTRAqLnTvLarAQP`

## License

The gateway and other repository-owned project files are licensed under the
MIT License; see [`LICENSE`](LICENSE). The bundled MosDNS source retains its
own upstream license, which is included separately in the container image at
`/usr/share/licenses/mosdns/LICENSE`. The repository's MIT license is included
at `/usr/share/licenses/doh-gateway/LICENSE`.
