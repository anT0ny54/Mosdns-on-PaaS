#!/bin/sh
# Runs the real entrypoint.sh against fake mosdns/doh-gateway children and
# checks the supervision behavior. Usage: sh ./test-entrypoint.sh
# Set TEST_SHELL to run the entrypoint under another shell (e.g. busybox sh).
set -u

DIR=$(cd "$(dirname "$0")" && pwd) || { echo "test-entrypoint: cannot resolve the script directory" >&2; exit 1; }
SHELL_UNDER_TEST="${TEST_SHELL:-sh}"
# Exit before anything is written: with TMP empty, the fixtures below would be
# created at the filesystem root.
TMP=$(mktemp -d "${TMPDIR:-/tmp}/mosdns-entrypoint.XXXXXX") || { echo "test-entrypoint: cannot create a temporary directory" >&2; exit 1; }
# KILL, not TERM: the "stubborn" fake child ignores TERM, and a failed run must
# not leave it behind.
# Cleanup kills only fakes that still belong to this run. A recorded PID may
# have been reused by an unrelated process, so each candidate must still carry
# this run's FAKE_DIR in its environment (exec keeps the environment).
kill_leftover_fakes() {
  for f in "$TMP"/*.pid; do
    [ -f "$f" ] || continue
    p=$(cat "$f" 2>/dev/null) || continue
    [ -n "$p" ] || continue
    if [ -r "/proc/$p/environ" ] &&
       tr '\0' '\n' < "/proc/$p/environ" 2>/dev/null | grep -qxF "FAKE_DIR=$TMP"; then
      kill -KILL "$p" 2>/dev/null || true
    fi
  done
}
trap 'kill_leftover_fakes; rm -rf "$TMP"' EXIT
# A shell killed by a signal does not run its EXIT trap (confirmed with dash), so
# route HUP/INT/TERM through exit to let the cleanup above run.
trap 'exit 1' HUP INT TERM
fail=0

# Fake children record their PID, then behave as requested via $MODE files.
cat > "$TMP/fake" <<'FAKE'
#!/bin/sh
name=$(basename "$0")
echo $$ > "$FAKE_DIR/$name.pid"
mode=$(cat "$FAKE_DIR/$name.mode" 2>/dev/null || echo run)
case "$mode" in
  exit) sleep "${FAKE_EXIT_AFTER:-1}"; exit 3 ;;
  # An ignored signal stays ignored across exec, so this is a TERM-proof
  # process with the recorded PID and no child that a KILL would orphan.
  stubborn) trap '' TERM; exec sleep 3600 ;;
  startup-term) kill -TERM "$PPID" 2>/dev/null || true; trap 'exit 0' TERM; while :; do sleep 1 & wait $!; done ;;
  *) trap 'exit 0' TERM; while :; do sleep 1 & wait $!; done ;;
esac
FAKE
chmod +x "$TMP/fake"
cp "$TMP/fake" "$TMP/mosdns"
cp "$TMP/fake" "$TMP/gateway"

run_entry() { # $1 = mosdns mode, $2 = gateway mode
  rm -f "$TMP"/*.pid
  echo "$1" > "$TMP/mosdns.mode"
  echo "$2" > "$TMP/gateway.mode"
  FAKE_DIR="$TMP" MOSDNS_BIN="$TMP/mosdns" GATEWAY_BIN="$TMP/gateway" \
    MOSDNS_DIR="$TMP/dir" MOSDNS_CONFIG="$TMP/cfg" \
    $SHELL_UNDER_TEST "$DIR/entrypoint.sh" >"$TMP/out" 2>&1 &
  ENTRY=$!
  i=0
  while [ ! -s "$TMP/mosdns.pid" ] || [ ! -s "$TMP/gateway.pid" ]; do
    i=$((i + 1)); [ "$i" -gt 50 ] && break; sleep 0.1
  done
  if [ ! -s "$TMP/mosdns.pid" ] || [ ! -s "$TMP/gateway.pid" ]; then
    echo "FAIL entrypoint did not start both children" >&2
    cat "$TMP/out" >&2
    fail=1
  fi
}

# Writes a stand-in for a missing binary. It records its PID, waits (up to
# 2 s) until the companion child has recorded its PID, then execs the missing
# path, so the companion is already running when the exec fails. BusyBox ash may
# report a missing first background command before its companion is scheduled,
# so the wait is needed for teardown to be tested against a real child.
write_delayed_missing() { # $1 = wrapper name, $2 = companion PID file, $3 = missing binary
  cat > "$TMP/$1" <<EOF
#!/bin/sh
echo \$\$ > "$TMP/$1.pid"
i=0
while [ ! -s "$2" ]; do
  i=\$((i + 1))
  if [ "\$i" -ge 40 ]; then
    echo "timed out waiting for companion PID" >&2
    exit 125
  fi
  sleep 0.05
done
exec "$3"
EOF
  chmod +x "$TMP/$1"
}

run_entry_with_missing_child() { # $1 = mosdns or gateway
  missing=$1
  rm -f "$TMP"/*.pid
  echo run > "$TMP/mosdns.mode"
  echo run > "$TMP/gateway.mode"
  mosdns_path="$TMP/mosdns"
  gateway_path="$TMP/gateway"
  if [ "$missing" = mosdns ]; then
    write_delayed_missing delayed-missing-mosdns "$TMP/gateway.pid" "$TMP/missing-mosdns"
    mosdns_path="$TMP/delayed-missing-mosdns"
    live_child=gateway
  else
    write_delayed_missing delayed-missing-gateway "$TMP/mosdns.pid" "$TMP/missing-gateway"
    gateway_path="$TMP/delayed-missing-gateway"
    live_child=mosdns
  fi
  FAKE_DIR="$TMP" MOSDNS_BIN="$mosdns_path" GATEWAY_BIN="$gateway_path" \
    MOSDNS_DIR="$TMP/dir" MOSDNS_CONFIG="$TMP/cfg" \
    $SHELL_UNDER_TEST "$DIR/entrypoint.sh" >"$TMP/out" 2>&1 &
  ENTRY=$!
  i=0
  while [ ! -s "$TMP/$live_child.pid" ]; do
    i=$((i + 1)); [ "$i" -gt 50 ] && break; sleep 0.1
  done
  if [ ! -s "$TMP/$live_child.pid" ]; then
    echo "FAIL missing-$missing scenario did not start its companion $live_child child" >&2
    cat "$TMP/out" >&2
    fail=1
  fi
}

entry_alive() {
  kill -0 "$ENTRY" 2>/dev/null || return 1
  [ -r "/proc/$ENTRY/stat" ] || return 0
  read -r entry_stat < "/proc/$ENTRY/stat" 2>/dev/null || return 0
  entry_stat=${entry_stat##*) }
  case "$entry_stat" in
    Z*|X*) return 1 ;;
  esac
  return 0
}

wait_exit() { # $1 = max seconds; sets RC, or RC=timeout
  i=0
  while entry_alive; do
    i=$((i + 1))
    if [ "$i" -gt $(($1 * 10)) ]; then
      RC=timeout
      kill -KILL "$ENTRY" 2>/dev/null || true
      wait "$ENTRY" 2>/dev/null || true
      return
    fi
    sleep 0.1
  done
  wait "$ENTRY"; RC=$?
}

check() { # $1 = name, $2 = expected rc
  if [ "$RC" = "$2" ]; then echo "ok   $1"; else echo "FAIL $1 (rc=$RC, want $2)"; fail=1; fi
}

# After the entrypoint has exited, no child it started may still be running.
# This is what proves "stops the other child" and "KILL after the grace period"
# (an exit code alone cannot). Every recorded PID is checked, including the
# wrappers that stand in for a missing binary (delayed-missing-*.pid). Polled
# briefly in case a process is still going away; the entrypoint reaps its
# children, so a finished one is not a zombie.
children_gone() {
  i=0
  while :; do
    alive=0
    for f in "$TMP"/*.pid; do
      [ -f "$f" ] || continue
      p=$(cat "$f" 2>/dev/null) || continue
      if [ -n "$p" ] && kill -0 "$p" 2>/dev/null; then alive=1; fi
    done
    [ "$alive" = 0 ] && return 0
    i=$((i + 1)); [ "$i" -gt 20 ] && return 1
    sleep 0.1
  done
}

check_gone() { # $1 = name
  if children_gone; then echo "ok   $1: no child left running"; else echo "FAIL $1: a child is still running"; fail=1; fi
}

check_missing_binary() { # $1 = mosdns or gateway
  missing_path="$TMP/missing-$1"
  if grep -F "$missing_path" "$TMP/out" >/dev/null 2>&1; then
    echo "ok   missing $1 executable reported"
  else
    echo "FAIL missing $1 executable diagnostic absent"
    cat "$TMP/out" >&2
    fail=1
  fi
}

# 1. TERM stops both children and exits 0.
run_entry run run
kill -TERM "$ENTRY"; wait_exit 10
check "TERM shutdown exits 0" 0
check_gone "TERM shutdown exits 0"

# 2. The gateway sends TERM as soon as it starts. The entrypoint must defer
#    handling until both background PIDs are recorded, then stop both children.
#    Repeat to exercise the narrow fork/PID-assignment window.
startup_trial=0
while [ "$startup_trial" -lt 5 ]; do
  run_entry run startup-term
  wait_exit 10
  if [ "$RC" != 0 ]; then
    echo "FAIL startup TERM exits $RC, want 0"
    fail=1
  fi
  if ! children_gone; then
    echo "FAIL startup TERM trial $((startup_trial + 1)): a child is still running"
    fail=1
  fi
  startup_trial=$((startup_trial + 1))
done
if [ "$fail" = 0 ]; then echo "ok   startup TERM deferred and both children stopped (5 trials)"; fi

# 3. MosDNS killed by a signal: entrypoint must notice, stop the gateway, exit 1.
run_entry run run
kill -KILL "$(cat "$TMP/mosdns.pid")"; wait_exit 10
check "SIGKILLed MosDNS detected" 1
check_gone "SIGKILLed MosDNS detected"

# 4. Gateway killed by a signal.
run_entry run run
kill -KILL "$(cat "$TMP/gateway.pid")"; wait_exit 10
check "SIGKILLed gateway detected" 1
check_gone "SIGKILLed gateway detected"

# 5. A child that exits on its own.
run_entry run exit
wait_exit 10
check "exiting gateway detected" 1
check_gone "exiting gateway detected"

# 6. TERM can race with the next one-second supervision poll. If a child has
#    already exited, the signal handler must preserve the crash exit status.
FAKE_EXIT_AFTER=0.15 run_entry exit run
sleep 0.35
kill -TERM "$ENTRY"
wait_exit 10
check "TERM after child exit keeps exit 1" 1
check_gone "TERM after child exit keeps exit 1"

# 7. A child that ignores TERM is KILLed after the grace period.
run_entry stubborn run
sleep 0.5
kill -TERM "$ENTRY"
sleep 1
kill -TERM "$ENTRY" 2>/dev/null || true
wait_exit 15
check "stubborn child escalated to KILL" 0
check_gone "stubborn child escalated to KILL"

# 8. MosDNS exits on its own while the gateway ignores TERM: the gateway is
#    KILLed after its grace period and the exit code stays 1.
run_entry exit stubborn
wait_exit 15
check "exiting MosDNS, stubborn gateway escalated to KILL" 1
check_gone "exiting MosDNS, stubborn gateway escalated to KILL"

# 9. A TERM that arrives during the crash teardown must not turn exit 1 into 0.
run_entry exit stubborn
sleep 2
kill -TERM "$ENTRY" 2>/dev/null; wait_exit 15
check "TERM during crash teardown keeps exit 1" 1
check_gone "TERM during crash teardown keeps exit 1"

# 10-11. A missing child binary must be detected, and the other child stopped.
run_entry_with_missing_child mosdns
wait_exit 10
check "missing MosDNS binary detected" 1
check_missing_binary mosdns
check_gone "missing MosDNS binary detected"

run_entry_with_missing_child gateway
wait_exit 10
check "missing gateway binary detected" 1
check_missing_binary gateway
check_gone "missing gateway binary detected"

exit "$fail"
