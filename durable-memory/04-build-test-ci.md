# 04 — Build, Test, Release & Versions

## Local Build & Verification Gate

By user decision, **local build and `./test.sh` are the verification gate**; no CI runs.

```bash
# Stamp version (or pass explicit X.Y.Z), build binary, and regenerate embedded schema if signatures changed:
./scripts/stamp-version.sh 0.2.0
CGO_ENABLED=0 go build -o bin/lmgcp ./cmd/lmgcp
python3 scripts/gen-schema.py ./bin/lmgcp schema/lmgcp.dsl.json
CGO_ENABLED=0 go build -o bin/lmgcp ./cmd/lmgcp

# Run the full offline verification suite:
./test.sh
```

> **Go Module Note**: Do not add unused blank imports of `cloud.google.com/go/*` subpackages and run `go mod tidy`; `go.mod` and `go.sum` pin the exact required Google Cloud Go SDK packages (`cloud.google.com/go/auth`, `cloud.google.com/go/compute/metadata`, `google.golang.org/api`).

## What `./test.sh` Verifies

1. Executable existence and Linux Rule 14 linkage (`CGO_ENABLED=0` static Go binary / glibc allowlist, zero GPL/LGPL libraries).
2. CLI contracts: `--version`, `--help`, `--notices`, `--lmcode-schema`, `--lmcode-schema --json`, `--lmcode-signatures`, `--lmcode-signatures --without-std`, and `--sweep`.
3. Schema & signature parity:
   - `lmscript --lmcode-signatures --without-std schema/lmgcp.dsl.json` matches `./bin/lmgcp --lmcode-signatures --without-std` (301 host signatures).
   - `lmscript --lmcode-signatures schema/lmgcp.dsl.json` matches `./bin/lmgcp --lmcode-signatures` (527 total signatures).
   - `./bin/lmgcp --lmcode-schema --json` is byte-identical to `schema/lmgcp.dsl.json`.
4. Error & memory budget exit codes:
   - Invalid CLI flags exit `2`.
   - Invalid `LMGCP_MAX_MEMORY_MB` values (`""`, `0`, `-5`, `abc`) exit `2` and name `LMGCP_MAX_MEMORY_MB` on `stderr`.
   - Corrupt `.dslb` bytecode exits `3` with `LOAD_BAD_BYTECODE`.
   - Exceeding `LMGCP_MAX_MEMORY_MB` exits `3` with `LMGCP_MAX_MEMORY_MB` on `stderr` and `RUN_HOST` JSON on `stdout`.
5. Go unit tests: `go test ./internal/safety ./internal/host`.
6. All 40 `.lms` examples in `examples/*.lms` execute cleanly against the in-process fake GCP server, print `ok ...` and `estimated cost: $0.00xx` (or `$0.00`), write `build/evidence/live-cost-<example>.json`, and produce valid PNGs (`89504e47` magic bytes) in `docs/images/`.
7. All 40 `lmcloud` OpenTofu equivalents in `compare/<example>/` (`main.tf` + `<example>.lms`), `compare/RESULTS.md`, and `./compare/run.sh 04_gcs_bucket_lifecycle_ephemeral` pass.

## Release (local, the normal way)

Releases are built and tested on the release machine, not in CI (owner, 2026-12-31). The `ci` workflow is disabled and stays disabled.

1. Set `VERSION` and `cmd/lmgcp/VERSION`, add a `## vX.Y.Z` section to `CHANGELOG.md`, and push to `main`.
2. `scripts/release-local.sh [REF]` builds the five files from a clean worktree of REF with the workflow's flags and names, vets each target, checks the macOS arm64 ad-hoc signature, runs `go test ./...` and `./test.sh` on linux-x64, and writes `SHA256SUMS`. Files go to `~/.cache/lmgcp-release/vX.Y.Z/dist`. It needs Go, `lmscript` and `gh`.
3. `scripts/release-local.sh --publish [REF]` does the same, then tags, pushes the tag and creates the GitHub release with the changelog section as notes. It refuses an existing release.
4. Check as a user: download into an empty directory, `sha256sum -c SHA256SUMS`, `--version`, `gcp describe compute instances.insert`, and a `gcp --dry-run call`.

The script runs only linux-x64. It runs `--version` for linux-arm64 if `qemu-aarch64-static` is installed. macOS and Windows files are cross-compiled and not run; say so in the release report, or run them on such a machine.

For v0.2.0, linux-arm64 also passed the Go tests of `operations`, `safety`, `host` and `gcp` under qemu in a container.

## The disabled workflow (`.github/workflows/ci.yml`)

Kept for reference. If enabled, a push to `main` releases `v<MAJOR.MINOR of VERSION>.<run number>`, a manual dispatch on a `v*` tag releases that version, and a tag push alone starts nothing. It builds natively on five runners and runs `./test.sh` on each, which the local release does not.

## Versions Released

- **`v0.1.1`**: Initial `lmgcp` host, 16-domain fake GCP server, safety guardrails, and first 26 examples.
- **`v0.1.2`**: Added `RunLedger` price table, per-example cost cap enforcement (`$0.05` default / `$0.25` hard ceiling), `estimated cost: $0.00xx` output, and README cost notes.
- **`v0.1.4`**: Expanded gallery to 40 `.lms` cloud stories and updated `schema/lmgcp.dsl.json` to omit built-in `lmcode_std_v1` definitions for `lmscript >= 0.2.420`.
- **`v0.1.6`**: Added all 40 `lmcloud` (OpenTofu) equivalents under `compare/`, `compare/run.sh` (portable to macOS Bash 3.2 and BSD userland), `compare/RESULTS.md`, and KMS ledger cleanup in `CleanupLedger()`.

- **`v0.1.7` .. `v0.1.30`**: releases made by pushes to `main`.
- **`v0.2.0`**: General `lmgcp gcp call`, retained Spot VMs with `recipes/agent-vm`, live sweep fixes. See [`CHANGELOG.md`](../CHANGELOG.md).

## Host flag cutover

Only `--lmcode FILE` is accepted for program invocation; retired flag spellings, including priority selectors, are refused before opening a file. The full gate checks exact schema bytes, signatures, strict invocation manifest validation, result framing, and retired-option refusal in a scratch HOME. SDK pin `06cd9ae991d90fea9ad38f3b071da646c76832f4` is recorded in `sdk.lock`; compiler selection checks emitted capability. The comparison recipes use `run_lmcode` and no longer save bytecode artifacts. OpenTofu comparisons are explicitly skipped when the separate `lmcloud` host lacks current schema discovery.
