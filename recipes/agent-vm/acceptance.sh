#!/usr/bin/env bash
# Manual live acceptance. --run leaves the VM and its disk in place, even on failure.
# --delete explicitly deletes that retained VM. Both modes require LMGCP_LIVE=1.
# Environment: LMGCP_PROJECT, LMGCP_ZONE, LMGCP_VM_NAME, LMGCP_VM_MACHINE,
# LMGCP_VM_DISK_GB, LMGCP_VM_SSH_USER, LMGCP_VM_SSH_KEY_FILE (public key),
# VM_SSH_IDENTITY (private key file), VM_SETUP_SCRIPT (local setup script),
# LLMPROXY_URL, LLMPROXY_KEY.
# Optional: LMGCP_VM_STARTUP_FILE, LMGCP_VM_IMAGE, VM_TEST_IDLE_MINUTES (default 2),
# VM_IDLE_ENV_FILE, VM_IDLE_TIMER, VM_IDLE_SERVICE (defaults match startup.sh),
# VM_SSH_KNOWN_HOSTS (host key pinned under LMGCP_VM_NAME; or opt in with VM_SSH_TRUST_NEW=1).
# Test seams: LMGCP, SSH, LMSCRIPT, AGENT_VM_RECIPE override individual executables/files.
set +x
set -euo pipefail

here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
LMGCP=${LMGCP:-lmgcp}
SSH=${SSH:-ssh}
LMSCRIPT=${LMSCRIPT:-lmscript}
recipe=${AGENT_VM_RECIPE:-$here/agent-vm.lms}

fail() { printf 'FAIL: %s\n' "$1" >&2; exit 1; }
pass() { printf 'PASS: %s\n' "$1"; }
need() { [[ -n ${!1:-} ]] || fail "set $1"; }
step() {
    local label=$1
    shift
    if "$@"; then pass "$label"; else fail "$label"; fi
}

case ${1:-} in
    --run|--delete) [[ $# == 1 ]] || fail 'use exactly one of --run or --delete' ;;
    -h|--help) printf 'Usage: %s --run | --delete (see environment in script header)\n' "${0##*/}"; exit 0 ;;
    *) fail 'use --run to create and test, or --delete to clean up' ;;
esac
[[ ${LMGCP_LIVE:-} == 1 ]] || fail 'LMGCP_LIVE=1 is required for a live action'
for name in LMGCP_PROJECT LMGCP_ZONE LMGCP_VM_NAME; do need "$name"; done
[[ $LMGCP_VM_NAME =~ ^lmgcp-[a-z0-9]([a-z0-9-]{0,55}[a-z0-9])?$ ]] || fail 'use a retained lmgcp- VM name'

# Keep the credential out of the environment of recipe, lmgcp and SSH processes.
proxy_key=${LLMPROXY_KEY:-}
export -n proxy_key
unset LLMPROXY_KEY
scratch=$(mktemp -d)
restore_needed=0
cleanup() {
    if ((restore_needed)); then
        if [[ -n ${target:-} ]] && set_idle 60; then
            pass 'restored 60-minute idle timer during cleanup'
        else
            printf '%s\n' 'FAIL: could not restore idle timer during cleanup; restore 60 minutes before using the retained VM' >&2
        fi
    fi
    rm -rf -- "$scratch"
}
trap cleanup EXIT

gcp_get() {
    local op=$1 params=$2
    "$LMGCP" gcp --live call compute "$op" "$params" 2>/dev/null | jq -e 'select(.ok == true) | .data'
}
describe() {
    local params
    params=$(jq -cn --arg project "$LMGCP_PROJECT" --arg zone "$LMGCP_ZONE" --arg instance "$LMGCP_VM_NAME" \
        '{project: $project, zone: $zone, instance: $instance}')
    gcp_get instances.get "$params"
}
describe_disk() {
    local params
    params=$(jq -cn --arg project "$LMGCP_PROJECT" --arg zone "$LMGCP_ZONE" --arg disk "$1" \
        '{project: $project, zone: $zone, disk: $disk}')
    gcp_get disks.get "$params"
}
recipe_action() {
    local log=$scratch/recipe.log
    if "$LMSCRIPT" "$recipe" --action "$@" --zone "$LMGCP_ZONE" --name "$LMGCP_VM_NAME" >"$log" 2>&1; then
        return 0
    fi
    printf 'lmgcp %s failed (last lines of %s):\n' "$1" "$log" >&2
    tail -n 20 "$log" >&2 || true
    return 1
}
[[ -r $recipe ]] || fail 'agent-vm recipe not readable'
if [[ $1 == --delete ]]; then
    # Do not delete a similarly named instance which this recipe did not create.
    info=$(describe) || fail 'read existing instance before deletion'
    jq -e '.labels.lmgcp_keep == "true" and .scheduling.provisioningModel == "SPOT"' <<< "$info" >/dev/null || fail 'refusing to delete an instance not marked as retained Spot'
    pass 'instance is a retained Spot VM'
    step 'delete VM' recipe_action delete
    exit 0
fi

for name in LMGCP_VM_MACHINE LMGCP_VM_DISK_GB LMGCP_VM_SSH_USER LMGCP_VM_SSH_KEY_FILE VM_SSH_IDENTITY VM_SETUP_SCRIPT LLMPROXY_URL; do need "$name"; done
VM_IDLE_ENV_FILE=${VM_IDLE_ENV_FILE:-/etc/idle-stop.conf}
VM_IDLE_TIMER=${VM_IDLE_TIMER:-idle-stop.timer}
VM_IDLE_SERVICE=${VM_IDLE_SERVICE:-idle-stop.service}
[[ -n $proxy_key && ! $proxy_key =~ [[:space:]] ]] || fail 'set a single-token LLMPROXY_KEY'
[[ $LLMPROXY_URL =~ ^https://[A-Za-z0-9._:/-]+$ ]] || fail 'LLMPROXY_URL must be a plain HTTPS URL'
[[ $LMGCP_VM_SSH_USER =~ ^[a-z_][a-z0-9_-]{0,31}$ ]] || fail 'invalid SSH login name'
[[ $LMGCP_VM_DISK_GB =~ ^([1-9][0-9]|100)$ ]] || fail 'disk size must be 10–100 GB'
[[ $VM_IDLE_ENV_FILE == /* && $VM_IDLE_TIMER =~ ^[a-zA-Z0-9_.@-]+\.timer$ && $VM_IDLE_SERVICE =~ ^[a-zA-Z0-9_.@-]+\.service$ ]] || fail 'invalid remote idle configuration or unit name'
short_idle=${VM_TEST_IDLE_MINUTES:-2}
[[ $short_idle =~ ^[1-5]$ ]] || fail 'VM_TEST_IDLE_MINUTES must be 1–5'
startup=${LMGCP_VM_STARTUP_FILE:-$here/startup.sh}
for file in "$startup" "$LMGCP_VM_SSH_KEY_FILE" "$VM_SSH_IDENTITY" "$VM_SETUP_SCRIPT"; do [[ -r $file ]] || fail 'missing startup, setup, or SSH key file'; done

known_hosts=${VM_SSH_KNOWN_HOSTS:-$scratch/known_hosts}
host_policy=yes
if [[ ${VM_SSH_TRUST_NEW:-} == 1 ]]; then host_policy=accept-new; fi
[[ $host_policy == accept-new || -r $known_hosts ]] || fail 'pin the SSH host key in VM_SSH_KNOWN_HOSTS or opt in to VM_SSH_TRUST_NEW=1'
# Use a stable host alias so the same host key is checked after the external IP changes.
ssh_common=(-F /dev/null -o "HostKeyAlias=$LMGCP_VM_NAME" -o "UserKnownHostsFile=$known_hosts" -o GlobalKnownHostsFile=/dev/null
    -o "StrictHostKeyChecking=$host_policy" -o ConnectTimeout=5 -o ServerAliveInterval=5 -o ServerAliveCountMax=3)
ssh_auth=(-o BatchMode=yes -o IdentitiesOnly=yes -o IdentityAgent=none -o PreferredAuthentications=publickey -i "$VM_SSH_IDENTITY")

# POSIX shell quoting for the remote login shell, with Bash for the command itself.
remote() {
    local arg command= part
    for arg in bash -c "$1" bash "${@:2}"; do
        part=${arg//\'/\'\\\'\'}
        command+=" '$part'"
    done
    "$SSH" "${ssh_common[@]}" "${ssh_auth[@]}" "$target" "$command"
}
wait_state() {
    local want=$1 deadline=$((SECONDS + $2)) status
    while ((SECONDS < deadline)); do
        status=$(describe | jq -er '.status') || status=
        [[ $status == "$want" ]] && return 0
        sleep 5
    done
    return 1
}
wait_ssh() {
    local deadline=$((SECONDS + 180)) ip
    while ((SECONDS < deadline)); do
        ip=$(describe | jq -er '.networkInterfaces[0].accessConfigs[0].natIP' ) || ip=
        if [[ $ip =~ ^[0-9]+(\.[0-9]+){3}$ ]]; then
            target=$LMGCP_VM_SSH_USER@$ip
            if remote true </dev/null >/dev/null 2>&1; then return 0; fi
        fi
        sleep 5
    done
    return 1
}
verify_shape() {
    local info boot size
    info=$(describe) || return 1
    jq -e --arg machine "$LMGCP_VM_MACHINE" '
        .scheduling.provisioningModel == "SPOT" and .scheduling.instanceTerminationAction == "STOP"
        and ((.serviceAccounts // []) | length == 0) and (.machineType | split("/")[-1] == $machine)
        and any(.disks[]; .boot == true and .type == "PERSISTENT" and .autoDelete == true)
    ' <<< "$info" >/dev/null || return 1
    boot=$(jq -er '.disks[] | select(.boot == true) | .source | split("/")[-1]' <<< "$info") || return 1
    size=$(describe_disk "$boot" | jq -er '.sizeGb // empty') || return 1
    [[ $size == "$LMGCP_VM_DISK_GB" ]]
}
password_refused() {
    local output
    # Attempt password/keyboard-interactive only; never offer the public key or prompt the operator.
    if output=$(LC_ALL=C "$SSH" "${ssh_common[@]}" -o BatchMode=yes -o PubkeyAuthentication=no \
            -o PreferredAuthentications=password,keyboard-interactive "$target" true </dev/null 2>&1); then return 1; fi
    [[ $output == *'Permission denied'* ]] || return 1
    # A bogus password being refused is not proof that password authentication is disabled.
    remote 'set -e; read -r client _ <<< "$SSH_CONNECTION"
        settings=$(sudo -n sshd -T -C "user=$USER,host=$client,addr=$client")
        grep -qx "passwordauthentication no" <<< "$settings"
        grep -qx "kbdinteractiveauthentication no" <<< "$settings"' </dev/null >/dev/null 2>&1
}
setup_agents() {
    remote 'set -e; umask 077; mkdir -p "$HOME/.agent-vm-acceptance"; tee "$HOME/.agent-vm-acceptance/setup.sh" >/dev/null' \
        < "$VM_SETUP_SCRIPT" >/dev/null 2>&1 || return 1
    # The key is the only input on stdin, not an argument, SSH environment option, or metadata field.
    printf '%s\n' "$proxy_key" | remote 'LLMPROXY_URL=$1 bash "$HOME/.agent-vm-acceptance/setup.sh"' "$LLMPROXY_URL" >/dev/null 2>&1
}
check_agents() {
    local output agent
    output=$(remote 'LLMPROXY_URL=$1 bash "$HOME/.agent-vm-acceptance/setup.sh" --check' "$LLMPROXY_URL" </dev/null 2>/dev/null) || return 1
    for agent in claude codex agy miniplayer; do grep -Fqx "$agent: pass" <<< "$output" || return 1; done
}
no_key() {
    local result=0
    LC_ALL=C grep -aF -f <(printf '%s\n' "$proxy_key") >/dev/null || result=$?
    [[ $result == 1 ]] # match and scan errors both fail
}
key_absent() {
    # lmgcp gcp call withholds metadata values, so inspect instance attributes from inside the VM.
    remote 'set -e; meta=$(curl -fsS -H "Metadata-Flavor: Google" "http://metadata.google.internal/computeMetadata/v1/instance/attributes/?recursive=true")
        jq -e '\''type == "object" and has("startup-script")'\'' <<< "$meta" >/dev/null
        printf "%s\n" "$meta"' </dev/null 2>/dev/null | no_key || return 1
    remote 'sudo -n journalctl --quiet --no-pager --output=cat' </dev/null 2>/dev/null | no_key || return 1
    remote 'set -e; test "$(stat -c %a "$HOME/.secrets")" = 700
        test "$(stat -c %a "$HOME/.secrets/llmproxy-app-key")" = 600
        cat "$HOME/.claude/settings.json" "$HOME/.claude.json" "$HOME/.codex/config.toml" \
            "$HOME/.gemini/antigravity-cli/settings.json" /usr/local/bin/claude /usr/local/bin/codex \
            /usr/local/bin/agy /usr/local/bin/miniplayer' </dev/null 2>/dev/null | no_key
}
set_idle() {
    remote 'set -e; tmp=$(mktemp); trap '\''rm -f -- "$tmp"'\'' EXIT
        sudo -n test -f "$1"
        sudo -n awk '\''!/^[[:space:]]*IDLE_MINUTES=/'\'' "$1" > "$tmp"
        printf "IDLE_MINUTES=%s\n" "$3" >> "$tmp"
        mode=$(sudo -n stat -c %a "$1")
        sudo -n install -m "$mode" "$tmp" "$1"
        sudo -n systemctl restart "$2"
        systemctl is-active --quiet "$2"' "$VM_IDLE_ENV_FILE" "$VM_IDLE_TIMER" "$1" </dev/null >/dev/null 2>&1
}
wait_timer() {
    local deadline=$((SECONDS + 120))
    while ((SECONDS < deadline)); do
        if remote 'systemctl is-active --quiet "$1"' "$VM_IDLE_TIMER" </dev/null >/dev/null 2>&1; then return 0; fi
        sleep 5
    done
    return 1
}
persist_journal() {
    remote 'set -e; sudo -n mkdir -p /var/log/journal
        sudo -n systemd-tmpfiles --create --prefix /var/log/journal
        sudo -n journalctl --flush' </dev/null >/dev/null 2>&1
}
verify_idle_stop() {
    # Exclude preemption and the watchdog's error fallback: require the idle checker's own decision.
    remote 'set -e; log=$(sudo -n journalctl -b -1 -u "$1" --quiet --no-pager --output=cat)
        grep -Eq "^idle-stop: poweroff: idle=[0-9]+m limit=${2}m$" <<< "$log"' \
        "$VM_IDLE_SERVICE" "$short_idle" </dev/null >/dev/null 2>&1
}
marker=${scratch##*/}
write_marker() { remote 'umask 077; printf "%s\n" "$1" > "$HOME/.agent-vm-acceptance/disk-marker"' "$marker" </dev/null >/dev/null 2>&1; }
verify_restart() {
    remote 'set -e; IFS= read -r saved < "$HOME/.agent-vm-acceptance/disk-marker"; test "$saved" = "$1"
        systemctl is-active --quiet "$2"' "$marker" "$VM_IDLE_TIMER" </dev/null >/dev/null 2>&1
}

step 'create VM' recipe_action create --machine "$LMGCP_VM_MACHINE" --disk "$LMGCP_VM_DISK_GB" \
    --ssh-user "$LMGCP_VM_SSH_USER" --ssh-key-file "$LMGCP_VM_SSH_KEY_FILE" --startup-file "$startup"
step 'Google confirms Spot/Stop, no service account, and requested machine and persistent disk size' verify_shape
step 'SSH works with the given private key' wait_ssh
step 'startup installed the idle timer' wait_timer
step 'password and keyboard-interactive SSH are disabled' password_refused
step 'run setup script, supplying key over SSH stdin' setup_agents
step 'setup --check passes for Claude, Codex, agy and miniplayer' check_agents
step 'persist the journal across the idle stop' persist_journal
step 'key absent from instance metadata and journal before stop' key_absent
step 'write disk persistence marker' write_marker
restore_needed=1
step 'enable short idle timeout' set_idle "$short_idle"
# No SSH probes here: a probe would itself prevent the VM from becoming idle.
step 'VM stops without manual shutdown or deletion' wait_state TERMINATED "$((short_idle * 60 + 660))"
target=
step 'start the same VM' recipe_action start
step 'SSH works after restart' wait_ssh
step 'restore 60-minute idle timer' set_idle 60
restore_needed=0
step 'previous boot journal confirms the idle checker stopped the VM' verify_idle_stop
step 'disk marker survives and idle timer is active' verify_restart
step 'key absent from instance metadata and journal after restart' key_absent
printf 'VM retained. Run this script with --delete to remove it when finished.\n'
