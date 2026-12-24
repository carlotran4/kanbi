#!/usr/bin/env bash
# Opt-in real Herdr UI check. Uses only a workspace/database created by this run.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
UI="$ROOT/.agents/skills/kanbi-ui-validation/scripts/ui-session.sh"
if [[ "${1:-}" == --help || "${1:-}" == -h ]]; then
  echo 'Usage: ./scripts/herdr-ui-smoke.sh'
  echo 'Uses an isolated Herdr server/client. Checks real Kanbi navigation, editing, capture and cleanup.'
  exit 0
fi
(($# == 0)) || { echo 'No arguments accepted' >&2; exit 2; }
WORK="$(mktemp -d "${TMPDIR:-/tmp}/kanbi-herdr-ui-smoke.XXXXXX")"
export KANBI_UI_WORKDIR="$WORK/fixture" KANBI_UI_RUNTIME=herdr
cleanup() {
  if "$UI" stop; then
    rm -rf "$WORK"
  else
    echo "cleanup failed; retained fixture and runtime IDs at $WORK" >&2
  fi
}
trap cleanup EXIT

"$UI" start

frame_has() {
  local expected="$1" forbidden="${2:-}" frame
  for attempt in {1..30}; do
    frame="$("$UI" capture)"
    if [[ "$frame" == *"$expected"* && ( -z "$forbidden" || "$frame" != *"$forbidden"* ) ]]; then
      return 0
    fi
    sleep 0.1
  done
  printf 'Expected frame text: %s; unexpected text must be absent: %s\n%s\n' "$expected" "${forbidden:-<none>}" "$frame" >&2
  return 1
}
frame_has 'Select board'
"$UI" key Enter
frame_has 'KANBI / MASTER'
"$UI" key '?'
frame_has 'KEYBINDINGS AND LEGEND'
"$UI" key Escape b
frame_has 'Select board'
"$UI" key Down Enter
frame_has 'KANBI / AGENT-KANBAN'
"$UI" key e Home
frame_has 'editing title'
# Herdr acknowledging input is not the same as Kanbi rendering the new draft.
"$UI" text 'Herdr UI smoke X'
frame_has 'Herdr UI smoke X'
"$UI" key Backspace
frame_has 'Herdr UI smoke' 'Herdr UI smoke X'
"$UI" key C-s
# A title in the editor is not evidence that the save has finished.
frame_has 'updated T-' 'editing title'
DB="$("$UI" fixture-path)"
saved_count="$(sqlite3 "$DB" "select count(*) from tickets where title like 'Herdr UI smoke %' and title not like 'Herdr UI smoke X%';")"
if [[ "$saved_count" != 1 ]]; then
  printf 'Expected one saved smoke title after Backspace, found %s\n' "$saved_count" >&2
  exit 1
fi
# Changing inherited context must not redirect a recorded fixture to another server.
HERDR_SOCKET_PATH="$WORK/absent.sock" HERDR_SESSION=absent HERDR_PANE_ID=absent "$UI" capture >"$WORK/frame.txt"
"$UI" capture --ansi >"$WORK/frame.ansi"
python3 - "$WORK/frame.ansi" <<'PY'
import sys
assert '\x1b[' in open(sys.argv[1]).read(), 'capture lost ANSI styling'
PY

"$UI" status
# A sibling test tab is independently addressable while the board stays live.
SOCKET="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["socket"])' "$KANBI_UI_WORKDIR/herdr-runtime.json")"
SPACE="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["workspace"])' "$KANBI_UI_WORKDIR/herdr-runtime.json")"
herdr_test() { env -u HERDR_SESSION -u HERDR_CLIENT_SOCKET_PATH HERDR_SOCKET_PATH="$SOCKET" herdr "$@"; }
TAB="$(herdr_test tab create --workspace "$SPACE" --cwd "$WORK" --label smoke-shell --no-focus)"
PANE="$(python3 -c 'import json,sys; print(json.load(sys.stdin)["result"]["root_pane"]["pane_id"])' <<<"$TAB")"
herdr_test pane run "$PANE" 'printf "KANBI_TEST_TAB_READY\n"'
herdr_test pane wait-output "$PANE" --regex '(?m)^KANBI_TEST_TAB_READY\r?$' --source recent --timeout 5000 >/dev/null
frame_has 'KANBI / AGENT-KANBAN'

# Exact-size check resizes the actual Herdr client, then the application's PTY.
"$UI" resize 80 24
frame_has 'KANBI / AGENT-KANBAN'
"$UI" capture >"$WORK/narrow-frame.txt"
python3 - "$WORK/narrow-frame.txt" <<'PYFRAME'
import sys
frame=open(sys.argv[1]).read().splitlines()
assert len(frame)<=24, f'visible capture exceeds 24 rows: {len(frame)}'
assert any('?:help' in row for row in frame), 'footer clipped at 80x24'
PYFRAME
"$UI" key '?'
frame_has 'KEYBINDINGS AND LEGEND'
"$UI" capture >"$WORK/narrow-help.txt"
if grep -q 'move resumable session' "$WORK/narrow-help.txt"; then
  echo 'retired multiplexer migration action is still advertised' >&2; exit 1
fi
"$UI" key Escape j l
frame_has 'KANBI / AGENT-KANBAN'
"$UI" resize 160 45
frame_has 'KANBI / AGENT-KANBAN'
# Use the board's own binary and isolated paths. No schedule or real harness
# is needed to verify the editor and CLI agree on the durable setting.
operator_cli() {
  KANBI_CONFIG="$KANBI_UI_WORKDIR/config.yaml" KANBI_DB="$DB" \
    KANBI_STATE_DIR="$KANBI_UI_WORKDIR/state" KANBI_DATA_DIR="$KANBI_UI_WORKDIR/data" \
    "$KANBI_UI_WORKDIR/kanbi" operators "$@"
}

check_operator_json() {
  operator_cli list | python3 -c '
import json, sys
rows = json.load(sys.stdin)
assert len(rows) == 1 and rows[0]["name"] == "Intake", rows
value = rows[0]["fresh_each_wake"]
assert value is (sys.argv[1] == "On"), rows
print("Intake fresh_each_wake =", value)
' "$1"
}

check_schedule_frame() {
  local label="Fresh each wake · $1 · Ctrl+F toggle"
  frame_has "$label"
  "$UI" capture >"$WORK/schedule.txt"
  python3 - "$WORK/schedule.txt" "$label" "$rows" <<'PY'
import sys
frame = open(sys.argv[1]).read()
print(frame)
lines = frame.splitlines()
assert len(lines) <= int(sys.argv[3]), "schedule exceeds terminal height"
for label in ("Schedule · Intake", "Timezone", sys.argv[2], "Your scheduled prompt",
              "Tab fields · Ctrl+O preview · Ctrl+S done · Esc back"):
    assert any(label in line for line in lines), f"missing or clipped: {label}"
assert any("╰" in line and "╯" in line for line in lines), "missing editor bottom border"
PY
}

operator_editor_smoke() {
  local cols="$1" rows="$2" setting=Off target
  "$UI" resize "$cols" "$rows"
  check_operator_json Off
  "$UI" key shift+o
  frame_has 'OPERATORS  1'
  for target in On Off reopen; do
    "$UI" key e
    frame_has 'Operator · Intake'
    "$UI" key Tab Tab Tab
    frame_has 'Enter edit'
    "$UI" key Enter
    check_schedule_frame "$setting"
    if [[ "$target" == reopen ]]; then
      "$UI" key Escape Escape
      break
    fi
    "$UI" key ctrl+f
    check_schedule_frame "$target"
    "$UI" key C-s
    frame_has 'Operator · Intake' 'Ctrl+F toggle'
    check_operator_json "$setting"
    "$UI" key C-s
    frame_has 'OPERATORS  1' 'Operator · Intake'
    check_operator_json "$target"
    setting="$target"
  done
  frame_has 'OPERATORS  1' 'Operator · Intake'
  "$UI" key shift+o
  frame_has 'KANBI / AGENT-KANBAN' 'OPERATORS  1'
  echo "Fresh each wake: PASS at ${cols}x${rows} (Off -> On -> Off, reopened and checked JSON)"
}

operator_cli create --name Intake --harness pi --cwd "$WORK" >/dev/null
operator_editor_smoke 160 45
operator_editor_smoke 80 24
"$UI" resize 160 45
# Close workspace before stopping the owned server to verify sibling cleanup.
herdr_test workspace close "$SPACE"
if herdr_test pane get "$PANE" >"$WORK/closed-pane.json" 2>&1; then
  echo 'workspace cleanup left sibling tab alive' >&2; exit 1
fi
grep -q pane_not_found "$WORK/closed-pane.json"
"$UI" stop
[[ ! -f "$KANBI_UI_WORKDIR/herdr-runtime.json" ]]

echo 'Herdr UI smoke: PASS (navigation, literal input/save, ANSI, routing, sibling tab, focus, cleanup)'
