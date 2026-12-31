# Retained agent VM

Put the built `lmgcp` and a compatible `lmscript` on PATH. The built-in fake lasts for one invocation. For a real run, configure Google Application Default Credentials, export `LMGCP_PROJECT`, and opt in with `LMGCP_LIVE=1`. Organization policy must allow ephemeral external IPv4 and metadata SSH keys.

```sh
lmscript recipes/agent-vm/agent-vm.lms --action create --zone "$LMGCP_ZONE" \
  --name "$LMGCP_VM_NAME" --ssh-user "$LMGCP_VM_SSH_USER" \
  --ssh-key-file "$LMGCP_VM_SSH_KEY_FILE" --startup-file "$LMGCP_VM_STARTUP_FILE"
```

Set `--action` to `status`, `start`, `stop`, `delete`, `convert`, or `startup` in later invocations with the same project, zone, and name. Run with `--help` for flags. Every flag also has an environment default. Optional machine, image, and disk settings use `LMGCP_VM_MACHINE`, `LMGCP_VM_IMAGE`, and `LMGCP_VM_DISK_GB`.

Spot is the default. Pass `--kind normal` for a standard VM, or set `LMGCP_VM_KIND`. To use an existing VPC, pass `--network NETWORK --subnet SUBNET` (or set `LMGCP_VM_NETWORK` and `LMGCP_VM_SUBNET`). Use names, not URLs; the subnet must belong to that network in the VM's region. The default is the project's default network. Set `--labels key=value,other=value` (`LMGCP_VM_LABELS`) at creation; `lmgcp_` keys are reserved. SSH uses the VPC's existing firewall rules.

To change a stopped VM between the kinds in place, use `--action convert --kind normal` (or `--kind spot` for the way back). `--kind` must be given: convert does not take it from `LMGCP_VM_KIND` or a default. Name, disk, network, and labels stay; the VM gets the recipe's creation marker if it had none, and a repeat is harmless. A running VM is refused: stop it first.

To give an existing VM a newer startup script, for example a newer idle check, use `--action startup --startup-file FILE`. Only that metadata item changes; SSH keys and the rest stay. The script runs at the next boot, so stop and start the VM afterwards.

Both VM kinds and their disks survive exit and sweep. Stopping can release the external IP; the boot disk continues to accrue charges. Delete the VM when finished to remove its boot disk. Hourly and monthly prices are estimates for us-central1 and exclude other charges, including external IPv4.

Create with an existing recipe-owned name reports the VM without reconfiguring it. If an outcome is unknown, check `--action status` using the same project, zone, and name. Start, stop, delete, convert, and startup act only on a VM that the recipe made: one with the lmgcp keep and run labels and the recipe's creation marker. A Spot VM with the keep and run labels and no recipe marker counts too, because the recipe of v0.2.0 made its VMs that way. The mutation uses the checked VM's instance ID, not its reusable name. Any other VM is refused: without both labels, with another recipe marker, or a standard VM without the marker. If a VM was created but could not be read afterwards, the message says that its state is unknown; it does not say that the VM belongs to someone else.

The startup script installs a five-minute idle check. Typing on local, SSH, or browser terminals counts as activity; output from an idle agent window does not, and neither does opening a terminal. The check reads this from the terminal's times: a read of input moves the access time past the change time, which opening sets together with it. Three limits follow. The kernel keeps these times to 8 seconds, so a key in the first seconds after opening can be missed. A line that no program has read yet is not seen. Input that a program sends without a person looks like typing.

One check before an idle stop, open terminals are warned that the VM stops within five minutes. Typing cancels the warning. With a limit under five minutes the warning waits for the last fifth of the limit, and the stop follows one check later. `test-idle.sh` exercises the timer without a VM.

The startup script is limited to 256 KiB. Keep literal credentials out of startup metadata and obtain them at runtime if the VM needs them.
