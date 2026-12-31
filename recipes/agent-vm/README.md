# Retained Spot VM

Put the built `lmgcp` and a compatible `lmscript` on PATH. For a real run, configure Google Application Default Credentials, export `LMGCP_PROJECT`, and opt in with `LMGCP_LIVE=1`. The project needs a default VPC, and organization policy must allow ephemeral external IPv4 and metadata SSH keys. The built-in fake lasts for one invocation.

```sh
lmscript recipes/agent-vm/agent-vm.lms --action create --zone "$LMGCP_ZONE" \
  --name "$LMGCP_VM_NAME" --ssh-user "$LMGCP_VM_SSH_USER" \
  --ssh-key-file "$LMGCP_VM_SSH_KEY_FILE" --startup-file "$LMGCP_VM_STARTUP_FILE"
```

Set `--action` to `status`, `start`, `stop`, or `delete` in later invocations with the same project, zone, and name. Run with `--help` for flags. Every flag also has an environment default. Optional machine, image, and disk settings use `LMGCP_VM_MACHINE`, `LMGCP_VM_IMAGE`, and `LMGCP_VM_DISK_GB`.

The Spot VM and its disk survive exit and sweep. Stopping can release the external IP and the boot disk continues to accrue charges. Delete the VM when finished to remove its boot disk. The printed hourly and monthly rates are estimates for us-central1 and exclude other charges such as external IPv4. SSH access uses the VPC's existing firewall rules.

A create request for an existing name reports that VM. If lmgcp reports an unknown outcome after an interrupted mutation, use `--action status` with the same project, zone, and name. Start, stop, and delete across runs require a Spot VM with both the keep marker and an lmgcp run label.

The startup script is limited to 256 KiB. Keep literal credentials out of startup metadata and obtain them at runtime if the VM needs them.
