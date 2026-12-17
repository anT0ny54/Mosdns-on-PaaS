# Changelog

## 0.5.23 - 2026-12-18

Review pass on 0.5.23. The version is unchanged. Gateway behavior, HTTP status
codes, the MosDNS configuration and the image contents are unchanged.

### Fixed
- `test-entrypoint.sh`: a failed `mktemp` no longer lets the script continue.
  With the temporary directory path empty, the fake children and their PID and
  mode files were written to the filesystem root (`/`). The script now exits 1
  before writing anything. The temporary directory is created under
  `${TMPDIR:-/tmp}`, matching `test-check-config.sh`, and a failed resolution of
  the script directory also exits 1.

### Documentation
- `README.md`: the entrypoint test section documents the temporary-directory
  location and the early exit on failure.

### Verification
- `sh ./test-check-config.sh`: `PASS 70/70 configuration fixtures`.
- `sh ./test-entrypoint.sh` (dash): 23 checks ok, exit status 0, no temporary
  directories left.
- Failure injection: `TMPDIR` pointing at a missing directory. The script exits 1
  with a diagnostic, and no fixture file is created in `/`.
- Not run in this environment: the Go toolchain is not installed, so `gofmt`,
  `go vet`, `go test -race` and the Docker build were not executed. No Go file
  was changed in this pass. The BusyBox ash entrypoint test was not run because
  BusyBox is not installed here.
