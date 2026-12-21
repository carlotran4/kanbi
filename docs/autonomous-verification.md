# Autonomous Verification Guide

This document defines how an autonomous coding agent should verify its own work while building Kanbi.

## Verification Principle

Every change should be independently checkable by the agent without relying on subjective human review. Prefer fast, local, deterministic checks.

The agent should not claim completion unless it has run the relevant verification commands and recorded the result.

## Baseline Commands

Run these before considering any implementation task complete:

```bash
go fmt ./...
go test ./...
go vet ./...
```

If linting is later added, also run:

```bash
golangci-lint run
```

## Required Verification Layers

### 1. Unit Tests
Use unit tests for pure logic:

- config loading/defaults
- XDG path resolution
- YAML parsing
- SQLite migrations
- ticket display ID generation
- column ordering
- ticket movement/reordering
- prompt template rendering
- runtime state transitions
- timeout calculations
- harness command construction
- output pattern detection

Unit tests must not require Herdr, real harness CLIs, or a real terminal.

### 2. Integration Tests With Temporary SQLite DB
Use integration tests for DB-backed behavior:

- initial schema creation
- default board/columns creation
- create/list/update/archive tickets
- create sessions and mark active/inactive
- startup reconciliation state changes
- migration idempotency and rollback/recovery
- concurrent initialization against one file database
- foreign-key integrity rejection
- busy-timeout behavior for concurrent writers
- WAL configuration for file databases

Tests should use a temporary directory and temporary SQLite DB. Migration tests must exercise both a pre-ledger database and repeated initialization of the current schema; they must not rewrite or discard durable history.

### 3. Fake Harnesses
Do not rely on real `pi`, `codex`, `copilot`, or `claude` in automated tests.

Create fake harness binaries/scripts in temporary directories that simulate:

- normal startup
- prompt-ready output
- session ref emission
- resume success
- resume failure
- permission prompt
- waiting-for-user prompt
- silent/idle command
- graceful exit

The test should prepend the fake binary directory to `PATH`.

### 4. Herdr Runtime Tests

Deterministic tests in `internal/runtime` and `internal/multiplexer/herdr` use fake command runners/CLI fixtures. Normal Go tests require no multiplexer server or authenticated harness.

`scripts/smoke.sh` is the required real-Herdr fake-harness end-to-end check. It owns a private server, rendering client, config, XDG state and socket under a temporary directory, and cleans up on exit. Use `--skip-checks` after baseline checks; `KANBI_SMOKE_BIN` tests an already-built release binary.

### 5. TUI Model Tests
Bubble Tea apps can be tested at the model/update level without rendering a real terminal.

Test:

- keybindings move focus correctly
- tickets move between columns
- tickets reorder within columns
- archive removes from visible board
- attention cycling jumps to the right cards
- runtime state messages update cards
- error messages appear in model state

Avoid screenshot/golden terminal tests in early v1 unless necessary.

### 6. Interactive TUI Validation

For TUI/UI changes, use the project `kanbi-ui-validation` skill after model tests. It builds source, seeds a private local multi-board database, disables real harnesses and sync, and launches the application in an owned Herdr server/client. Commands pin recorded IDs and the socket. Validate the reported size and 80x24 with `$UI resize WIDTH HEIGHT`; the helper resizes the actual client and verifies application PTY dimensions.

`./scripts/herdr-ui-smoke.sh` checks Master/named-board/help/editor flows, literal input/save, ANSI capture, inherited-context routing, sibling tabs, 160x45 and 80x24, and cleanup. It waits for the draft to reflect typing and Backspace, then waits for save confirmation before inspecting SQLite; a visible draft is not evidence of persistence. Only the temporary fixture enables nested Herdr; it never stops the parent server or changes user configuration.

`python3 scripts/search-ui.py` exercises in-place title search at 160x45 and 80x24 with the same owned fixture helper. It checks named/Master scope, existing filters, matching-only columns, forward/backward wrapping, overflow, literal Unicode and long-query editing, empty/no matches, query/shortcut isolation, cancellation/keep-selection, live ticket changes, resizing, and inspector selection/output. It seeds an owned shell sentinel, checks that search creates no sessions or sends terminal input, and retains numbered visible frames under a private `/tmp/kanbi-search-ui-*` directory. It always stops the disposable workspace. Delete-key editing is covered by model tests because the installed Herdr CLI rejects its logical key name.

The opt-in performance comparisons and repeatable real UI driver are documented in [Performance issue #358: implementation and evidence](performance-358.md), including reference hardware, sample counts, timing/allocation results, reproduction commands, and remaining limits.

For the optional inspector, also exercise `i`, board navigation, `Tab`, `[`/`]`, focused scrolling, Escape return, and resize while detail is open. Use an owned synthetic terminal pane/session in the disposable database to check ANSI snapshots, horizontal clipping, alternate-screen output, capture failure/staleness and selection changes; never attach or resize a live user agent. Record the synthetic pane's dimensions, focus and session count before/after inspection. Verify missing output is explicit, terminal input is not sent, and Enter still focuses the existing valid attempt.

### 7. Doctor Self-Test
`kanbi doctor` should have testable internals.

Separate probe logic from output formatting so tests can simulate:

- Herdr missing
- Herdr runtime (the only supported multiplexer)
- missing/unreachable configured Herdr binary
- missing optional harness
- unwritable config dir
- unwritable DB dir
- inside Herdr vs outside Herdr

Expected behavior:

- configured multiplexer is displayed
- missing Herdr: fatal doctor failure
- Herdr missing, not running, incompatible or unreachable: fatal with setup guidance
- DB/config path unavailable: fatal doctor failure
- a missing configured harness start binary (including `pi`, `codex`, `copilot`, or `claude` defaults): warning only

### 8. Manual Smoke Test Script
Maintain a script such as:

```bash
./scripts/smoke.sh
```

By default, the smoke script should run baseline checks plus the Herdr-backed end-to-end path with an owned Herdr server/client:

```bash
go fmt ./...
go test ./...
go vet ./...
kanbi doctor
kanbi add "Smoke test ticket" --body "Verify smoke path" --harness pi
kanbi list
```

When the current verification loop has already run `go fmt ./...`, `go test ./...`, and `go vet ./...`, use the faster end-to-end-only mode to avoid duplicate baseline work:

```bash
./scripts/smoke.sh --skip-checks
```

For early development, the script may use a temporary config/DB via env vars:

```bash
KANBI_DB=$(mktemp -d)/test.db
KANBI_CONFIG=$(mktemp -d)/config.yaml
```

## Feature-Specific Acceptance Checks

### Config/XDG
A change is verified when:

- defaults load with no config file
- config file overrides defaults
- env vars override XDG paths
- invalid YAML produces a clear error
- missing config dirs are created when appropriate

### SQLite/Data Model
A change is verified when:

- migrations run on empty DB
- migrations are idempotent
- default board exists after init
- default columns are created exactly once
- ticket display IDs increment correctly
- archived tickets are hidden from normal board queries

### Ticket Movement
A change is verified when:

- moving left/right updates `column_id`
- moving up/down updates position
- positions remain contiguous after reorder
- moving from any column is allowed
- deleting non-empty columns is rejected

### Prompt Rendering
A change is verified when:

- title/body ticket renders as:

```md
# T-001: Title

Body
```

- empty body renders as:

```md
# T-001: Title

Title
```

- multiline bodies are preserved exactly

### Harness Command Construction
A change is verified when:

- Pi start/resume command is correct
- Codex start/resume command is correct
- Copilot start/resume command is correct
- Claude start/resume command is correct
- `{session_ref}` substitution works
- command path override works

### Runtime Detection
A change is verified when fake outputs produce expected states:

- active output -> `running`
- known user prompt -> `waiting_for_user`
- known approval prompt -> `needs_permission`
- no output past threshold -> `idle_unknown`
- runtime detection never closes the terminal container
- manual override is later replaceable by confident detection

### Runtime Refresh Safety
A change is verified when:

- `waiting_for_user` remains active until explicitly closed
- `needs_permission` remains active until explicitly closed
- stale attention text cannot cause runtime refresh to close a session
- `idle_unknown` and `running` remain active
- explicit graceful close timeout is handled
- an explicitly closed session becomes `closed` and remains resumable

### Multiplexers

A multiplexer change is verified when:

- config defaults select `herdr`
- `multiplexer.default: herdr` is accepted without changing harness config
- doctor reports the configured multiplexer
- doctor checks running/compatible Herdr JSON status
- fake Herdr scripts can simulate `herdr status` in deterministic tests/smoke
- real Herdr lifecycle checks are opt-in only and not run by normal smoke

### Worktree Integration And Legacy Runs

Verify `m` still confirms a clean ticket-worktree merge, revalidates the source and ticket checkouts, closes the ticket agent, preserves its branch/session history, and allows exact-path reopening. Validate the confirmation at the reported terminal size and 80x24. Verify `I` is absent from help and has no board action. Legacy integration history remains readable; explicit cancellation closes only its recorded container, retains candidate files/history, and rejects interrupted promotion.

### Herdr Runtime Manager
A change is verified when:

- dedicated session is created if missing
- board window exists
- ticket window names include display ID and slug
- title changes rename the Herdr tab without changing the attempt
- missing windows are detected on reconcile
- cleanup removes only managed test/session resources

### TUI
A change is verified when:

- board loads from DB
- default columns render in order
- card display includes ID, title, harness, indicator, state/time
- attention states highlight/flash in model state
- keybindings update model as expected
- actions call service interfaces, not shell commands directly

## Autonomous Agent Completion Checklist

For every task, the agent should report:

1. Files changed
2. Behavior implemented
3. Verification commands run
4. Test results
5. Any known gaps or unverified assumptions

Template:

```md
## Verification
- Ran `go fmt ./...`: pass
- Ran `go test ./...`: pass
- Ran `go vet ./...`: pass
- Added/updated tests: yes/no
- Manual smoke test: pass/skip, reason

## Notes
- Known limitation: ...
```

## When the Agent Must Stop and Ask

An autonomous agent should stop and ask before:

- changing the product scope documented in current source-of-truth docs
- adding a background daemon (in-process Start/Stop sync loops are not a daemon)
- adding a web UI
- changing runtime ownership or rewriting legacy history
- making real harness behavior assumptions that cannot be simulated or verified
- deleting ticket/session history
- introducing external services
- changing the command names for supported harnesses

## App/core checks

The desktop fixture explicitly clears inherited automation `NO_COLOR` and records real ANSI VT paints at 160x45 and 80x24. Require foreground colors plus distinct header/selected-card backgrounds; plain-text snapshots and the presence of cursor escape sequences alone do not establish visual parity. Preserve intentional no-color behavior in ordinary CLI runs.

Run `go test ./internal/multiplexer/herdrcore ./internal/runtime ./internal/config ./internal/storage ./internal/boardruntime ./cmd/kanbi` for host changes. After deterministic checks, `KANBI_CORE_TESTS=1 go test -v ./internal/multiplexer/herdrcore -run '^TestRealCore$' -count=1` tests real transport in an owned session. `python3 scripts/herdr-core-smoke.py /path/to/kanbi` uses an owned app/core, offline harness and private DB for TUI/lifecycle validation at 160x45 and 80x24. Both clean up only their resources. See [contracts and evidence limits](herdr-core.md).

## Opt-In Real Multiplexer Checks

The smoke and UI scripts run isolated Herdr servers and rendering clients, including in CI. Authenticated harness checks remain opt-in: `KANBI_REAL_HARNESS_TESTS=1 KANBI_REAL_HARNESSES=pi,codex ./scripts/real-harness-lifecycle.sh` requires installed/authenticated agents and can consume quota. It confirms an actual model response and a finished or blocked agent before closing the pane, then verifies native resume, restored conversation output and preserved session history. Failed runs retain disposable artifacts for diagnosis. To verify manually, install Herdr, run `herdr` once, configure a disposable Kanbi config with `multiplexer.default: herdr`, run `kanbi doctor`, then open a disposable ticket and confirm the Herdr pane/agent is created and focusable.

The [GH-407 Claude lifecycle report](claude-lifecycle-gh407.md) records live
Codex bridge verification, startup fault injection, and the transcript checks
for prompt acceptance and native resume.

## Opt-In Real Backend Smoke Tests

Real ticket backend smoke tests are not part of normal smoke or CI because they can consume quota, mutate external projects, and depend on auth. For GitHub, use a disposable repository or a repository where temporary label-scoped issues are acceptable, then run:

```bash
KANBI_GITHUB_OWNER="OWNER" \
KANBI_GITHUB_REPO="REPO" \
./scripts/github-backend-smoke.sh
```

The script uses `KANBI_GITHUB_TOKEN`, `GITHUB_TOKEN`, or `gh auth token`.

The GitHub smoke test verifies auth, query filtering, issue pull, remote edit/comment observation, repeat sync idempotency, close projection, and best-effort cleanup against a real repository. Deterministic fake-client tests remain the source of truth for conflict/comment update edge cases.

For Jira/Atlassian, set a disposable-capable project and auth in the environment, then run:

```bash
KANBI_JIRA_SITE_URL="https://ORG.atlassian.net" \
KANBI_JIRA_PROJECT_KEY="AK" \
KANBI_JIRA_EMAIL="you@example.com" \
KANBI_JIRA_API_TOKEN="TOKEN" \
./scripts/jira-backend-smoke.sh
```

The Jira smoke test verifies issue pull, remote comment pull, local update push, local issue creation push, and local note/comment push against a real project. Cleanup is best-effort: Delete Issues permission removes smoke issues; otherwise the script tries to transition them to a terminal status and reports any leftovers.

## Runtime Hardening / Soak

After lifecycle, storage, or provider sync changes, prefer the Milestone-4 matrix:

```bash
go fmt ./...
go test ./...
go test -race ./...
go vet ./...
govulncheck ./...   # if installed
./scripts/smoke.sh --skip-checks
go test ./internal/harness ./internal/runtime ./internal/storage ./internal/ticketbackend
```

Deterministic failure-injection coverage for sync ownership lives in `internal/ticketbackend` (stop drain, scheduling-storm coalescing, lease renew/loss, pending create recover, GET retries, create-once). Optional longer soak (default 60s, race on, temp dirs only):

```bash
KANBI_SOAK_SECONDS=60 ./scripts/soak-runtime.sh
```

`KANBI_SOAK=1` enables the soak test path. No real providers or network are used.

## Support Bundle And Diagnostics Verification

When changing diagnostics or support bundles:

```bash
go test ./internal/diagnostics ./internal/storage
```

Confirm:

- logging stays off by default and creates `0600` files when enabled;
- redaction tests cover tokens, auth headers, session refs, and config secrets;
- support bundles work when the database/multiplexer is unavailable;
- archives reject path traversal entries and exclude ticket bodies/notes by construction.

Manual inspect after generating a bundle:

```bash
kanbi support-bundle /tmp/kanbi-support.zip
unzip -l /tmp/kanbi-support.zip
unzip -p /tmp/kanbi-support.zip support-bundle.json | head
```

## Upgrade / Rollback Drill

Schema or packaging changes should run:

```bash
./scripts/upgrade-rollback-drill.sh
```

Optional real artifact comparison:

```bash
OLD_ARCHIVE=/path/to/old.tar.gz NEW_ARCHIVE=/path/to/new.tar.gz ./scripts/upgrade-rollback-drill.sh
```

The script records a timestamped result under ignored `dist/verification/` and updates a local `upgrade-rollback-drill-latest.txt`. Attach relevant output to the release issue or workflow run; do not commit generated verification logs. With explicit old/new archives it rejects identical commits or schema versions and verifies required attachment data, active/inactive session history, downgrade rejection, SQLite/foreign-key integrity, and rollback removal of post-backup changes.

## CI And Release Verification

GitHub Actions runs formatting, unit/integration tests, the race detector, vet, vulnerability analysis, and an isolated Linux Herdr smoke job. Keep deterministic Herdr runtime tests in the normal CI suite; real harness/provider checks remain opt-in. The scheduled daily and manually dispatched CI workflow runs `scripts/soak-runtime.sh` for 60 seconds with the race detector; its fake provider and temporary databases require no credentials and leave no external resources.

CI and release jobs select the Go patch recorded in `go.mod` with `go-version-file`; the minimum is Go 1.26.11, including the net/http MaxBytesReader header race fix for GO-2026-6859 and the earlier crypto/x509 certificate distrust fix for GO-2026-6809. Update that minimum when new security patches are required, so builds cannot silently select an older patch from the Actions version manifest. Dependabot checks Go modules and pinned GitHub Actions weekly.

Supported release tags (`vMAJOR.MINOR.PATCH`, `vMAJOR.MINOR.PATCH-beta.N`, and `vMAJOR.MINOR.PATCH-rc.N`) trigger `.github/workflows/release.yml`. All `v0.x` and suffixed tags publish as prereleases; stable major versions remain workflow-locked until stable qualification is approved. Release builds use native GitHub runners because `go-sqlite3` requires CGO; the supported matrix is Linux and macOS on amd64 and arm64. Every native job validates `BUILDINFO.json`, database initialization, backup/restore, and the fake-harness Herdr lifecycle against the exact built binary. The bundle job requires four archives, verifies a shared `SHA256SUMS`, and records `BUNDLE_MANIFEST.txt`; workflow dispatch produces the same combined bundle without publishing. Before tagging, test the native local artifact path with:

```bash
./scripts/build-release.sh 0.3.0-beta.1
archive=./dist/kanbi_0.3.0-beta.1_$(go env GOOS)_$(go env GOARCH).tar.gz
tar -tzf "$archive"
tmp=$(mktemp -d) && tar -xzf "$archive" -C "$tmp"
./scripts/release-artifact-smoke.sh "$tmp/kanbi" 0.3.0-beta.1 "$(git rev-parse HEAD)" "$tmp/BUILDINFO.json"
```

After extracting the snapshot, verify `kanbi version` reports the supplied version, commit, UTC build date, runtime platform, and current database schema, and that `BUILDINFO.json` matches. Release notes and upgrade-impacting changes belong in `CHANGELOG.md`. Channel policy: [`docs/release-channels.md`](./release-channels.md). Release and stable gates: [`docs/release-checklist.md`](./release-checklist.md).

## Performance issue #358

The Performance evidence workflow runs the PR base and candidate on the same Linux runner. Herdr bases share the candidate measurement sources; legacy tmux bases retain their original sources, so runtime measurements across the migration use different backends. It then runs the full suite, race detector, vet, smoke, and `python3 scripts/performance-ui.py`. That driver uses the project `kanbi-ui-validation` helper's isolated fixture and captures/checks each meaningful input at 160x40 and 80x24: Master and named boards, vertical/horizontal overflow, help/filters, resize, unsaved title drafts across ticks, 50 notes with edit/add/delete, a 64 KiB Unicode/image body with edit/save, and a real SQLite writer across a polling tick. It stops the disposable Herdr fixture in a `finally` block.

```bash
KANBI_PERFORMANCE=1 KANBI_PERFORMANCE_HERDR=1 go test -v ./internal/tui -run '^TestPerformance(Evidence|Program|External|FileProjection)$' -count=1
python3 scripts/performance-ui.py
```

CPU/service samples report p50/p95/p99, allocations, and bytes allocated. The real Bubble Tea program test uses inline mode at 120 FPS by default (set `KANBI_PERFORMANCE_FPS=60` for the pre-follow-up baseline) and records reader receipt to the writer's changed selection frame while observation is deliberately delayed 300 ms, and separately while an actual SQLite writer holds `BEGIN IMMEDIATE` for 300 ms and an observer write waits behind it. It also reports terminal bytes/writes per trial. Its output is a measurement sink; physical terminal painting is not measured. Actual Herdr and Git fixtures are labeled separately. The 10-worktree case reports a first uncached pass and a warm polling burst within the five-second cache lifetime. Use `KANBI_PERFORMANCE_ENFORCE=1` only on the candidate to enforce the 50 ms program p95 goal; the baseline intentionally fails it. Opt-in tests skip normally and do not introduce timing gates into deterministic CI.

Performance evidence and remaining limits are recorded in the PR for #358. Repeat measurements on the user's WSL/terminal before claiming physical input-to-paint latency. Bubble Tea v2, synchronized-output negotiation, alternate-screen changes, stable-height preview layout, remain separate experiments; the implemented follow-up retains inline mode, raises the renderer maximum to 120 FPS, and adds compatible textarea optimization and revision-checked projection caching. See [follow-up evidence](performance-followup.md).

## Fleet live-pane verification

After deterministic checks, run `python3 scripts/fleet-ui.py`. It extends the
project UI-validation skill with an isolated server/rendering client, private
SQLite fixture, and interactive fake agents. Check 3–6 equal-area live panes,
native focus/zoom, direct agent input, mouse Return, 160×45 and 80×24 resize/refusal,
stable surviving rectangles on pane loss, exact session/terminal/source-tab
continuity, and SIGKILL/startup recovery. The controller's `input` action injects
keys/mouse sequences only into its owned client PTY. Always stop owned fixtures.
Authenticated harness lifecycle checks remain opt-in.

## Long-running CPU investigation (GH-392)

See [the diagnosis, controlled reproduction, profiling commands, and limits](cpu-investigation-gh392.md). The opt-in status-bar lifetime check compares fresh and repeated-Fleet-return behavior with idle and navigation workloads; ordinary tests cover obsolete timer/result rejection without timing gates.

## Session mailbox (GH-396)

The reusable implementation now lives in the versioned Poke module. Kanbi's
focused tests continue covering its host policy and historical database contract.
The Pi offline smoke resolves the receiver from the actual selected Poke module,
so it tests the dependency's extension rather than a copied prototype. Run Poke's
own Go/race/vet and Node receiver tests when changing that dependency, then pin
the published version/checksum and rerun Kanbi's baseline and native fixtures.

Run focused harness/runtime/storage/CLI tests for mailbox and native notification.
They cover cross-connection notification claims, restart fencing, explicit retry,
conversation identity checks, native socket frames, Codex recipient-home isolation,
and one literal Copilot paste/Enter with busy/permission deferral.

`python3 scripts/prototypes/pi-mailbox-smoke.py` uses the installed Pi engine and
an offline fixture provider. The authenticated production-path exchange is opt-in:
`KANBI_REAL_HARNESS_TESTS=1 python3 scripts/prototypes/real-session-messaging.py`.
It verifies normal interactive Pi automatic wake/reply, automatic Codex notification,
busy delivery, Codex drafts at 160x45 and Pi draft deferral at 80x24. Set
`KANBI_REAL_COPILOT_TESTS=1` to include the installed Copilot terminal fallback.
`KANBI_NATIVE_CLAUDE_TESTS=1 python3 scripts/prototypes/claude-mailbox-smoke.py`
verifies the installed Claude hook/socket with an isolated local model fixture;
it is distinct from authenticated Claude provider verification. These scripts use
owned Herdr fixtures and always stop their own server. See [delivery evidence and
limits](session-messaging.md); terminal/socket submission alone is not reception.

## Operators (GH-400)

Run baseline checks, focused harness/runtime/storage tests and the schema
upgrade/rollback drill. Operator tests cover boardless ownership, immutable
harnesses, history across resume/fresh, stable reply routing, file reloads,
fixed-clock cron/timezones, catch-up coalescing, independent followups,
transactional cross-connection handoffs, intentional pause and live-process
notification gating. All four harnesses exercise the existing lifecycle using
owned fake adapters; native Copilot delivery tests retain its draft limitation.

For real UI validation, use the project UI fixture at 160x45 and 80x24: `O`, `n`,
edit fields/instructions, `Ctrl+S`, `p`, `Esc`, board navigation, `O`, `e`, cancel,
`d`, cancel. Also check the Operator card fills/attention rails, `?` action list,
single context-sensitive shortcut bar, empty list, selection-following overflow, and the 40-column
right-aligned overlay at 80x24. Verify board preservation, focused controls and
immutable harness editing. In scheduling, verify the read-only envelope around
the editable prompt, `Ctrl+O` full preview/scroll/back, long content at 80x24, and
that only the user prompt is saved. Use private fixtures and preserve direct file edits between wakes.
Authenticated lifecycle and production mailbox tests remain opt-in as documented
above; distinguish deterministic adapter coverage from actual native model turns.

For native Operator wake, direct instruction-file reload and wake-triggered resume,
run `KANBI_REAL_HARNESS_TESTS=1 KANBI_REAL_HARNESSES=pi,codex python3 scripts/prototypes/real-operators.py`.
The test owns its database/config/Herdr server and retains failure evidence.

## Scheduled ticket prompts (GH-398)

`go test ./internal/storage ./internal/runtime ./internal/tui` covers future-time
validation, pause/archive holds, atomic mailbox handoff, repeated-claim fencing,
uncertain-delivery cancellation refusal, interrupted activation, start/resume/repair
history and stable ticket-bound editor drafts. Native delivery retains the existing
messaging adapter coverage; these tests do not assert authenticated model responses.

The disposable Herdr UI was exercised at 160x45 and 80x24: choose Master, `W`,
`n`, Tab, enter a follow-up, Ctrl+S, inspect pending, resize, open/cancel a draft,
`x`, inspect cancelled, then open the same ticket from its named board. The time,
textarea and save/cancel controls remain visible at both sizes; board overflow
and navigation remain available after dismissal. Stop the owned fixture afterward.

The queued-prompt card cue is also validated through the disposable UI at 160x45
and 80x24: select a named board, `W`, `n`, Tab, enter a fixture follow-up, Ctrl+S,
Esc; confirm `◷ Queued prompt` and its cyan rail without an added row or wrapping.
Switch to Master, inspect the same ticket, cancel with `W`, `x`, Esc, and confirm
the normal badge/selection rail returns immediately. Check vertical/horizontal
overflow after dismissal and stop the fixture. Projection tests cover receipt,
uncertain/deferred delivery, cancellation and cached named/Master views; card tests
cover clock fit at minimum width and priority for input/permission/error/pause.

## Development reload (GH-405)

Run `go test ./internal/devreload ./internal/tui ./internal/boardruntime ./cmd/kanbi`
for source fingerprints, failed/atomic builds, restart deferral and navigation
restoration. In the owned UI fixture, launch the private binary with
`KANBI_DEV_RELOAD=1 KANBI_DEV_ROOT=/path/to/checkout`, select a board/ticket,
open an editor, and change a watched source. Verify the successful build waits
until editor dismissal, then restores selection after restart. Repeat at 80x24;
a compile failure must retain the running TUI and report the private compiler log.
Return from Fleet before reload and always stop the owned fixture afterward.
