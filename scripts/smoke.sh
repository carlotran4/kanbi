#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
RUN_CHECKS=1
for arg in "$@"; do
  case "$arg" in
    --skip-checks)
      RUN_CHECKS=0
      ;;
    -h|--help)
      cat <<'USAGE'
Usage: ./scripts/smoke.sh [--skip-checks]

Runs the Herdr-backed end-to-end smoke test with fake harnesses. By default this also runs go fmt, go test, and
go vet first. Use --skip-checks when those baseline checks have already
passed in the same verification loop. Set KANBI_SMOKE_BIN to validate an
existing release binary instead of rebuilding Kanbi from source.
USAGE
      exit 0
      ;;
    *)
      echo "unknown argument: $arg" >&2
      echo "usage: ./scripts/smoke.sh [--skip-checks]" >&2
      exit 2
      ;;
  esac
done

TMP="$(mktemp -d)"
BIN="$TMP/kanbi"
FAKE_PI="$ROOT/scripts/fake-harnesses/pi"
FAKE_CODEX="$ROOT/scripts/fake-harnesses/codex"
FAKE_CLAUDE="$ROOT/scripts/fake-harnesses/claude"

cleanup() {
  python3 "$ROOT/scripts/herdr-fixture.py" stop "$TMP/runtime"
  rm -rf "$TMP"
}
trap cleanup EXIT

cd "$ROOT"
export GOCACHE="${GOCACHE:-/tmp/kanbi-go-build}"
if [[ "$RUN_CHECKS" == "1" ]]; then
  # Run the repository checks before exporting smoke-only Kanbi paths. Those
  # variables intentionally affect application behavior and would otherwise
  # leak into unit tests that exercise XDG and runtime configuration defaults.
  go fmt ./...
  go test ./...
  go vet ./...
fi

export KANBI_CONFIG="$TMP/config.yaml"
export KANBI_DB="$TMP/kanbi.db"
export KANBI_STATE_DIR="$TMP/state"
export KANBI_DATA_DIR="$TMP/data"
python3 "$ROOT/scripts/herdr-fixture.py" start "$TMP/runtime" 160 45
unset HERDR_SESSION HERDR_CLIENT_SOCKET_PATH HERDR_PANE_ID HERDR_TAB_ID HERDR_WORKSPACE_ID HERDR_ENV
eval "$(python3 "$ROOT/scripts/herdr-fixture.py" env "$TMP/runtime")"

cat >"$KANBI_CONFIG" <<YAML
db_path: "$KANBI_DB"
multiplexer:
  default: herdr
prompt_ready_timeout: 3s
harnesses:
  pi:
    start: ["$FAKE_PI"]
    resume: ["$FAKE_PI", "--session", "{session_ref}"]
    prompt_mode: "arg"
    session_ref: "SESSION_REF="
    prompt_ready: "PROMPT_READY"
  codex:
    start: ["$FAKE_CODEX", "--no-alt-screen"]
    resume: ["$FAKE_CODEX", "resume", "--no-alt-screen", "{session_ref}"]
    prompt_mode: "arg"
    session_ref: "SESSION_REF="
  claude:
    start: ["$FAKE_CLAUDE"]
    resume: ["$FAKE_CLAUDE", "--resume", "{session_ref}"]
    prompt_mode: "arg"
    session_ref: "SESSION_REF="
YAML

if [[ -n "${KANBI_SMOKE_BIN:-}" ]]; then
  [[ -x "$KANBI_SMOKE_BIN" ]] || { echo "KANBI_SMOKE_BIN is not executable: $KANBI_SMOKE_BIN" >&2; exit 1; }
  cp "$KANBI_SMOKE_BIN" "$BIN"
  chmod +x "$BIN"
else
  go build -buildvcs=false -o "$BIN" ./cmd/kanbi
fi

"$BIN" doctor
"$BIN" add "Smoke test ticket" --body "Verify smoke path" --harness pi
LIST_OUTPUT="$("$BIN" list)"
grep -q "T-001" <<<"$LIST_OUTPUT"
# First opens submit the prompt without an explicit flag, just like TUI Enter.
"$BIN" open T-001
"$BIN" add "Codex smoke ticket" --body "Verify codex prompt arg" --harness codex
LIST_OUTPUT="$("$BIN" list)"
grep -q "T-002" <<<"$LIST_OUTPUT"
"$BIN" open T-002
"$BIN" add "Claude smoke ticket" --body "Verify claude prompt arg" --harness claude
LIST_OUTPUT="$("$BIN" list)"
grep -q "T-003" <<<"$LIST_OUTPUT"
"$BIN" open T-003 --send-prompt

[[ "$(sqlite3 "$KANBI_DB" "select count(*) from sessions where is_active=1 and multiplexer='herdr' and mux_container_id is not null;")" == 3 ]]
[[ "$(sqlite3 "$KANBI_DB" "select count(*) from sessions where tmux_window_id is not null;")" == 0 ]]
for number in 1 2 3; do
  pane="$(sqlite3 "$KANBI_DB" "select json_extract(mux_metadata, '$.pane_id') from sessions where ticket_id=$number and is_active=1;")"
  herdr pane wait-output "$pane" --match "# T-00$number:" --source recent --timeout 5000 >/dev/null
  out="$(herdr pane read "$pane" --source recent --format text)"
  case "$number" in
    1) grep -q 'Verify smoke path' <<<"$out" ;;
    2) grep -q 'Verify codex prompt arg' <<<"$out" ;;
    3) grep -q 'Verify claude prompt arg' <<<"$out" ;;
  esac
done
[[ "$(sqlite3 "$KANBI_DB" "select count(*) from sessions where is_active=1 and harness_session_ref is not null;")" == 3 ]]
# Opening a live ticket focuses its recorded container without a second attempt.
"$BIN" open T-001
[[ "$(sqlite3 "$KANBI_DB" "select count(*) from sessions where ticket_id=1;")" == 1 ]]
# Exit a raw-command pane and actually resume its stored ref into a new attempt.
old_id="$(sqlite3 "$KANBI_DB" "select id from sessions where ticket_id=1 and is_active=1;")"
old_ref="$(sqlite3 "$KANBI_DB" "select harness_session_ref from sessions where id=$old_id;")"
pane="$(sqlite3 "$KANBI_DB" "select json_extract(mux_metadata, '$.pane_id') from sessions where id=$old_id;")"
herdr pane close "$pane" >/dev/null
"$BIN" open T-001
[[ "$(sqlite3 "$KANBI_DB" "select count(*) from sessions where ticket_id=1;")" == 2 ]]
[[ "$(sqlite3 "$KANBI_DB" "select sum(is_active) from sessions where ticket_id=1;")" == 1 ]]
[[ "$(sqlite3 "$KANBI_DB" "select harness_session_ref from sessions where ticket_id=1 and is_active=1;")" == "$old_ref" ]]
pane="$(sqlite3 "$KANBI_DB" "select json_extract(mux_metadata, '$.pane_id') from sessions where ticket_id=1 and is_active=1;")"
herdr pane wait-output "$pane" --match "RESUMED $old_ref" --source recent --timeout 5000 >/dev/null
# A CLI-only first start can choose a branch on a worktree board.
git init -q -b source "$TMP/project"
git -C "$TMP/project" -c user.name=Smoke -c user.email=smoke@example.test commit -q --allow-empty -m source
"$BIN" boards add "Worktree smoke" --cwd "$TMP/project" --worktree-mode git
"$BIN" add "Worktree prompt" --board "Worktree smoke" --harness codex --body "Verify worktree launch"
if missing_branch="$("$BIN" open T-001 --board "Worktree smoke" 2>&1)"; then
  echo "worktree open succeeded without choosing a branch" >&2
  exit 1
fi
[[ "$missing_branch" == *'--branch <new-branch-name>'* ]]
[[ "$(sqlite3 "$KANBI_DB" "select count(*) from ticket_workspaces;")" == 0 ]]
touch "$TMP/project/dirty"
if dirty_source="$("$BIN" open T-001 --board "Worktree smoke" --branch smoke-ticket 2>&1)"; then
  echo "worktree open succeeded with a dirty source checkout" >&2
  exit 1
fi
[[ "$dirty_source" == *'uncommitted changes'* ]]
rm "$TMP/project/dirty"
"$BIN" open T-001 --board "Worktree smoke" --branch smoke-ticket
worktree="$(sqlite3 "$KANBI_DB" "select launch_cwd from ticket_workspaces where branch_name='smoke-ticket';")"
[[ "$(git -C "$worktree" branch --show-current)" == smoke-ticket ]]
[[ "$(git -C "$TMP/project" branch --show-current)" == source ]]
[[ "$(sqlite3 "$KANBI_DB" "select count(*) from sessions where launch_cwd='$worktree' and is_active=1;")" == 1 ]]
pane="$(sqlite3 "$KANBI_DB" "select json_extract(mux_metadata, '$.pane_id') from sessions where launch_cwd='$worktree';")"
herdr pane wait-output "$pane" --match "Verify worktree launch" --source recent --timeout 5000 >/dev/null
"$BIN" open T-001 --board "Worktree smoke"
[[ "$(sqlite3 "$KANBI_DB" "select count(*) from sessions where launch_cwd='$worktree';")" == 1 ]]
echo "smoke ok (Herdr containers, prompts, refs, focus, actual resume, preserved attempts, CLI worktrees)"

# Keep the real board running against the same isolated server and fake
# harnesses. Exercise branch repair through Enter, including stale consent.
herdr pane close "$pane" >/dev/null
cat >>"$KANBI_CONFIG" <<'YAML'
focus:
  enabled: true
  limit: 6
  workflow_keys: ["Open"]
YAML
# The board uses a gated fake Pi for scheduled launch recovery below.
cat >"$TMP/gated-pi" <<EOF
#!/bin/sh
if [ ! -f "$TMP/ready" ]; then
  echo waiting
  exec sleep 90
fi
exec "$FAKE_PI"
EOF
chmod +x "$TMP/gated-pi"
python3 - "$KANBI_CONFIG" "$FAKE_PI" "$TMP/gated-pi" <<'PYTHON'
import pathlib, sys
p = pathlib.Path(sys.argv[1])
p.write_text(p.read_text().replace(sys.argv[2], sys.argv[3]).replace('prompt_mode: "arg"', 'prompt_mode: "paste"', 1))
PYTHON
# Concurrent CLI submissions before the board starts must only record one wake.
"$BIN" operators create --name Intake --harness pi --cwd "$TMP" --fresh-each-wake >"$TMP/intake.json"
intake="$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1]))["id"])' "$TMP/intake.json")"
pids=()
for n in 1 2 3 4; do
  printf '%s' 'New item' | "$BIN" operators trigger intake --event-id fixture:42 --stdin >"$TMP/event-$n.json" &
  pids+=("$!")
done
for pid in "${pids[@]}"; do wait "$pid"; done
python3 - "$TMP"/event-*.json <<'PY'
import json, sys
events = [json.load(open(p)) for p in sys.argv[1:]]
assert sorted(e["status"] for e in events) == ["duplicate"] * 3 + ["queued"], events
assert len({e["wake_id"] for e in events}) == 1, events
PY
[[ "$(sqlite3 "$KANBI_DB" 'select count(*) from sessions where operator_id is not null')" == 0 ]]
"$BIN" operators pause "$intake"
echo 'Offline trigger PASS: four submissions, one wake, no launch'
read -r board board_tab < <(herdr workspace create --cwd "$TMP" --label recovery --focus | python3 -c 'import json,sys; r=json.load(sys.stdin)["result"]; print(r["root_pane"]["pane_id"],r["tab"]["tab_id"])')
printf -v launch 'tty > %q; exec env KANBI_INNER=1 KANBI_CONFIG=%q KANBI_DB=%q KANBI_STATE_DIR=%q KANBI_DATA_DIR=%q TERM=xterm-256color %q --board' "$TMP/board-tty" "$KANBI_CONFIG" "$KANBI_DB" "$KANBI_STATE_DIR" "$KANBI_DATA_DIR" "$BIN"
herdr pane run "$board" "$launch" >/dev/null
frame() {
  local screen
  for _ in {1..60}; do
    screen="$(herdr pane read "$board" --source visible --format text)"
    if [[ "$screen" == *"$1"* && "$screen" != *"${2:-NO_SUCH_LABEL}"* ]]; then
      printf '%s\n' "$screen"
      return
    fi
    sleep .15
  done
  printf 'Missing %s\n%s\n' "$1" "$screen" >&2
  return 1
}
key() { herdr pane send-keys "$board" "$1" >/dev/null; }
wait_db() {
  local actual
  for _ in {1..100}; do
    actual="$(sqlite3 -cmd '.timeout 2000' "$KANBI_DB" "$1")"
    [[ "$actual" == "$2" ]] && return 0
    sleep .15
  done
  echo "Expected $2, got $actual for $1" >&2
  return 1
}
resize_board() {
  python3 scripts/herdr-fixture.py resize "$TMP/runtime" "$cols" "$rows"
  for _ in {1..40}; do
    [[ "$(stty size <"$(cat "$TMP/board-tty")")" == "$rows $cols" ]] && break
    sleep .1
  done
  [[ "$(stty size <"$(cat "$TMP/board-tty")")" == "$rows $cols" ]]
}
frame 'Select board' >/dev/null
key up
key enter
frame 'Worktree prompt' >/dev/null
record="select branch_name||':'||state from ticket_workspaces where is_current=1"
active="select count(*) from sessions where workspace_id is not null and is_active=1"
branch=smoke-ticket
for size in '160 45' '80 24'; do
  read -r cols rows <<<"$size"
  resize_board
  wait_db "$active" 0
  git -C "$worktree" switch -qc "trial-$cols"
  key enter
  frame "Adopt current branch: trial-$cols"
  wait_db "$record" "$branch:repair_needed"
  git -C "$worktree" switch -q "$branch"
  key esc
  frame 'Worktree prompt' 'Session repair needed' >/dev/null
  wait_db "$record" "$branch:ready"
  git -C "$worktree" branch -m "rename-$cols"
  key enter
  frame "Adopt current branch: rename-$cols"
  git -C "$worktree" branch -m "final-$cols"
  key a
  frame 'checked-out branch changed'
  wait_db "$record" "$branch:repair_needed"
  key esc
  frame 'Worktree prompt' 'Session repair needed' >/dev/null
  key enter
  branch="final-$cols"
  repair_frame="$(frame "Adopt current branch: $branch")"
  printf '%s\n' "$repair_frame"
  [[ "$repair_frame" == *"Switch back and retry"* && "$repair_frame" == *"c  cancel"* ]]
  key a
  wait_db "$record" "$branch:ready"
  frame 'Worktree prompt' 'Session repair needed' >/dev/null
  key enter
  # A launch claim is active before its Herdr pane identity is committed.
  wait_db "$active and json_extract(mux_metadata,'$.pane_id') is not null" 1
  pane="$(sqlite3 "$KANBI_DB" "select json_extract(mux_metadata,'$.pane_id') from sessions where workspace_id is not null and is_active=1")"
  herdr pane wait-output "$pane" --match 'FAKE_CODEX_START' --source recent --timeout 10000 >/dev/null
  wait_db "$active and harness_session_ref is not null" 1
  herdr pane close "$pane" >/dev/null
  herdr tab focus "$board_tab" >/dev/null
  echo "Real worktree recovery PASS ${cols}x${rows}: switch back, stale adoption refused, adopted $branch, reopened"
done
wait_db 'select count(*) from sessions where workspace_id is not null' 3

# Exercise resume-and-send after a rename. The application unpauses before
# opening the session, so adoption must finish the original handoff itself.
wait_db "$active" 0
key p
frame 'Pause T-001' >/dev/null
herdr pane send-text "$board" waiting >/dev/null
key tab
herdr pane send-text "$board" prepared >/dev/null
key tab
herdr pane send-text "$board" checkpoint420 >/dev/null
frame 'checkpoint420' >/dev/null
key ctrl+s
frame 'paused T-001' >/dev/null
git -C "$worktree" branch -m handoff-branch
key enter
frame 'resume + send handoff'
key s
frame 'Adopt current branch: handoff-branch'
key a
wait_db "$record" 'handoff-branch:ready'
wait_db "$active and json_extract(mux_metadata,'$.pane_id') is not null" 1
pane="$(sqlite3 "$KANBI_DB" "select json_extract(mux_metadata,'$.pane_id') from sessions where workspace_id is not null and is_active=1")"
herdr pane wait-output "$pane" --match 'CODEX_RECEIVED:checkpoint420' --source recent --timeout 10000 >/dev/null
received="$(herdr pane read "$pane" --source recent --format text)"
printf '%s\n' "$received"
[[ "$(grep -c 'CODEX_RECEIVED:checkpoint420' <<<"$received")" == 1 ]]
wait_db 'select count(*) from sessions where workspace_id is not null' 4
echo 'Paused branch adoption PASS: reopened once and delivered the saved checkpoint once'

herdr tab focus "$board_tab" >/dev/null
"$BIN" operators create --name Recovery --harness pi --cwd "$TMP" --schedule '0 0 1 1 *' --timezone UTC --fresh-each-wake --prompt 'Inspect fixture'
tick() {
  sqlite3 -cmd '.timeout 2000' "$KANBI_DB" "update operators set next_wake='2000-01-01 00:00:00+00:00' where name='Recovery'"
}
tick
wait_db "select count(*) from operators where last_error like '%readiness timeout%' and retry_session_id is not null" 1
herdr tab focus "$board_tab" >/dev/null
key shift+o
frame 'Retry ' >/dev/null
for size in '160 45' '80 24'; do
  read -r cols rows <<<"$size"
  resize_board
  screen="$(frame 'Retry ')"
  printf '%s\n' "$screen"
  [[ "$screen" == *Recovery* && "$screen" == *failed* ]]
  echo "Scheduled retry card PASS ${cols}x${rows}"
done
touch "$TMP/ready"
sleep 3
attempts='select count(*) from sessions where operator_id is not null'
wait_db "$attempts" 1
tick
wait_db "select count(*) from session_messages where recipient<0 and request_key like 'operator-wake-%'" 1
wait_db "$attempts" 2
wait_db "$attempts and is_active=0 and status='error'" 1
"$BIN" operators list | tee "$TMP/operators.json"
python3 - "$TMP/operators.json" <<'PY'
import json, sys
op, = [o for o in json.load(open(sys.argv[1])) if o["name"] == "Recovery"]
assert op["fresh_each_wake"] and not op["last_error"]
PY
echo 'Scheduled fresh recovery PASS: two attempts, one wake'

herdr tab focus "$board_tab" >/dev/null
event="select state from operator_wakeups where operator_id=$intake and event_id='fixture:42'"
wait_db "$event" pending
for size in '160 45' '80 24'; do
  read -r cols rows <<<"$size"
  resize_board
  screen="$(frame 'Schedule paused')"
  printf '%s\n' "$screen"
  [[ "$screen" == *Intake* ]]
  echo "Paused trigger PASS ${cols}x${rows}"
done
"$BIN" operators resume "$intake"
wait_db "$event" queued
"$BIN" operators trigger "operator:$intake" --event-id fixture:42 --prompt 'New item' | grep -q duplicate
wait_db "select count(*) from sessions where operator_id=$intake" 1
wait_db "select count(*) from session_messages where recipient=-$intake and body like '%fixture:42%New item%'" 1
"$BIN" operators wakeups list "$intake"
echo 'Trigger recovery PASS: resumed with one attempt and one mailbox entry'
