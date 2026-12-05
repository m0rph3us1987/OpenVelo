#!/usr/bin/env bash
# mcp/run.sh — non-blocking GUI and server launcher.
#
# Detaches long-lived GUI apps or background servers (e.g. `npm run dev`)
# into their own session with std streams redirected to a log file, so the
# launching tool call returns immediately (do NOT append `&` — detachment is handled here).
#
# Usage:
#   run.sh <command> [args...]
#   start.sh <command> [args...]
# Prints the launched pid and log path, then exits 0 immediately.
set -u

if [ "$#" -eq 0 ]; then
    echo "usage: $(basename "$0") <command> [args...]" >&2
    exit 2
fi

if [ -f /etc/profile.d/openvelo-tester.sh ]; then
    # shellcheck disable=SC1091
    . /etc/profile.d/openvelo-tester.sh
fi

LOG_DIR="${OPENVELO_LOG_DIR:-/work/scratch/logs}"
mkdir -p "$LOG_DIR" 2>/dev/null || true

# Determine a clean base name for the log file: the program the command
# runs, without a directory and without characters that are awkward in a
# file name. Only the first line counts: a multi-line command (a heredoc,
# for example) must not produce a name built from the first word of every
# line. The wrappers that only prefix the program (timeout, env, ...) are
# skipped, so "timeout 290 cargo build" is logged as cargo.log.
FIRST_LINE=$(printf '%s\n' "$1" | head -n 1)
CLEAN_CMD=$(printf '%s\n' "$FIRST_LINE" | sed -E 's/^[[:space:]]*cd[[:space:]]+[^;&|]+[[:space:]]*(&&|;)[[:space:]]*//')
FIRST_TOKEN=$(printf '%s\n' "$CLEAN_CMD" | awk 'NR==1 {
  for (i = 1; i <= NF; i++) {
    w = $i
    if (w ~ /^(timeout|env|nice|nohup|stdbuf|command|exec|setsid|time)$/) {
      if (w == "timeout" && (i + 1) <= NF && $(i + 1) ~ /^[0-9]+[smhd]?$/) i++
      continue
    }
    if (w ~ /^[A-Za-z_][A-Za-z0-9_]*=/) continue
    print w
    break
  }
}')
APP_BASE=""
if [ -n "$FIRST_TOKEN" ]; then
    APP_BASE="$(basename -- "$FIRST_TOKEN")"
fi
APP_BASE="$(printf '%s' "$APP_BASE" | tr -c 'A-Za-z0-9._-' '_' | sed -E 's/^[.]+//')"
[ -z "$APP_BASE" ] && APP_BASE="app"

# Every launch gets its own log file: two runs of the same command must not
# overwrite each other's output.
LOG_FILE="$LOG_DIR/${APP_BASE}.log"
if [ -e "$LOG_FILE" ]; then
    n=2
    while [ -e "$LOG_DIR/${APP_BASE}.${n}.log" ]; do
        n=$((n + 1))
    done
    LOG_FILE="$LOG_DIR/${APP_BASE}.${n}.log"
fi

if [[ "$APP_BASE" == "chromium" || "$APP_BASE" == "google-chrome" || "$APP_BASE" == "chrome" ]]; then
    set -- "$1" "--test-type" "--disable-infobars" "--disable-session-crashed-bubble" "${@:2}"
fi

# setsid detaches the app into its own session (new process group) so the
# caller's controlling terminal / pipe is not held open by the child.
# Redirect stdin from /dev/null and both std streams to the log so the
# launching tool call sees EOF immediately and returns.
# Upon child completion, its exit code is automatically logged.
if [ "$#" -eq 1 ] && [[ "$1" =~ [[:space:]\|\&\;] ]]; then
    setsid bash -c "trap 'echo \"[exit code: \$?]\"' EXIT; $1" </dev/null >"$LOG_FILE" 2>&1 &
else
    setsid bash -c 'trap '\''echo "[exit code: $?]"'\'' EXIT; "$@"' _ "$@" </dev/null >"$LOG_FILE" 2>&1 &
fi
APP_PID=$!
disown "$APP_PID" 2>/dev/null || true

echo "launched: $* (pid=$APP_PID, log=$LOG_FILE)"
exit 0
