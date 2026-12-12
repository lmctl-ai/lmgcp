# lmgcp agent guide

lmgcp is a Go host for lmscript that drives a curated set of Google Cloud services, fake by default (live mode needs `LMGCP_LIVE=1`).

- Start with `durable-memory/index.md` (architecture, safety and cost model, schema, build/test/CI, open items).
- Build and verify: `./test.sh` (full gate) and `go test ./...`.
- Never commit secrets or credentials; CI uses no cloud credentials.
- Keep durable-memory chapters Markdown only, one h1 each, no emoji, no transcripts.

## Relationships

```repo-map
repo: lmctl-ai/lmgcp
depends_on: lmctl-ai/lmcloud, lmctl-ai/lmcode-go
```
