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

The startup script installs a five-minute idle check. The machine counts as in use while somebody types, while an agent works, and while a program that an agent started works; the stop comes only after a full idle limit counted from the last of these. An agent is `claude`, `codex`, `agy`, `miniplayer` or an `lmctl` worker, in any user's session, also detached, in tmux or in a browser terminal. Its work is measured, not its presence, so an agent that sits at its prompt does not keep the machine up:

- **CPU** of the agent and its children between two checks (`AGENT_MIN_CPU_SECONDS`, 3): a render or a build, and the moving display of a turn that waits. An agent at its prompt uses under one second in five minutes.
- **A program started** in the agent's tree since the last check: a tool call, or a one-shot run of an agent.
- **A request or an answer** on a connection of the agent's tree that leaves the machine: at least `AGENT_MIN_NET_BYTES` (32768) sent since the last check, or at least 1024 bytes received that are four times what was sent. An idle agent that asks a server for news every minute sends and receives less, in equal parts.

A model that thinks in silence moves nothing. The check sees the open request: a request of that size went out and nothing has come back after the last thing sent; for as long as that is so the machine counts as in use (`waiting`), however long it takes. Where an open request cannot be told (a small request, or the other side sent something that is no answer), each sign still counts for the whole limit after it. Not seen: an agent that waits longer than the limit for a program that neither computes nor uses the network, with no display that moves (a one-shot run around `sleep 7200`); hold the machine up for that (`/run/keep-awake`, see `startup.sh`). An agent whose model never answers keeps the machine on until somebody ends it. If the connections cannot be read while an agent runs, the machine counts as in use. If the check itself keeps failing for the whole limit, the machine powers off only when no agent program runs; while one runs, or when that cannot be seen, it stays on. `journalctl -u idle-stop` names the sign at every check, for example `active (agent:pid=812,received=40960)`.

Typing on local, SSH, or browser terminals counts as activity; output from an idle agent window does not, and neither does opening a terminal. The check reads this from the terminal's times: a read of input moves the access time past the change time, which opening sets together with it. Three limits follow. The kernel keeps these times to 8 seconds, so a key in the first seconds after opening can be missed. A line that no program has read yet is not seen. Input that a program sends without a person looks like typing.

One check before an idle stop, open terminals are warned that the VM stops within five minutes. Typing cancels the warning. With a limit under five minutes the warning waits for the last fifth of the limit, and the stop follows one check later. `test-idle.sh` exercises the timer without a VM.

The startup script is limited to 256 KiB. Keep literal credentials out of startup metadata and obtain them at runtime if the VM needs them.
