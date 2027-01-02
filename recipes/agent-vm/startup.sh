#!/bin/bash
# Startup script of the agent VM. Runs as root on every boot and is safe to repeat.
# Installs a systemd timer that powers the machine off after IDLE_MINUTES without activity.
# Settings: /etc/idle-stop.conf. Decisions: journalctl -u idle-stop.
# To hold the machine up: echo $(( $(date +%s) + 7200 )) | sudo tee /run/keep-awake
# IDLE_ROOT and SYSTEMCTL are for test-idle.sh.
set -euo pipefail

root=${IDLE_ROOT:-}
systemctl=${SYSTEMCTL:-systemctl}
if [ -z "$root" ] && [ "$(id -u)" -ne 0 ]; then
  echo "startup.sh must run as root" >&2
  exit 1
fi
mkdir -p "$root/etc/systemd/system" "$root/usr/local/sbin"

# An existing file is kept, so that changes survive a reboot.
if [ ! -e "$root/etc/idle-stop.conf" ]; then
  cat > "$root/etc/idle-stop.conf" <<'CONF'
# Minutes without activity before the machine powers off.
IDLE_MINUTES=60
# 1-minute load above this counts as activity.
LOAD_THRESHOLD=0.8
# CPU seconds one agent and its children must use between two checks. An agent at its prompt uses under one,
# an agent whose turn runs (its display moves while it waits) three or more, a render far more.
AGENT_MIN_CPU_SECONDS=3
# Bytes one agent must send on a connection between two checks: a request to a model. Idle agents that ask a
# server every minute whether there is news send less. As many bytes received count too, and so does an answer
# that streams in: far more received than sent.
AGENT_MIN_NET_BYTES=32768
# Bytes one ssh connection must move between two checks. Keepalives move less. Typing always counts.
SSH_MIN_BYTES=16384
CONF
fi

cat > "$root/usr/local/sbin/idle-stop-terminals" <<'TERMINALS'
# The PTY pool includes browser and tmux windows without sshd or a login record.
scan_terminals() {
  local tty name
  terminals=()
  for tty in "$root"/dev/pts/[0-9]*; do remember_terminal "$tty"; done
  while read -r name; do
    [[ $name =~ ^(tty[[:alnum:]]+|hvc[0-9]+)$ ]] && remember_terminal "$root/dev/$name"
  done < <(timeout 20 "${PS_CMD:-ps}" -eo tty= 2>/dev/null | sort -u)
}
remember_terminal() {
  local tty=$1
  if [ -c "$tty" ] || { [ -n "$root" ] && [ -f "$tty" ]; }; then
    terminals+=("$tty")
  fi
}
warn_terminals() {
  local tty
  for tty in "${terminals[@]}"; do
    printf '\r\n%s\r\n' "$1" |
      timeout 1 dd of="$tty" conv=notrunc oflag=nonblock status=none 2>/dev/null || true
  done
}
# An agent is a process whose program or script has one of these names, together with its children.
# Of lmctl only what runs a prompt: its other helpers start and compute all day on an idle machine.
is_agent() { # pid
  local args a i
  mapfile -d '' -t args 2>/dev/null < "$root/proc/$1/cmdline" || return 1
  for i in 0 1 2; do
    a=${args[i]:-}
    case ${a##*/} in
      claude | claude.exe | codex | codex.js | agy | miniplayer | miniplayer.js) return 0 ;;
      lmctl) [[ " ${args[*]:i+1} " == *" worker "* || " ${args[*]:i+1} " == *" --queue-worker "* ]] && return 0 ;;
      site-prompt-worker.js | on-demand-worker.cjs) [[ $a == *lmctl* ]] && return 0 ;;
    esac
  done
  return 1
}
TERMINALS

cat > "$root/usr/local/sbin/idle-stop" <<'CHECK'
#!/bin/bash
# One idle check. A signal that cannot be read counts as idle, except the connections of a running agent.
set -u
export LC_ALL=C
root=${IDLE_ROOT:-}
state=$root/run/idle-stop
ss_cmd=${SS:-ss}
ps_cmd=${PS_CMD:-ps}
stat_cmd=${STAT_CMD:-stat}
journal_cmd=${JOURNALCTL:-journalctl}
poweroff_cmd=${POWEROFF:-systemctl poweroff}

setting() { # name default pattern
  local v
  v=$(sed -n "s/^$1=\([^#[:space:]]*\).*/\1/p" "$root/etc/idle-stop.conf" 2>/dev/null | tail -n 1)
  [[ $v =~ $3 ]] && echo "$v" || echo "$2"
}
idle_minutes=$(setting IDLE_MINUTES 60 '^[1-9][0-9]{0,5}$')
load_threshold=$(setting LOAD_THRESHOLD 0.8 '^[0-9]+(\.[0-9]+)?$')
agent_cpu=$(setting AGENT_MIN_CPU_SECONDS 3 '^[0-9]{1,6}$')
agent_net=$(setting AGENT_MIN_NET_BYTES 32768 '^[0-9]{1,12}$')
ssh_bytes=$(setting SSH_MIN_BYTES 16384 '^[0-9]{1,12}$')

read -r up _ 2>/dev/null < "$root/proc/uptime" || { echo "idle-stop: error: cannot read uptime"; exit 1; }
[[ $up =~ ^([0-9]+)(\.([0-9][0-9]))?$ ]] || { echo "idle-stop: error: bad uptime"; exit 1; }
up=${BASH_REMATCH[1]}
up_cs=$((10#$up * 100 + 10#${BASH_REMATCH[3]:-0})) # in hundredths of a second, as the start times of programs
now=${NOW:-$(date +%s)}
mkdir -p "$state" 2>/dev/null
prev=$(cat "$state/checked" 2>/dev/null)
[[ $prev =~ ^[0-9]+$ ]] && ((prev <= now)) || prev=$((now > up ? now - up : 0))

reasons=()

# An agent that works keeps the machine up: its turn runs, or a program it started still works. An agent that
# sits at its prompt does not. Work is measured, not presence:
#   cpu      the agent and its children used CPU (a render, a build, a moving display while it waits)
#   started  a program in the agent's tree began since the last check (a tool call, a one-shot run)
#   net      the agent sent a request, an answer streams in, or a request is still open (waiting: a model that
#            thinks in silence), on a connection that is not to this machine
# Where an open request cannot be told (the other side sent something that is no answer, or the request was
# small), every sign still counts for the whole idle limit after it.
# Connections that cannot be read while an agent runs count as work.
check_agents() {
  local dir pid line f hz p top key delta prev_up out rest conn value n
  local acked received sent got open lastsnd lastrcv mine busy='' agents=0
  local -A parent ticks start agent old used top_of oldnet
  hz=$(getconf CLK_TCK 2>/dev/null) || hz=100
  for dir in "$root"/proc/[0-9]*; do
    pid=${dir##*/}
    read -r line 2>/dev/null < "$dir/stat" || continue
    read -r -a f <<< "${line##*) }"
    [ "${#f[@]}" -ge 20 ] || continue
    parent[$pid]=${f[1]}
    ticks[$pid]=$((f[11] + f[12] + f[13] + f[14]))
    start[$pid]=${f[19]}
    is_agent "$pid" && agent[$pid]=1
  done
  while read -r key delta; do
    [ -n "$key" ] && old[$key]=$delta
  done 2>/dev/null < "$state/cpu"
  : 2>/dev/null > "$state/cpu"
  # Uptime at the last check, in hundredths of a second; without a record, what began after boot is new.
  prev_up=$(cat "$state/up" 2>/dev/null)
  [[ $prev_up =~ ^[0-9]+$ ]] && ((prev_up <= up_cs)) || prev_up=0
  for pid in "${!ticks[@]}"; do
    top='' p=$pid
    for _ in {1..40}; do
      [ -n "${parent[$p]:-}" ] || break
      [ -n "${agent[$p]:-}" ] && top=$p
      p=${parent[$p]}
    done
    [ -n "$top" ] || continue
    top_of[$pid]=$top
    agents=1
    key=$pid:${start[$pid]}
    echo "$key ${ticks[$pid]}" 2>/dev/null >> "$state/cpu"
    delta=$((ticks[$pid] - ${old[$key]:-0}))
    used[$top]=$((${used[$top]:-0} + delta))
    if [ -z "$busy" ] && ((start[$pid] * 100 / hz > prev_up)); then
      busy="agent:pid=$top,started=$pid"
    fi
  done
  for top in "${!used[@]}"; do
    if ((used[$top] > 0 && used[$top] >= agent_cpu * hz)); then
      busy="agent:pid=$top,cpu=$((used[$top] / hz))s"
      break
    fi
  done

  # The connections are read even when work is known already, so that the next check has its numbers.
  if ((agents)); then
    while read -r key value n; do
      [ -n "$key" ] && oldnet[$key]="$value $n"
    done 2>/dev/null < "$state/net"
    if out=$(timeout 20 "$ss_cmd" -Htinp state established 2>/dev/null); then
      : 2>/dev/null > "$state/net"
      # ss prints a line with the addresses and processes, then an indented line with the counters.
      while IFS= read -r line; do
        if [[ $line != [[:space:]]* ]]; then
          read -r _ _ conn value rest <<< "$line"
          mine=''
          # Not a connection inside this machine: an agent talks to its own helpers all the time.
          if [[ $conn != 127.* && $value != 127.* && $conn != \[::1\]* && $value != \[::1\]* &&
            $conn != \[::ffff:127.* && $value != \[::ffff:127.* && ${conn%:*} != "${value%:*}" ]]; then
            while [[ $rest =~ pid=([0-9]+),(.*) ]]; do
              [ -n "${top_of[${BASH_REMATCH[1]}]:-}" ] && mine=${top_of[${BASH_REMATCH[1]}]}
              rest=${BASH_REMATCH[2]}
            done
          fi
          conn="$conn,$value"
          continue
        fi
        [ -n "$mine" ] || continue
        acked=0 received=0 lastsnd=0 lastrcv=0
        [[ $line =~ bytes_acked:([0-9]+) ]] && acked=${BASH_REMATCH[1]}
        [[ $line =~ bytes_received:([0-9]+) ]] && received=${BASH_REMATCH[1]}
        [[ $line =~ lastsnd:([0-9]+) ]] && lastsnd=${BASH_REMATCH[1]}
        [[ $line =~ lastrcv:([0-9]+) ]] && lastrcv=${BASH_REMATCH[1]}
        read -r sent got open <<< "${oldnet[$conn]:-0 0 0}"
        [[ $open == 1 ]] || open=0
        sent=$((acked - sent)) got=$((received - got))
        # Smaller numbers than before: another connection got the same addresses and ports.
        ((sent >= 0 && got >= 0)) || sent=$acked got=$received open=0
        # A request is open from the check that saw it go out for as long as nothing has come back after the
        # last thing sent (the times are milliseconds ago). After an answer the last data is one received.
        ((lastsnd < lastrcv && (open || sent >= agent_net))) && open=1 || open=0
        echo "$conn $acked $received $open" 2>/dev/null >> "$state/net"
        if [ -z "$busy" ] && ((sent >= agent_net)); then
          busy="agent:pid=$mine,sent=$sent"
        elif [ -z "$busy" ] && ((got >= agent_net || (got >= 1024 && got >= 4 * sent))); then
          busy="agent:pid=$mine,received=$got"
        elif [ -z "$busy" ] && ((open)); then
          busy="agent:pid=$mine,waiting"
        fi
      done <<< "$out"
    elif [ -z "$busy" ]; then
      busy="agent:connections-unreadable"
    fi
  else
    rm -f "$state/net" 2>/dev/null
  fi
  [ -z "$busy" ] || reasons+=("$busy")
}

# Do not read the devices: their access time records input reads, while a TUI redraw changes mtime.
# Opening a terminal is not typing. A new terminal gets its access time and its change time together,
# and only a program that reads input moves the access time on: a terminal nobody typed in has the two
# equal, also a console at boot or a terminal number that is used again. The kernel keeps these times
# to 8 seconds, so a key in the first seconds after opening can be missed, and so is a line that no
# program has read yet. Input that a program sends without a person cannot be told from typing.
source "$root/usr/local/sbin/idle-stop-terminals"
check_terminals() {
  local tty atime ctime
  scan_terminals
  for tty in "${terminals[@]}"; do
    read -r atime ctime < <(timeout 20 "$stat_cmd" -c '%X %Z' -- "$tty" 2>/dev/null) || continue
    [[ $atime =~ ^[0-9]+$ && $ctime =~ ^[0-9]+$ ]] || continue
    if ((atime > ctime && atime > prev && atime <= now)); then
      reasons+=("tty:input")
      break
    fi
  done
}

# ssh: a new login, or enough bytes on a logged-in connection.
check_ssh() {
  local sessions pid rest line conn='' counted=0 total key value n
  local -A old
  sessions=$(timeout 20 "$ps_cmd" -eo pid=,args= 2>/dev/null |
    awk '($2 == "sshd:" || $2 == "sshd-session:") && $3 ~ /@/ { print $1, $3 }')

  if timeout 20 "$journal_cmd" -b -q --no-pager -t sshd -t sshd-session --since "@$prev" 2>/dev/null |
    grep -q 'Accepted '; then
    reasons+=("ssh:login")
  fi

  while read -r key value; do
    [ -n "$key" ] && old[$key]=$value
  done 2>/dev/null < "$state/ssh"
  : 2>/dev/null > "$state/ssh"
  # ss prints a line with the addresses and processes, then an indented line with the counters.
  while IFS= read -r line; do
    if [[ $line != [[:space:]]* ]]; then
      read -r _ _ rest <<< "$line"
      read -r conn value _ <<< "$rest"
      conn="$conn,$value"
      counted=0
      while read -r pid _; do
        [ -n "$pid" ] && [[ $line == *"pid=$pid,"* ]] && counted=1
      done <<< "$sessions"
      continue
    fi
    ((counted)) || continue
    total=0
    for n in bytes_acked bytes_received; do
      [[ $line =~ $n:([0-9]+) ]] && total=$((total + BASH_REMATCH[1]))
    done
    echo "$conn $total" 2>/dev/null >> "$state/ssh"
    if ((total - ${old[$conn]:-0} > ssh_bytes)); then
      reasons+=("ssh:bytes=$((total - ${old[$conn]:-0}))")
    fi
  done < <(timeout 20 "$ss_cmd" -Htinp state established '( sport = :22 )' 2>/dev/null)
}

check_load() {
  local load
  read -r load _ 2>/dev/null < "$root/proc/loadavg" || return
  [[ $load =~ ^[0-9]+(\.[0-9]+)?$ ]] || return
  awk -v a="$load" -v b="$load_threshold" 'BEGIN { exit !(a > b) }' && reasons+=("load:$load")
}

check_agents
check_terminals
check_ssh
check_load
echo "$now" 2>/dev/null > "$state/checked"
echo "$up_cs" 2>/dev/null > "$state/up"

# Times are uptime seconds, so a clock change does not matter. No record means idle since boot.
last=$(cat "$state/active" 2>/dev/null)
[[ $last =~ ^[0-9]+$ ]] && ((last <= up)) || last=0
if ((${#reasons[@]})); then
  last=$up
  echo "$up" 2>/dev/null > "$state/active"
  rm -f "$state/warned" 2>/dev/null
fi
idle=$((up - last))

awake=''
read -r awake _ 2>/dev/null < "$root/run/keep-awake"
[[ $awake =~ ^[0-9]{1,12}$ ]] || awake=0

# Terminals are warned one check before the stop. With a limit shorter than a check, the warning
# waits for the last fifth of the limit, so it never comes at once and the stop is one check later.
limit=$((idle_minutes * 60))
lead=300
((limit < 300)) && lead=$((limit / 5))
summary="idle=$((idle / 60))m limit=${idle_minutes}m"
warned=$(cat "$state/warned" 2>/dev/null)
[[ $warned =~ ^[0-9]+$ ]] && ((warned <= up && warned >= last)) || warned=''
if ((${#reasons[@]})); then
  echo "idle-stop: stay: active (${reasons[*]}) $summary"
elif ((10#$awake > now)); then
  rm -f "$state/warned" 2>/dev/null
  echo "idle-stop: stay: keep-awake until $awake $summary"
elif ((${#terminals[@]} && idle >= limit - lead)) && [ -z "$warned" ] && echo "$up" 2>/dev/null > "$state/warned"; then
  warn_terminals 'Idle shutdown within 5 minutes. Type in your terminal to keep the VM running.'
  echo "idle-stop: stay: warned terminals $summary"
elif ((idle < limit)) || { [ -n "$warned" ] && ((up - warned < lead)); }; then
  echo "idle-stop: stay: idle below limit or within warning period $summary"
else
  echo "idle-stop: poweroff: $summary"
  $poweroff_cmd || { echo "idle-stop: error: poweroff failed"; exit 1; }
fi
CHECK

cat > "$root/usr/local/sbin/idle-stop-guard" <<'GUARD'
#!/bin/bash
# Runs the check. If the check keeps failing for IDLE_MINUTES, the machine still powers off,
# but not while an agent program runs: nobody can say then whether it works.
set -u
root=${IDLE_ROOT:-}
failures=$root/run/idle-stop.failures
if timeout 120 "$root/usr/local/sbin/idle-stop"; then
  rm -f "$failures"
  exit 0
fi
minutes=$(sed -n 's/^IDLE_MINUTES=\([1-9][0-9]*\).*/\1/p' "$root/etc/idle-stop.conf" 2>/dev/null | tail -n 1)
limit=$(((${minutes:-60} + 4) / 5))
if echo x 2>/dev/null >> "$failures"; then
  count=$(wc -l < "$failures")
else
  count=$limit
fi
awake=''
read -r awake _ 2>/dev/null < "$root/run/keep-awake"
[[ $awake =~ ^[0-9]{1,12}$ ]] || awake=0
if ((count == limit - 1 && 10#$awake <= $(date +%s))) && [ -r "$root/usr/local/sbin/idle-stop-terminals" ]; then
  source "$root/usr/local/sbin/idle-stop-terminals"
  scan_terminals
  warn_terminals 'Shutdown in 5 minutes: the idle check is unavailable. Save your work now.'
fi
if ((count >= limit && 10#$awake <= $(date +%s))); then
  # Without a check nobody knows whether an agent works: while one runs, or this cannot be seen, stay.
  agent=unknown
  if source "$root/usr/local/sbin/idle-stop-terminals" 2>/dev/null && [ -d "$root/proc" ]; then
    agent=''
    for dir in "$root"/proc/[0-9]*; do
      if is_agent "${dir##*/}"; then agent=${dir##*/}; break; fi
    done
  fi
  if [ -n "$agent" ]; then
    echo "idle-stop: stay: the check failed $count times, agent $agent"
  else
    echo "idle-stop: poweroff: the check failed $count times"
    ${POWEROFF:-systemctl poweroff}
  fi
else
  echo "idle-stop: stay: the check failed, $count of $limit"
fi
GUARD
chmod 755 "$root/usr/local/sbin/idle-stop" "$root/usr/local/sbin/idle-stop-guard"

cat > "$root/etc/systemd/system/idle-stop.service" <<'UNIT'
[Unit]
Description=Power off when idle

[Service]
Type=oneshot
ExecStart=/usr/local/sbin/idle-stop-guard
TimeoutStartSec=300
UNIT
cat > "$root/etc/systemd/system/idle-stop.timer" <<'UNIT'
[Unit]
Description=Check for idleness every 5 minutes

[Timer]
OnBootSec=5min
OnUnitActiveSec=5min
AccuracySec=10s

[Install]
WantedBy=timers.target
UNIT

"$systemctl" daemon-reload
"$systemctl" enable --now idle-stop.timer
echo "idle-stop installed"
