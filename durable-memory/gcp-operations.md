# Google operations

`lmgcp gcp` serves the generic JSON API; the existing typed and `cloud` schemas and execution rules are unchanged. We use pinned Google discovery JSON rather than reflecting on generated Go clients because discovery supplies the canonical method names, HTTP routes and parameter placement without linking more SDK clients.

## Catalog and request shape

The compact embedded catalog is generated from the `google.golang.org/api` version in `go.mod`. It contains Compute v1, Service Usage v1, Cloud Resource Manager v3, IAM v1, Cloud Billing v1, Billing Budgets v1, Monitoring v3 and Logging v2. After an SDK upgrade run `python3 scripts/gen-gcp-operations.py`; `./test.sh` checks catalog parity with the pin. `services` lists callable names and their service version/revision. `describe` shows the verb, path, fields, pagination, request ID support and any refusal, even for a cataloged operation that cannot be called.

Use Google parameter names at the top level: path and query values are separate from `body`, the Google JSON request object. A method with a discovery request type expects a `body` object (use `{}` for an empty request). `project` path parameters default to `LMGCP_PROJECT`; resource names such as `parent` and `name` are not guessed. `PARAMS -` reads at most 2 MiB on stdin. Dry checks cover the envelope, path/query field names and types, body presence, pagination/wait capability and mutation request IDs; Google still validates the nested resource body. Media and credential-returning schemas are refused; the latter can include methods that expose only part of a credential schema in practice. Arbitrary application content (for example logs) is not a safe place to keep secrets.

## Safety and results

`--dry-run`, `{"dry_run":true}` and a dry lmcode invocation do not construct a transport or load credentials. Calls to Google require `--live` on this subcommand, and use Application Default Credentials, including `GOOGLE_APPLICATION_CREDENTIALS`. `LMGCP_LIVE` alone never enables this surface. Non-live reads may use `LMGCP_ENDPOINT` with a loopback HTTP origin, with neither credentials nor redirects. Live API URLs come from the pinned service, not from params, redirects or operation self-links. Do not turn on Google SDK debug logging. TLS is used for live API requests.

The read policy is GET/HEAD plus exact reviewed POST exceptions such as `logging entries.list`, `monitoring projects.timeSeries.query` and selected IAM policy queries. Other methods require both `--live` and `--allow-mutations`. Where discovery advertises `requestId`, a nonzero caller UUID is mandatory for mutations, even in dry validation. Persist the ID for the intended action and reuse it if retrying; do not create a fresh ID after an ambiguous result without reconciling the original request. Transient reads and mutations carrying that same ID can retry at most twice, with a 20 s per-attempt budget and backoff. Mutations without an ID are not retried. The generic API does **not** use the typed cost cap or recovery ledger and does not clean up resources for you.

The envelope has `ok`, `data` and optionally `error` (`code`, `status`, `provider_code`, `request_id`, `message`), `next_page`, `dry_run` or `operation`. Google's error reasons take precedence over generic status names, e.g. `ZONE_RESOURCE_POOL_EXHAUSTED` and `SERVICE_DISABLED`. Errors and returned strings use the host redactor; known credential fields are suppressed. A real HTTP error is not replaced by a timeout just because backoff exhausted the remaining budget.

- A single page preserves the provider response and promotes its `nextPageToken` to `next_page`. Pass it back as `pageToken` in the query or under `body` where discovery places it. `{"all_pages":true}` merges the documented collection fields, including Compute's per-scope aggregated maps, strips the drained cursor, keeps first-page metadata and stops on a repeated cursor or limit. Limits: 16 MiB per response, 64 MiB and 1000 pages for aggregation.
- `{"wait":true,"timeout_seconds":180}` polls the Compute zone, region or global `operations.get`, or the service's named Google LRO getter when available. Polls use the same pinned service and do not follow links. A terminal operation error becomes `ok:false` with its latest operation data and name; a deadline also returns the last operation so it can be checked later. `timeout_seconds` covers API attempts, backoffs and polling (default 120; maximum 3600). Do not combine `wait` with `all_pages`.

## LMScript

Use the separate `schema/gcp-operations.dsl.json`, also served by `lmgcp gcp --lmcode-schema --json`. In `_lmcode_`, `gcp.call(service, operation, params, options)` takes JSON **strings** and returns a JSON string. Return it through `lmcode_return_put` and parse it in LMScript. Invoke the program with `command:["lmgcp","gcp","--lmcode","$DSLFILE"]` (insert `--live`, and for mutations `--allow-mutations`, before `--lmcode`). Always check both the host invocation result and the call's `ok` field.

Verification uses only loopback fixtures and credential-free discovery and dry runs. No live Google request was made.
