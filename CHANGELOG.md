# Changelog

## 0.5.24 - 2026-12-26

Audit and cleanup pass. The version stays at 0.5.24. Gateway behavior, HTTP
status codes, the MosDNS configuration, the image contents and every
environment default are unchanged.

### Removed
- `main.go`: the unreachable `seconds < 1` clamp in `secondsToWindowEnd`. The
  time left in a rate-limit window is always between 1 ns and the full window,
  so the rounded value is never below 1.

### Fixed
- `test-check-config.sh`: the Go-source timeout mutation overwrote the shared
  `main.go` copy, so the IPv6-zone and missing-file fixtures ran against a
  mutated file. The mutation now lives in its own directory, and the shared
  inputs stay pristine.
- `main.go`: the `clientIP` comment implied that a direct client cannot spoof the
  forwarded-address header. That holds only when `TRUSTED_PROXY_CIDRS` is set,
  which the shipped image does not set. The comment now states the default.

### Tests
- Added regression tests for the 1 s failure cache of `/readyz`; the readiness
  answer rules (type, class, echoed question, owner labels and compression
  pointers, reserved label types); rejection of 4n+1 Base64URL lengths in DoH
  GET parameters; and `Retry-After` boundaries, including a negative clock.

### Documentation
- `README.md`: describes the fixture isolation and the new test coverage.

### Modified in this pass
- `throughput_test.go`: the 5,000 RPS gate and `BenchmarkGatewayParallelPOST` each
  had their own copy of the parallel POST worker loop. Both now use one
  `runPOSTWorkers` helper. Test code only; the shipped binary is unchanged.
- `README.md`: notes that the gate and the benchmark share that sender.

### Review
- All 23 project files were read in full. The version stays at 0.5.24.
- Passing: `test-check-config.sh` (74/74 fixtures); `test-entrypoint.sh` under
  `sh` (dash), all 11 scenarios; and a fuzz pass of 40 malformed `mosdns.yaml`
  shapes through `check-config.sh`, with no Python tracebacks.
- Not run here: the Go suite (`gofmt`, `go vet`, `go test -race`), the BusyBox
  entrypoint job and the Docker build. The sandbox had no Go toolchain, Docker
  or network access, so run `make test` and CI before tagging.
- No dead code, conflicting documentation or runtime defect was found beyond the
  item above.
