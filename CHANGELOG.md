# Changelog

## v0.2.0

- **Call Google APIs directly**: `lmgcp gcp call SERVICE OPERATION` covers 1,540 operations of Compute Engine, Service Usage, Resource Manager, IAM, Billing, Budgets, Monitoring and Logging. `gcp services` and `gcp describe` show what is there, `--dry-run` checks a call without credentials. Calls to Google need `--live`, and changes also `--allow-mutations`. Secret values in responses are withheld.
- **Spot VMs that stay**: `compute_create_spot_vm` and `recipes/agent-vm` keep a VM and its disk across runs, with status, start, stop and delete. The recipe's startup script powers an idle VM off. Delete the VM to stop paying for its disk. These calls are not covered by the cleanup at the end of a run.
- **Live sweep**: fixes to `--sweep` against Google Cloud.

Generic `gcp call` changes are not tracked by the cost cap or cleanup ledger.
