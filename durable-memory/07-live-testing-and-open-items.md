# 07 — Live Testing Procedure & Open Items

## Live-Test Procedure ([`docs/LIVE_TESTING.md`](../docs/LIVE_TESTING.md))

Full step-by-step instructions for running `lmgcp` against a real non-production GCP sandbox project are documented in [`docs/LIVE_TESTING.md`](../docs/LIVE_TESTING.md) and [`README.md`](../README.md):

1. **Authenticate & opt in**: Verify Application Default Credentials (`gcloud auth application-default print-access-token >/dev/null`) and export `LMGCP_PROJECT`, `LMGCP_REGION=us-central1`, `LMGCP_ZONE=us-central1-a`, and `LMGCP_LIVE=1`.
2. **Phase 1 — Read-only smoke tests (`$0.00`)**: Run read-only examples (`01`, `02`, `03`, `08`, `38`) first to confirm ADC connectivity and masked project output with zero mutations.
3. **Phase 2 — Guarded ephemeral write & teardown tests**: Run individual mutating examples (`04`, `05`, `13`, `40`) to verify `lmgcp_` / `lmgcp-` prefix creation, `lmgcp_test` labeling, `RunLedger` cost-cap enforcement, and LIFO `gcp.cleanup_ledger()` teardown.
4. **Phase 3 — Side-by-side `lmcloud` comparison**: Run `./compare/run.sh <example>` to compare native `lmgcp` execution against `lmcloud` (`hashicorp/google` provider) on the same project.
5. **Post-run sweeper check**: Run `./bin/lmgcp --sweep --older-than-hours 0` (and `--delete` if needed) to verify `0` leftover `lmgcp_*` resources, then `unset LMGCP_LIVE LMGCP_PROJECT`.

## Verified live on 2026-12-31

`lmgcp gcp call`, retained Spot VMs with `recipes/agent-vm`, and the fixes to the live sweep.

## Genuinely Open Items

1. **Examples not yet recorded live**: the 40 examples and 40 `compare/` equivalents are verified offline against the in-process fake server and the OpenTofu lifecycle.
2. **Live cost calibration**: per-example figures in `README.md`, `build/evidence/live-cost-*.json` and `compare/RESULTS.md` are estimates from the price table, not measured against billing.
3. **Live `hashicorp/google` provider run in `compare/run.sh`**: the offline comparison checks `main.tf` and runs the OpenTofu lifecycle with `terraform_data`; `apply` against Google Cloud has not been recorded.
