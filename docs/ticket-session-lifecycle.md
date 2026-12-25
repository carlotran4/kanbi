# Ticket And Session Lifecycle

This document specializes `docs/state-management.md` for ticket/session commands. The important separation is:

- A **ticket** is durable work metadata: title, body, harness preference, workflow column, archive status.
- A **session** is one attempt to run an agent for a ticket.
- A **runtime container** is the live process container for an active session. This is a Herdr agent/pane in a workspace.
- A **harness session ref** is the agent-native resume handle, when the harness exposes one.

The same command rules apply on app/core. New attempts use the configured host; active attempts focus/close/observe through their persisted host. Core PID/creation/ownership checks reject replacement shells, and core status does not provide a resume ref. See [app/core](herdr-core.md).

## Lifecycle State Diagram

```mermaid
stateDiagram-v2
    [*] --> ticket_created
    ticket_created --> never_started

    never_started --> active_prompt_sent: Enter / send prompt

    active_prompt_sent --> running

    running --> waiting_for_user: detected prompt/wait
    running --> needs_permission: detected approval request
    running --> idle_unknown: idle heuristic
    running --> error: lifecycle/runtime operation failure

    waiting_for_user --> running: user/agent output
    needs_permission --> running: user approves
    idle_unknown --> running: new output

    running --> closing: x/archive
    waiting_for_user --> closing: x/archive
    needs_permission --> closing: x/archive
    idle_unknown --> closing: x/archive

    closing --> closed_resumable: graceful close + session_ref
    closing --> closed_unresumable: graceful close without session_ref
    closing --> error: close failure

    closed_resumable --> active_resumed: open
    closed_unresumable --> repair_needed: open
    error --> repair_needed: open

    repair_needed --> active_resumed: edit ref / retry
    repair_needed --> active_prompt_sent: start fresh with prompt

    running --> archived: archive after safe close
    closed_resumable --> archived: archive
    closed_unresumable --> archived: archive
    error --> archived: archive
```

## Command Data Flow

```mermaid
flowchart TD
    TUI[TUI Enter action] --> Ticket[projected ticket]
    Ticket --> Decision{latest session?}
    Decision -- none --> Start[start harness with rendered prompt]
    Decision -- active --> Validate[validate container ref]
    Validate -- valid --> Switch[focus container]
    Validate -- invalid --> Ref{session_ref?}
    Decision -- inactive --> Ref
    Ref -- yes --> Resume[prepare harness resume command]
    Ref -- no --> Repair[repair/start fresh screen]
    Start --> Claim[write durable starting claim]
    Resume --> Claim
    Claim --> Launch[launch runtime container]
    Launch --> Activate[attach container ref and mark running]
    Switch --> NoWrite[no DB session row]
    Activate --> CaptureRef[best-effort session ref capture]
    CaptureRef --> Board[reload board]
    Launch -- failure --> Compensate[close container if created; mark claim inactive error]
```

## Harness Matrix

| Harness | Start, open-only | Start, send prompt | Resume | Prompt injection mode | Ref capture |
| --- | --- | --- | --- | --- | --- |
| Pi | `pi` | `pi <prompt>` plus bundled ref extension and explicit `Enter` | `pi --session <ref>` | arg + submit | extension handoff; fallback scan of `~/.pi/agent/sessions` |
| Codex | `codex --no-alt-screen` | `codex --no-alt-screen <prompt>` | `codex resume --no-alt-screen <ref>` | arg | scan `~/.codex/history.jsonl` for matching prompt |
| Copilot | `copilot` | `copilot -i <prompt>` | `copilot --resume=<ref>` | arg | query `~/.copilot/session-store.db` for matching cwd/prompt |
| Claude | `claude` | `claude <prompt>` plus explicit `Enter` | `claude --resume <ref>` | arg + submit | scan `~/.claude/projects/**/*.jsonl` for matching cwd/prompt |
| Fake/smoke paste harness | configured command | start, wait for ready, multiplexer text send | configured resume | paste | parse terminal marker such as `SESSION_REF=` |

## Command Rules

### Git Worktree Preparation

When a board has explicitly enabled Git worktrees, the first `Enter` resolves the repository containing the board cwd, requires a non-detached source branch, records that branch and HEAD SHA, and opens an editable branch-name modal. Cancel is non-mutating. Existing branches and dirty source checkouts require explicit confirmation; branches already checked out elsewhere are rejected. The linked worktree is rooted at a stable board-UUID/ticket-ID path, while repository-subdirectory boards launch in the equivalent subdirectory. Later resume and start-fresh attempts reuse the current workspace.

If a ticket worktree changes branches, switching back to the recorded branch
restores readiness on the next successful check or open. For an intentional
switch or rename, close the ticket session, press Enter on the ticket and
review the branch shown in the repair dialog. Press `a` to **Adopt current
branch**, then Enter to reopen. If you chose resume and send handoff, adoption
reopens the session and sends the saved checkpoint automatically. If reopening
fails, retry with `r`. If only delivery fails, `s` retries the handoff without
reopening the session. Escape cancels. Adoption updates the ticket’s
workspace record only. It preserves files, local branches and session history.
Kanbi rechecks the linked worktree, repository, launch directory, branch and
ownership before saving. A detached HEAD, another ticket’s branch or a live
session prevents adoption.

### Send Prompt Semantics

For a never-started ticket, the default `Enter` action sends the prompt and opens the ticket:

- Allowed only when the ticket has never started.
- Uses the ticket body rendered as Markdown prompt.
- For arg-mode harnesses, append prompt to the harness command. Pi and Claude additionally receive an explicit `Enter` after launch so versions that only populate the editor submit the turn.
- For paste-mode harnesses, wait for prompt-ready, send literal text through Herdr, send Enter.
- Creates exactly one active session row. The row is claimed as `starting` before runtime launch and becomes `running` only after its container reference is persisted.
- Prefers the matching official Herdr `agent_session` resume ref, then attempts harness-specific session ref capture. Delayed Pi/Codex/Claude capture is owned by the runtime manager and updates the exact session attempt that initiated it, even if a newer attempt becomes active before capture completes. Codex retries accept only sessions created before the original prompt submission.
- If launch or prompt delivery fails, closes any newly-created container best-effort and leaves the attempt as an inactive `error` row.
- Delayed session-ref capture is bounded, attempt-bound, and canceled on manager shutdown.
- Workspace-backed attempts use the session's immutable launch-cwd snapshot for initial capture, delayed capture, validation, recovery, and resume.

### `Enter`: Default Ticket Action

These rules apply to ordinary board controls. While the `/` title-search query has focus, Enter advances through matches with wrapping and never invokes this lifecycle. Esc restores the original board selection; Ctrl+G keeps the found ticket and returns to normal board controls. Search, typing and match navigation never launch an agent or send terminal input.

- Archived tickets cannot open or launch an agent. Session claims reject them at the durable storage seam even if a stale CLI or runtime caller resolved the hidden ticket.
- If the ticket has never started, send the rendered prompt and open the ticket.
- If the latest session is active and its stored multiplexer container validates, switch/focus it. Legacy active tmux attempts require explicit repair; Herdr sessions focus their stored agent/pane target.
- If the latest session is inactive and has a `session_ref`, resume it and create a new active session row.
- If the latest session is inactive and has no `session_ref`, show repair/start-fresh.
- Opening an already-active valid terminal container must not create a new session row.

### CLI `open`

`kanbi open T-001 [--board NAME]` follows the default ticket action: a never-started ticket receives its rendered prompt; an existing session is focused, resumed, or reports repair-needed. Reopening never resends the ticket prompt. Paused tickets require checkpoint review in the TUI. The optional `--send-prompt` flag remains an explicit first-start request and rejects tickets with session history.

On a Git worktree board, a ticket that needs its first worktree requires an explicit new branch via `kanbi open T-001 --board "My Project" --branch my-ticket`. Kanbi prints this command pattern if the branch is missing. The board checkout must be clean. Use the interactive branch confirmation for a dirty checkout or an existing branch. A ticket with a prepared worktree reuses it on later opens. The first worktree start for a migrated ticket starts a fresh session and preserves the pre-migration history.

### Session Settings

`S` on a selected ticket opens session settings independently of runtime health, on named boards and Master. It displays the latest attempt's actual harness, activity/status and captured ref, separately from the ticket's fresh-launch harness preference. `e` opens the existing ticket editor focused on harness; Tab reaches the existing captured-ref field when present. Saving or cancelling returns to session settings. No second ref editor is introduced; missing refs still use repair.

Harness preference changes do not close or replace an active attempt. Normal Enter focuses/resumes the existing conversation using its session's immutable harness, even when the ticket preference differs. The preference applies to a new conversation only. Editing an existing ref updates that attempt, not a future conversation.

`f` shows consequences and requires Enter confirmation. Starting fresh closes any current active container using the ordinary close path before launching; close failure prevents launch. The new attempt uses the saved ticket harness and rendered prompt, never the prior conversation ref, and preserves every previous attempt. Launch failure remains recorded as an inactive error. With no history this starts the first conversation; Git-worktree preparation still requires its normal branch confirmation. Paused/archived tickets cannot bypass their normal admission rules. Escape cancels confirmation without changing sessions, or closes settings; saved editor changes remain saved independently of cancelling a later fresh action.

### Session Ref Editing And Repair

When the latest session already has a non-blank harness session ref, the normal ticket editor shows it after the harness field. Tab or Shift+Tab can focus it, and saving the editor updates that same latest session attempt. Tickets without a stored ref omit the field; use the repair flow to supply a missing ref. Editing a ref never creates, deletes, or flattens session history.

- `r` retries the open path.
- `e` edits the session ref, saves it, then tries to open/resume.
- `f` starts fresh with the rendered ticket prompt, closing an active agent first. The previous session history remains; legacy tmux and generic multiplexer references from that attempt are cleared from the new lifecycle request, and the new run becomes the only active session. It is launched through the currently configured multiplexer. Herdr launches use the configured Herdr session/workspace strategy.
- `c` cancels.

### Workspace Resolution And Local Integration

On a current workspace that is observed as conflicting, `r` closes the live agent before merging the latest recorded source branch into the ticket worktree, then resumes the same workspace with a conflict-file prompt that explicitly forbids merging into source. Conflicts remain isolated in the ticket worktree and project decisions can surface through normal needs-input state.

On a current workspace, `m` opens a textual confirmation showing source, ticket branch, and cached status. Confirmation revalidates clean checkouts and repository identity, serializes by Git common directory across Kanbi processes, closes the agent, and merges only into the recorded source checkout. After success Kanbi removes only the linked filesystem checkout: the local ticket branch, stable path, durable workspace, and harness ref remain available. Reopening recreates that worktree at the exact path and resumes the same session; a tweak can be committed and integrated again. Conflict or validation failure preserves the live workspace, while checkout-retirement failure is recorded as cleanup-required.

### Retired agent-assisted integration

Agent-assisted integration (`I`) is retired; use `m` to confirm a direct ticket-worktree merge. Existing runs remain readable and can be explicitly cancelled through the compatibility CLI. See [retired integration recovery](state-management.md#retired-agent-assisted-integration) for history, candidate retention, and interrupted-promotion rules.

### Pause / Resume In Focus Mode

Checkpoint fields support multiline editing: Up/Down move the text cursor, and
Tab/Shift+Tab move between fields. Ctrl+S submits the completed checkpoint.

Pausing is a local handoff lifecycle. Kanbi validates the required reason, completed work, and exact next action before touching the runtime. If an active session exists it warns before closing an attempt without a verified resume ref, gracefully closes the configured multiplexer container, confirms the session is inactive, then writes the append-only checkpoint and paused state atomically. A close failure leaves the completed form available and does not mark the ticket paused.

Opening a paused ticket first shows its current description and latest checkpoint. Plain resume claims capacity and uses the normal resume/repair lifecycle without sending a message. Resume-and-send-handoff sends one structured checkpoint message only after the session opens; that intent is retained through retry, edit-ref, or start-fresh repair, with an explicit handoff retry if delivery fails. At exact capacity, pausing the selected replacement and moving/unpausing the incoming ticket occur in one SQLite transaction. During provider-driven overflow, each required checkpoint pause is committed to reduce the overage before the final atomic admission. A missing usable session ref follows the existing repair/start-fresh path; Kanbi never guesses one.

### Close / Archive

- Runtime detection never closes a session automatically. Waiting and permission classifications are advisory; the terminal container remains active until an explicit close or archive action.
- `x` sends configured harness exit keys first, then closes the Herdr pane and marks the attempt inactive.
- A successfully closed session is inactive and keeps its session ref if one was captured. A missing ref receives one native Herdr observation before explicit close, while the live pane can still report it. Periodic refresh and active-session recovery also save newly available native refs, even without a matching ticket prompt.
- If a successfully launched terminal container disappears outside the close command, the attempt becomes `exited` and resumable when it has a verified session ref; without a ref it becomes `repair_needed`. Missing containers are not labeled as session errors merely because the process exited.
- Agent transcript content never establishes session `error`: words such as `error`, `failed`, panic output, and tracebacks concern the work inside the session. Transient multiplexer read failures preserve the last known runtime state while recording diagnostic context; authoritative Herdr `agent_not_found`/`pane_not_found` responses establish that the container exited.
- Archiving a running ticket uses the same safe close path before hiding the ticket.

### Shutdown / interruption

- Process interrupt (`Ctrl+C` / SIGTERM) cancels Kanbi's root context. That drains manager-owned session-ref capture and provider sync; it does **not** kill active ticket agent sessions or flatten history.
- Pressing `q` exits the board UI the same way regarding agents: active ticket containers keep running until closed with `x`. In Fleet, header `q` restores source tabs before exiting; `Ctrl+C`/SIGTERM also attempts bounded restoration during shutdown. A forced kill retains the recovery journal for startup, without restarting agents.
- Launch/resume/prompt failures leave at most one inactive `error` attempt and never delete prior session rows.
- Startup reconciliation errors are never discarded: Kanbi continues from SQLite in explicit **runtime reconciliation degraded (local data available)** mode with a durable diagnostic.

## Audit Findings Applied

- Copilot was previously configured like a paste-mode fake harness. Current Copilot CLI help exposes `-i <prompt>` for interactive prompt execution and `--resume=<id>` for resume, so the default adapter now uses arg mode through the `copilot` binary; session refs are captured from `~/.copilot/session-store.db` only after the first user turn matches the rendered prompt.
- Active vs inactive session state now controls whether terminal container metadata is trusted.
- A valid active open switches without writing a duplicate session row.
- Inactive latest sessions remain visible as `closed` or `error`, not `not_started`.

## Fleet move / return

Board/inspector `v` previews scope and layout before confirmation. Focused-header
`v`, Enter, Escape, or mouse Return restores source tabs and the saved board view.
These controls never intercept input in agent panes. Fleet is movement of existing
terminals, not open/resume/start-fresh/close; it preserves every attempt and ref.
Concurrent lifecycle commands serialize with moves and use fresh committed refs.
Pending restoration blocks lifecycle commands until identity-based recovery; a
newer attempt is never substituted for an old member. See [Fleet Mode](fleet-mode.md).

## Messaging identities

Each newly launched attempt receives its exact SQLite ID as `KANBI_SESSION_ID`
and its database path as `KANBI_DB`. Focusing an existing container does not change
its environment or create a mailbox identity. Closed attempts retain queued mail;
resume/start-fresh creates a new address and does not silently forward history.
Paused work is never automatically resumed by the mailbox. See [session
messaging](session-messaging.md) for explicit historical inbox inspection.

Messaging setup is per launch and does not create another active attempt. Pi's
receiver and Claude's registration hook bind native conversation identity to that
attempt. Send/reply makes a bounded notification attempt after committing mail;
existing refresh retries safe deferrals. Closed/paused/archived sessions are not
started by messaging, and a native `/clear`/new conversation does not silently
rebind mail. Copilot's terminal fallback is best effort and may affect a draft.

## Operator sessions

Workspace Operators reuse these start/resume/focus/close and ref-capture paths,
with Operator ownership instead of a ticket/board. Opening a valid active Operator
focuses its Herdr tab without creating another attempt. Activation resumes only
with a captured reference and surfaces errors instead of replacing history.
Explicit fresh requires explicitly closing an active session first, then creates
a new attempt while preserving Operator identity/configuration/instructions/mail.
Stopping sends a normal interrupt and keeps the session; pausing only affects
scheduled triggers. Deletion retires the address/triggers, preserves all history,
and leaves an active terminal open. See [Operators](operators.md).

## Scheduled prompts

`W` queues a ticket-owned follow-up for a future instant. The existing scheduler
uses normal open/start/resume policy without focusing the agent. Never-started
tickets receive normal ticket context before the mailbox follow-up. Paused or
archived work waits; repair, branch preflight and launch failures surface for
manual attention. No automatic fresh or failed-launch retry is permitted. Once
handed off, delivery stays bound to the exact session attempt and uses the normal
mailbox receipt/uncertainty contract. See [scheduled prompts](scheduled-prompts.md).
