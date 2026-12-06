# Changelog

## 0.5.22 - 2026-12-07

Maintenance pass: a regression fix, one redundant-code removal, and a full
re-verification. No change in gateway behavior, configuration defaults, or
the published image contents. The version stays at 0.5.22.

### Fixed
- `.gitignore` no longer lost its `.env` rule. The previous maintenance pass
  removed a duplicate `.env` line but also left the "Local environment
  overrides" heading without any entry, so local secret files could be
  committed. `.env` is ignored again (`.dockerignore` already excluded it).

### Changed
- `copyResponseHeaders` drops a redundant nil-map check. Reading a nil map
  returns false in Go, so `connectionTokens[...]` is used directly.

### Verification
- Full toolchain run with Go 1.27.4, the version `go.mod` declares. The
  previous pass used Go 1.26.8 with the `go` directive lowered in a scratch
  copy, so this run replaces that compatibility-only check.
- `gofmt -l .` is clean; `go vet ./...` and `go test -race -count=1 ./...`
  pass.
- `check-config.sh` passes and all 66 `test-check-config.sh` fixtures pass.
- `test-entrypoint.sh` passes under `sh` (dash) and under BusyBox ash.
- The `BenchmarkGatewayParallelPOST` allocation count is unchanged (198
  allocs/op). Most of these come from the benchmark's `net/http` client and
  server rather than from gateway code.
- Not run: `docker build` and the CI container smoke test, because no Docker
  daemon is available in this environment. CI runs both on push.
