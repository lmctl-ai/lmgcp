# Retained agent VM

Put the built `lmgcp` and a compatible `lmscript` on PATH. The built-in fake lasts for one invocation. For a real run, configure Google Application Default Credentials, export `LMGCP_PROJECT`, and opt in with `LMGCP_LIVE=1`. Organization policy must allow ephemeral external IPv4 and metadata SSH keys.

```sh
lmscript recipes/agent-vm/agent-vm.lms --action create --zone "$LMGCP_ZONE" \
  --name "$LMGCP_VM_NAME" --ssh-user "$LMGCP_VM_SSH_USER" \
  --ssh-key-file "$LMGCP_VM_SSH_KEY_FILE" --startup-file "$LMGCP_VM_STARTUP_FILE"
```

Set `--action` to `status`, `start`, `stop`, or `delete` in later invocations with the same project, zone, and name. Run with `--help` for flags. Every flag also has an environment default. Optional machine, image, and disk settings use `LMGCP_VM_MACHINE`, `LMGCP_VM_IMAGE`, and `LMGCP_VM_DISK_GB`.

Spot is the default. Pass `--kind normal` for a standard VM, or set `LMGCP_VM_KIND`. To use an existing VPC, pass `--network NETWORK --subnet SUBNET` (or set `LMGCP_VM_NETWORK` and `LMGCP_VM_SUBNET`). Use names, not URLs; the subnet must belong to that network in the VM's region. The default is the project's default network. Set `--labels key=value,other=value` (`LMGCP_VM_LABELS`) at creation; `lmgcp_` keys are reserved. SSH uses the VPC's existing firewall rules.

Both VM kinds and their disks survive exit and sweep. Stopping can release the external IP; the boot disk continues to accrue charges. Delete the VM when finished to remove its boot disk. Hourly and monthly prices are estimates for us-central1 and exclude other charges, including external IPv4.

Create with an existing recipe-owned name reports the VM without reconfiguring it. If an outcome is unknown, check `--action status` using the same project, zone, and name. Start, stop, and delete require the recipe's creation marker in addition to the lmgcp keep and run labels. The mutation uses the checked VM's instance ID, not its reusable name. Older VMs without this recipe marker and VMs created by other tools are not adopted; manage those separately.

The startup script installs a five-minute idle check. Typing on local, SSH, or browser terminals counts as activity; output from an idle agent window does not. Before an idle stop, open terminals receive a five-minute warning. Typing cancels the warning. `test-idle.sh` exercises the timer without a VM.

The startup script is limited to 256 KiB. Keep literal credentials out of startup metadata and obtain them at runtime if the VM needs them.
