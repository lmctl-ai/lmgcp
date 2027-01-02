#!/usr/bin/env bash
# Tests the idle stop of startup.sh with fake /proc, ss, ps, stat, journal and poweroff. No root, no waiting.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
bin=$tmp/bin
failed=0
mkdir -p "$bin"

fake() { printf '#!/bin/sh\n%s\n' "$2" > "$bin/$1" && chmod +x "$bin/$1"; }
# shellcheck disable=SC2016 # the fakes expand IDLE_ROOT when they run
{
fake systemctl 'exit 0'
fake ss '[ ! -e "$IDLE_ROOT/ss-broken" ] || exit 1
cat "$IDLE_ROOT/ss" 2>/dev/null || true'
fake ps 'cat "$IDLE_ROOT/ps" 2>/dev/null'
fake journalctl 'cat "$IDLE_ROOT/journal" 2>/dev/null'
fake poweroff 'touch "$IDLE_ROOT/off"'
# A test cannot set the change time of a file, so it is read from ctime/NAME; without it, long ago.
fake stat 'for f; do :; done
a=$(stat -c %X -- "$f") || exit 1
echo "$a $(cat "$IDLE_ROOT/ctime/${f##*/}" 2>/dev/null || echo 1)"'
}

new() { # a fresh, idle machine
  export IDLE_ROOT
  IDLE_ROOT=$(mktemp -d "$tmp/root.XXXXXX")
  SYSTEMCTL=$bin/systemctl bash "$here/startup.sh" > /dev/null
  mkdir -p "$IDLE_ROOT/proc" "$IDLE_ROOT/run" "$IDLE_ROOT/dev/pts"
  echo "0.05 0.04 0.01 1/100 1" > "$IDLE_ROOT/proc/loadavg"
  now=1000000 up=0
}
check() { # minutes to advance
  now=$((now + $1 * 60)) up=$((up + $1 * 60))
  echo "$up.00 0.00" > "$IDLE_ROOT/proc/uptime"
  rm -f "$IDLE_ROOT/off"
  out=$(NOW=$now SS=$bin/ss PS_CMD=$bin/ps STAT_CMD=$bin/stat JOURNALCTL=$bin/journalctl POWEROFF=$bin/poweroff \
    "$IDLE_ROOT/usr/local/sbin/idle-stop-guard" 2>&1) || true
}
open_terminal() { # name seconds-from-now: a new terminal; access and change time are that of its opening
  mkdir -p "$IDLE_ROOT/ctime"
  touch -a -d "@$((now + $2))" "$IDLE_ROOT/dev/$1"
  echo "$((now + $2))" > "$IDLE_ROOT/ctime/${1##*/}"
}
type_in() { touch -a -d "@$((now + $2))" "$IDLE_ROOT/dev/$1"; } # name seconds-from-now
expect() { # name stays|stops [text in the log]
  local got=stays
  [ -e "$IDLE_ROOT/off" ] && got=stops
  if [ "$got" = "$2" ] && [[ $out == *"${3:-}"* ]] && [ "$(wc -l <<< "$out")" -eq 1 ]; then
    echo "ok   $1"
  else
    echo "FAIL $1: $got: $out"
    failed=1
  fi
}
proc() { # pid ppid cpu-seconds args...: a program that runs since boot, or since STARTED seconds after boot
  local d=$IDLE_ROOT/proc/$1
  mkdir -p "$d"
  echo "$1 (a (b) c) S $2 0 0 0 0 0 0 0 0 0 $(($3 * $(getconf CLK_TCK))) 0 0 0 0 0 0 0 $((${STARTED:-0} * $(getconf CLK_TCK))) 0 0" > "$d/stat"
  shift 3
  printf '%s\0' "$@" > "$d/cmdline"
}
ssh_conn() { # bytes; session process 500 on pts/0
  echo "500 sshd: me@pts/0" > "$IDLE_ROOT/ps"
  printf '0 0 10.0.0.2:22 10.0.0.9:5000 users:(("sshd",pid=500,fd=4))\n\t cubic bytes_acked:%s bytes_received:0 rtt:1\n' \
    "$1" > "$IDLE_ROOT/ss"
  [ -e "$IDLE_ROOT/dev/pts/0" ] || touch -a -d @1 "$IDLE_ROOT/dev/pts/0"
}

new
check 5; expect "idle below the limit stays" stays "below limit"
check 50; expect "55 minutes stays" stays
check 5; expect "60 minutes stops" stops "poweroff"

new
SYSTEMCTL=$bin/systemctl bash "$here/startup.sh" > /dev/null
sed -i 's/^IDLE_MINUTES=.*/IDLE_MINUTES=10/' "$IDLE_ROOT/etc/idle-stop.conf"
SYSTEMCTL=$bin/systemctl bash "$here/startup.sh" > /dev/null
check 10; expect "a second run keeps the changed setting" stops "limit=10m"

new
echo "3.10 1.0 1.0 1/100 1" > "$IDLE_ROOT/proc/loadavg"
check 60; expect "load stays" stays "load:3.10"
echo "0.10 1.0 1.0 1/100 1" > "$IDLE_ROOT/proc/loadavg"
check 55; expect "55 minutes after activity stays" stays
check 5; expect "60 minutes after activity stops" stops

for name in claude codex agy miniplayer; do
  new
  proc 100 1 100 "/usr/bin/$name"
  check 60; expect "busy $name stays" stays "agent:"
  proc 100 1 102 "/usr/bin/$name"
  check 60; expect "idle $name TUI stops" stops
done
new
proc 100 1 100 node /x/bin/miniplayer.js chat
check 60; expect "agent run by node stays" stays "agent:"
new
proc 100 1 100 lmctl worker
check 60; expect "lmctl worker stays" stays "agent:"
new
proc 100 1 100 node /opt/lmctl/bin/lmctl prompt --queue-worker 7
check 60; expect "lmctl's run of a queued prompt stays" stays "agent:pid=100,cpu"
new
proc 100 1 100 node /opt/node_modules/@x/lmctl/dist/cli/site-prompt-worker.js
check 60; expect "lmctl's run of a prompt from its site stays" stays "agent:pid=100,cpu"
new
proc 100 1 100 node /opt/node_modules/@x/lmctl/dist/cli/session-list-worker.js
STARTED=3500 proc 101 1 0 node /opt/node_modules/@x/lmctl/dist/cli/site-file-worker.js
proc 102 1 100 node /opt/lmctl/bin/lmctl site serve
check 60; expect "lmctl's other helpers are no agents" stops
new
proc 100 1 100 node /x/bin/lmctl serve daemon
check 60; expect "lmctl daemon stops" stops
new
proc 100 1 1 claude
proc 101 100 1 bash
check 60
proc 101 100 90 bash
check 60; expect "a busy child of an agent stays" stays "agent:"
new
proc 100 1 900 /usr/sbin/other
check 60; expect "CPU of another program stops" stops

new
ssh_conn 6000
check 55; expect "silent ssh connection gets a warning" stays "warned terminals"
check 5; expect "silent ssh connection stops" stops
new
ssh_conn 9000
check 55; expect "ssh keepalives get a warning" stays "warned terminals"
check 5; expect "ssh keepalives stop" stops
ssh_conn 90000
check 60; expect "ssh output stays" stays "ssh:bytes"
new
ssh_conn 100
touch -a -d @1003000 "$IDLE_ROOT/dev/pts/0"
check 60; expect "ssh typing stays" stays "tty:input"
new
ssh_conn 900000
echo "600 sshd: unknown [net]" > "$IDLE_ROOT/ps"
check 55; expect "a connection that has not logged in is not activity" stays "warned terminals"
check 5; expect "a connection that has not logged in stops" stops
new
echo "Accepted publickey for me" > "$IDLE_ROOT/journal"
check 60; expect "a short ssh login stays" stays "ssh:login"

new
check 5
now=$((now - 600))
ssh_conn 100
touch -a -d "@$((now + 240))" "$IDLE_ROOT/dev/pts/0"
check 5; expect "typing after a backward clock step stays" stays "tty:input"
check 55; expect "idle after a backward clock step warns" stays "warned terminals"
check 5; expect "idle after a backward clock step stops" stops

new
# A browser terminal under tmux has a PTY but neither an sshd ancestor nor a login record.
proc 200 1 0 tmux
proc 201 200 0 bash
touch -a -d @1003300 "$IDLE_ROOT/dev/pts/8"
check 60; expect "typing in a browser terminal stays" stays "tty:input"
check 55; expect "browser terminal eventually gets a warning" stays "warned terminals"
touch -a -d "@$((now + 20))" "$IDLE_ROOT/dev/pts/8"
check 5; expect "typing after the warning cancels the stop" stays "tty:input"
check 55; expect "the next idle period warns again" stays "warned terminals"
check 5; expect "the next idle period stops" stops

new
proc 200 1 1 codex
for n in 2 9; do touch -a -d @1 "$IDLE_ROOT/dev/pts/$n"; done
check 50; expect "idle agent windows have not been warned early" stays "below limit"
# An agent repaint is output, not input.
for n in 2 9; do touch -m -d "@$((now + 120))" "$IDLE_ROOT/dev/pts/$n"; done
proc 200 1 2 codex
check 5; expect "warns every terminal five minutes before stop" stays "warned terminals"
for n in 2 9; do
  if ! grep -q 'Idle shutdown within 5 minutes' "$IDLE_ROOT/dev/pts/$n"; then
    echo "FAIL missing warning on terminal $n"
    failed=1
  fi
done
check 2; expect "does not warn twice in one idle period" stays "within warning period"
check 3; expect "an idle agent window still powers off" stops

new
touch -a -d @1 "$IDLE_ROOT/dev/pts/8"
check 60; expect "missed warning tick still gives a terminal notice" stays "warned terminals"
check 5; expect "late notice still gets five minutes" stops

# Opening a terminal is not typing.
new
check 5
for n in 3 4 5; do open_terminal "pts/$n" 100; done
check 5; expect "three new terminal windows are not typing" stays "below limit"
check 45; expect "untouched new windows are warned" stays "warned terminals"
check 5; expect "untouched new windows do not hold the machine" stops
new
echo tty1 > "$IDLE_ROOT/ps"
open_terminal tty1 2
open_terminal ttyS0 2
check 5; expect "the first check after boot sees no typing on the consoles" stays "below limit"
check 50; expect "consoles nobody typed on are warned" stays "warned terminals"
check 5; expect "consoles nobody typed on stop" stops
new
check 55
open_terminal pts/6 60
type_in pts/6 200
check 5; expect "typing in a terminal opened since the last check stays" stays "tty:input"
check 55; expect "that terminal is warned when the typing ends" stays "warned terminals"
check 5; expect "and then stops" stops
new
open_terminal pts/7 10
type_in pts/7 100
check 5; expect "typing before the first check after boot stays" stays "tty:input"
new
check 5
open_terminal pts/7 10
type_in pts/7 100
check 5; expect "typing in a terminal stays" stays "tty:input"
# The window is closed and another one gets the same number.
open_terminal pts/7 200
check 5; expect "a terminal number used again is not typing" stays "below limit"
type_in pts/7 100
check 5; expect "typing in the terminal that reuses the number stays" stays "tty:input"
new
check 5
open_terminal pts/8 100
echo "$((now + 250))" > "$IDLE_ROOT/ctime/8"
check 5; expect "a terminal whose mode changed after its last input is not typing" stays "below limit"
new
check 5
open_terminal pts/8 100
type_in pts/8 200
printf '#!/bin/sh\nexit 1\n' > "$bin/nostat" && chmod +x "$bin/nostat"
now=$((now + 300)) up=$((up + 300))
echo "$up.00 0.00" > "$IDLE_ROOT/proc/uptime"
out=$(NOW=$now SS=$bin/ss PS_CMD=$bin/ps STAT_CMD=$bin/nostat JOURNALCTL=$bin/journalctl POWEROFF=$bin/poweroff \
  "$IDLE_ROOT/usr/local/sbin/idle-stop-guard" 2>&1) || true
expect "terminal times that cannot be read are not typing" stays "below limit"

# A limit shorter than one check: the warning waits for the last fifth of the limit.
new
sed -i 's/^IDLE_MINUTES=.*/IDLE_MINUTES=2/' "$IDLE_ROOT/etc/idle-stop.conf"
open_terminal pts/1 0
check 1; expect "a 2-minute limit does not warn at once" stays "below limit"
now=$((now + 35)) up=$((up + 35))
check 0; expect "a 2-minute limit does not warn before its last fifth" stays "below limit"
now=$((now + 1)) up=$((up + 1))
check 0; expect "a 2-minute limit warns in its last fifth" stays "warned terminals"
grep -q 'Idle shutdown within 5 minutes' "$IDLE_ROOT/dev/pts/1" || { echo 'FAIL missing warning with a short limit'; failed=1; }
now=$((now + 23)) up=$((up + 23))
check 0; expect "a 2-minute limit waits out the fifth after the warning" stays "within warning period"
now=$((now + 1)) up=$((up + 1))
check 0; expect "a 2-minute limit stops when limit and fifth have passed" stops "limit=2m"
new
sed -i 's/^IDLE_MINUTES=.*/IDLE_MINUTES=2/' "$IDLE_ROOT/etc/idle-stop.conf"
open_terminal pts/1 0
check 5; expect "a 2-minute limit warns at the first real check" stays "warned terminals"
check 5; expect "a 2-minute limit stops one check later" stops
new
sed -i 's/^IDLE_MINUTES=.*/IDLE_MINUTES=2/' "$IDLE_ROOT/etc/idle-stop.conf"
check 5; expect "a 2-minute limit without a terminal stops at the first check" stops
new
sed -i 's/^IDLE_MINUTES=.*/IDLE_MINUTES=5/' "$IDLE_ROOT/etc/idle-stop.conf"
open_terminal pts/1 0
check 5; expect "a 5-minute limit warns at the first check" stays "warned terminals"
check 5; expect "a 5-minute limit stops one check later" stops

new
echo $((1000000 + 7200)) > "$IDLE_ROOT/run/keep-awake"
check 60; expect "keep-awake stays" stays "keep-awake"
check 60; expect "keep-awake that has passed stops" stops
new
echo soon > "$IDLE_ROOT/run/keep-awake"
check 60; expect "keep-awake that is not a time is ignored" stops

new
rm "$IDLE_ROOT/proc/loadavg"
fake broken 'exit 1'
now=$((now + 3600))
echo "3600.00 0" > "$IDLE_ROOT/proc/uptime"
out=$(NOW=$now SS=$bin/broken PS_CMD=$bin/broken JOURNALCTL=$bin/broken POWEROFF=$bin/poweroff \
  "$IDLE_ROOT/usr/local/sbin/idle-stop-guard" 2>&1)
expect "unreadable signals count as idle" stops
new
: > "$IDLE_ROOT/run/idle-stop"
check 60; expect "state that cannot be written stops" stops

new
rm -f "$IDLE_ROOT/proc/uptime"
printf '#!/bin/sh\nexit 1\n' > "$IDLE_ROOT/usr/local/sbin/idle-stop"
touch "$IDLE_ROOT/dev/pts/2"
guard() { out=$(POWEROFF=$bin/poweroff PS_CMD=$bin/ps "$IDLE_ROOT/usr/local/sbin/idle-stop-guard" 2>&1); }
for _ in {1..11}; do guard; done
expect "11 failed checks stay" stays "11 of 12"
if ! grep -q 'Shutdown in 5 minutes: the idle check is unavailable' "$IDLE_ROOT/dev/pts/2"; then
  echo 'FAIL missing warning before the idle-check fail-safe stop'
  failed=1
fi
proc 4242 1 0 node /opt/tools/bin/claude
guard
expect "a failed check does not stop while an agent runs" stays "failed 12 times, agent 4242"
rm -rf "$IDLE_ROOT/proc/4242"
mv "$IDLE_ROOT/usr/local/sbin/idle-stop-terminals" "$IDLE_ROOT/usr/local/sbin/idle-stop-terminals.away"
guard
expect "a failed check does not stop when agents cannot be looked for" stays "agent unknown"
mv "$IDLE_ROOT/usr/local/sbin/idle-stop-terminals.away" "$IDLE_ROOT/usr/local/sbin/idle-stop-terminals"
guard
expect "failed checks stop when no agent runs" stops "failed 14 times"

# An agent that works keeps the machine up; one that sits at its prompt does not.
agent_conn() { # pid local peer bytes-sent bytes-received: one connection of that process
  # LAST="ms-since-sent ms-since-received"; without it the last data was received, as after an answer.
  # shellcheck disable=SC2086  # two words
  printf '0 0 %s %s users:(("node",pid=%s,fd=20))\n\t cubic bytes_acked:%s bytes_received:%s lastsnd:%s lastrcv:%s\n' \
    "$2" "$3" "$1" "$4" "$5" ${LAST:-900 700} >> "$IDLE_ROOT/ss"
}
new
proc 100 1 1 claude
check 5; expect "an agent at its prompt since boot is idle" stays "below limit"
proc 100 1 5 claude
check 5; expect "the moving display of a running turn is work" stays "agent:pid=100,cpu=4s"
proc 100 1 6 claude
check 5; expect "the display of a prompt is not" stays "below limit"
check 50; expect "  and 55 minutes after the turn it still runs" stays
check 5; expect "  and it stops a full hour after the turn" stops

new
proc 100 1 1 codex
check 5
STARTED=400 proc 101 100 0 sleep 7000
check 5; expect "a program an agent started is work when it begins" stays "agent:pid=100,started=101"
check 5; expect "  later it counts by what it does, not by being there" stays "below limit"
new
STARTED=200 proc 100 1 0 node /x/miniplayer.js run "a one-shot run"
check 5; expect "an agent that began since the last check is work" stays "agent:pid=100,started=100"
new
proc 300 1 1 bash
check 5
STARTED=400 proc 301 300 0 sleep 7000
check 5; expect "a program that no agent started is not" stays "below limit"

new
proc 100 1 1 miniplayer
agent_conn 100 10.0.0.2:40000 203.0.113.5:443 3000 5000
check 5; expect "a new connection with a small exchange is not work" stays "below limit"
: > "$IDLE_ROOT/ss"; agent_conn 100 10.0.0.2:40000 203.0.113.5:443 43000 5100
check 5; expect "a request that an agent sent is work" stays "agent:pid=100,sent=40000"
check 5; expect "  the silent wait for its answer moves nothing" stays "below limit"
: > "$IDLE_ROOT/ss"; agent_conn 100 10.0.0.2:40000 203.0.113.5:443 43100 9100
check 5; expect "an answer that streams in is work" stays "agent:pid=100,received=4000"
check 55; expect "  55 minutes later it still runs" stays
check 5; expect "  and it stops a full hour after the last byte" stops
new
proc 100 1 1 miniplayer
agent_conn 100 10.0.0.2:40000 203.0.113.5:443 1000 4000
check 5
: > "$IDLE_ROOT/ss"; LAST="1000 200000" agent_conn 100 10.0.0.2:40000 203.0.113.5:443 41000 4000
check 5; expect "a request goes out to a model that thinks in silence" stays "agent:pid=100,sent=40000"
for n in 1 2 3 4 5 6 7 8 9 10 11 12 13 14; do
  : > "$IDLE_ROOT/ss"; LAST="$((n * 300000)) $((n * 300000 + 200000))" agent_conn 100 10.0.0.2:40000 203.0.113.5:443 41000 4000
  check 5
done
expect "  70 minutes later the open request still keeps the machine on" stays "agent:pid=100,waiting"
: > "$IDLE_ROOT/ss"; LAST="4500000 1000" agent_conn 100 10.0.0.2:40000 203.0.113.5:443 41000 4600
check 5; expect "  a short answer ends the wait" stays "below limit"
check 50; expect "  and 55 minutes after it the machine still runs" stays
check 5; expect "  and stops a full hour after it" stops
new
proc 100 1 1 claude
agent_conn 100 10.0.0.2:40000 203.0.113.5:443 1000 4000
check 5
: > "$IDLE_ROOT/ss"; LAST="59004 58349" agent_conn 100 10.0.0.2:40000 203.0.113.5:443 173000 6800
check 5; expect "a turn that ended between two checks" stays "agent:pid=100,sent=172000"
: > "$IDLE_ROOT/ss"; LAST="359004 358349" agent_conn 100 10.0.0.2:40000 203.0.113.5:443 173000 6800
check 5; expect "  leaves a kept connection that is no open request" stays "below limit"
check 50; expect "  so the machine stops an hour after the turn (1)" stays
check 5; expect "  so the machine stops an hour after the turn (2)" stops
new
proc 100 1 1 agy
agent_conn 100 10.0.0.2:40000 203.0.113.5:443 1000 4000
check 5
: > "$IDLE_ROOT/ss"; LAST="1000 200000" agent_conn 100 10.0.0.2:40000 203.0.113.5:443 3000 4000
check 5; expect "a small thing sent last is no open request" stays "below limit"
: > "$IDLE_ROOT/ss"; LAST="1000 1000" agent_conn 100 10.0.0.2:40000 203.0.113.5:443 50000 4000
check 5
: > "$IDLE_ROOT/ss"; LAST="301000 301000" agent_conn 100 10.0.0.2:40000 203.0.113.5:443 50000 4000
check 5; expect "sent and received in the same moment is no open request" stays "below limit"
new
proc 100 1 1 codex
agent_conn 100 10.0.0.2:40000 203.0.113.5:443 1000 1000
check 5
for n in 1 2 3; do
  : > "$IDLE_ROOT/ss"; agent_conn 100 10.0.0.2:40000 203.0.113.5:443 $((1000 + n * 7500)) $((1000 + n * 8500))
  check 5; expect "an idle agent that asks a server for news every minute is idle ($n)" stays "below limit"
done
new
proc 100 1 1 codex
proc 101 100 0 helper
agent_conn 101 127.0.0.1:40000 127.0.0.1:5000 900000 0
agent_conn 101 '[::1]:40001' '[::1]:5000' 0 900000
agent_conn 101 '[::ffff:127.0.0.1]:40002' '[::ffff:127.0.0.1]:5000' 900000 900000
agent_conn 101 10.0.0.2:40003 10.0.0.2:5000 900000 900000
check 5; expect "talk inside the machine is not work" stays "below limit"
new
proc 100 1 1 miniplayer
agent_conn 100 10.0.0.2:40000 203.0.113.5:443 1000 1000
check 5
: > "$IDLE_ROOT/ss"; agent_conn 100 10.0.0.2:40000 203.0.113.5:443 26000 91000
check 5; expect "a middle request with a long answer between two checks is work" stays "agent:pid=100,received=90000"
new
proc 100 1 1 miniplayer
agent_conn 100 10.0.0.2:40000 203.0.113.5:443 900000 900000
check 5
: > "$IDLE_ROOT/ss"; agent_conn 100 10.0.0.2:40000 203.0.113.5:443 40000 500
check 5; expect "a new connection with the addresses of an old one counts from zero" stays "agent:pid=100,sent=40000"
new
proc 100 1 1 claude
proc 101 100 0 curl
agent_conn 101 10.0.0.2:40000 203.0.113.5:443 500 800000
check 5; expect "a download by a program of an agent is work" stays "agent:pid=100,received=800000"
new
proc 300 1 1 other
agent_conn 300 10.0.0.2:40000 203.0.113.5:443 900000 900000
check 5; expect "traffic of a program that is no agent is not" stays "below limit"
new
proc 100 1 1 agy
check 5
touch "$IDLE_ROOT/ss-broken"
check 5; expect "connections that cannot be read while an agent runs: in use" stays "agent:connections-unreadable"
new
touch "$IDLE_ROOT/ss-broken"
check 60; expect "  without an agent they are not asked for" stops
new
sed -i 's/^AGENT_MIN_NET_BYTES=.*/AGENT_MIN_NET_BYTES=2000/; s/^AGENT_MIN_CPU_SECONDS=.*/AGENT_MIN_CPU_SECONDS=20/' "$IDLE_ROOT/etc/idle-stop.conf"
proc 100 1 1 claude
agent_conn 100 10.0.0.2:40000 203.0.113.5:443 100 100
check 5
proc 100 1 11 claude
: > "$IDLE_ROOT/ss"; agent_conn 100 10.0.0.2:40000 203.0.113.5:443 2600 2600
check 5; expect "both marks can be set" stays "agent:pid=100,sent=2500"

[ "$failed" -eq 0 ] && echo "all passed"
exit "$failed"
