#!/usr/bin/env bash
# Tests the idle stop of startup.sh with fake /proc, ss, ps, journal and poweroff. No root, no waiting.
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
fake ss 'cat "$IDLE_ROOT/ss" 2>/dev/null'
fake ps 'cat "$IDLE_ROOT/ps" 2>/dev/null'
fake journalctl 'cat "$IDLE_ROOT/journal" 2>/dev/null'
fake poweroff 'touch "$IDLE_ROOT/off"'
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
  out=$(NOW=$now SS=$bin/ss PS_CMD=$bin/ps JOURNALCTL=$bin/journalctl POWEROFF=$bin/poweroff \
    "$IDLE_ROOT/usr/local/sbin/idle-stop-guard" 2>&1) || true
}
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
proc() { # pid ppid cpu-seconds args...
  local d=$IDLE_ROOT/proc/$1
  mkdir -p "$d"
  echo "$1 (a (b) c) S $2 0 0 0 0 0 0 0 0 0 $(($3 * $(getconf CLK_TCK))) 0 0 0 0 0 0 0 $1 0 0" > "$d/stat"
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
  proc 100 1 105 "/usr/bin/$name"
  check 60; expect "idle $name TUI stops" stops
done
new
proc 100 1 100 node /x/bin/miniplayer.js chat
check 60; expect "agent run by node stays" stays "agent:"
new
proc 100 1 100 lmctl worker
check 60; expect "lmctl worker stays" stays "agent:"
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
  if ! grep -q 'Idle shutdown in 5 minutes' "$IDLE_ROOT/dev/pts/$n"; then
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
guard
expect "12 failed checks stop" stops "failed 12 times"

[ "$failed" -eq 0 ] && echo "all passed"
exit "$failed"
