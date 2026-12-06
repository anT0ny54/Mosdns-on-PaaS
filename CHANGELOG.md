# Changelog

## 0.5.21

Review pass, 2026-12-07. Version unchanged: `VERSION` and the Dockerfile
`GATEWAY_VERSION` default are not modified.

### Review scope
- Read all 23 project files in full before judging: Go sources and tests
  (`main.go`, `main_test.go`, `main_regression_test.go`, `throughput_test.go`),
  shell scripts and their tests (`check-config.sh`, `test-check-config.sh`,
  `entrypoint.sh`, `test-entrypoint.sh`), `Dockerfile`, `Makefile`,
  `mosdns.yaml`, both GitHub workflows, Dependabot settings, `README.md`,
  `CHANGELOG.md`, `LICENSE`, `VERSION`, `go.mod`, `keep-alive.txt`, and the
  ignore and attribute files.
- Dead and redundant code: a static scan of all Go files found every top-level
  identifier and test helper referenced at least once outside its declaration,
  and every import used. Nothing was removed.
- Conflicts: the README's documented values (timeout budgets, status codes,
  defaults, metric names, fixture counts, shutdown and grace periods) were
  checked against `main.go`, `mosdns.yaml`, the Dockerfile, `entrypoint.sh`, the
  Makefile and CI. No contradictions were found.
- Bugs: none found in the Go code, shell scripts, or configuration. The previous
  review's edits (`COPY *.go` in the gateway builder, the 2 s queue wait in
  `TestProcessingConcurrencyQueues`, and the relocated doc comments in
  `main_regression_test.go`) are present and were re-checked.
- Optimizations: none applied. The hot paths already avoid per-request
  allocation where it matters (pooled DNS buffers, allocation-free GET
  validation, pre-computed readiness labels), and the remaining costs are
  deliberate (exact-size body copies that keep pooled memory away from the
  transport, and one `sleep` per supervision tick for signal responsiveness).

### Changed files
- `README.md`: the Architecture bullet for `doh-gateway` had one over-long line
  and an uneven wrap. It is rewrapped as one paragraph. The wording is unchanged.
- `CHANGELOG.md`: rewritten to contain only this release's log.

### Verified
- `check-config.sh mosdns.yaml` passes.
- `test-check-config.sh` passes all 65 fixtures (53 YAML, 12 Dockerfile).
- `test-entrypoint.sh` passes under POSIX `dash`, all nine supervision scenarios
  (about 27 s).

### Not verified in this environment
- `go build`, `gofmt`, `go vet` and `go test -race`: no Go toolchain is
  installed and network access is unavailable. No Go code was changed in this
  pass. Run `make test` before release.
- `make entrypoint-test-busybox` (BusyBox is not installed), the Docker image
  build and the container smoke test (Docker is not installed).
