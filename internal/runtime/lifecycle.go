package runtime

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/carlotran4/kanbi/internal/harness"
	"github.com/carlotran4/kanbi/internal/kanban"
	"github.com/carlotran4/kanbi/internal/multiplexer"
	herdrmux "github.com/carlotran4/kanbi/internal/multiplexer/herdr"
	"github.com/carlotran4/kanbi/internal/prompt"
	"github.com/carlotran4/kanbi/internal/session"
	"github.com/carlotran4/kanbi/internal/storage"
	"github.com/carlotran4/kanbi/internal/workspace"
)

type lifecycleAction = session.Action

const (
	lifecycleActionStart  = session.ActionStart
	lifecycleActionResume = session.ActionResume
	lifecycleActionSwitch = session.ActionFocus
	lifecycleActionRepair = session.ActionRepair
)

type lifecycleRequest struct {
	OperatorWakeID int64
	Ticket         storage.Ticket
	SendPrompt     bool
	StartFresh     bool
	CLI            bool
	Branch         string
}

type lifecycleDecision = session.Decision

type ticketLifecycle struct {
	manager *Manager
}

func (m *Manager) lifecycle() ticketLifecycle {
	return ticketLifecycle{manager: m}
}

func (l ticketLifecycle) Execute(ctx context.Context, req lifecycleRequest) error {
	ctx, unlock, err := l.manager.lockRuntime(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := l.manager.runtimeReady(ctx); err != nil {
		return err
	}
	if l.manager.Store != nil {
		fresh, err := l.manager.Store.TicketByID(ctx, req.Ticket.ID)
		if err != nil {
			return err
		}
		if !fresh.SessionID.Valid {
			fresh.Harness = req.Ticket.Harness
		}
		// Existing conversations always belong to their original harness. The
		// ticket preference applies only to a new conversation.
		if !req.StartFresh && fresh.SessionID.Valid {
			ses, ok, err := l.manager.Store.SessionByID(ctx, fresh.SessionID.Int64)
			if err != nil {
				return err
			}
			if ok {
				fresh.Harness = ses.Harness
			}
		}
		if req.Ticket.OperatorID != 0 {
			fresh.Body = req.Ticket.Body
		}
		req.Ticket = fresh
	}

	if l.manager.Store != nil && req.Ticket.OperatorID == 0 {
		board, err := l.manager.Store.BoardByID(ctx, req.Ticket.BoardID)
		if err != nil {
			return err
		}
		req.Ticket.BoardWorktreeMode = board.WorktreeMode
	}
	if req.CLI {
		ticket := req.Ticket
		if ticket.ArchivedAt.Valid {
			return storage.ErrTicketArchived
		}
		if ticket.FocusPaused {
			return fmt.Errorf("%s is paused; open Kanbi to review its checkpoint and resume it", ticket.DisplayID)
		}
		req.SendPrompt = req.SendPrompt || !ticket.SessionID.Valid
		if req.Branch != "" && ticket.BoardWorktreeMode != storage.WorktreeModeGit {
			return fmt.Errorf("--branch requires a Git worktree board; board %q uses a shared directory", ticket.BoardName)
		}
		if ticket.BoardWorktreeMode == storage.WorktreeModeGit {
			current, exists, err := l.manager.Store.CurrentWorkspace(ctx, ticket.ID)
			if err != nil {
				return err
			}
			switch {
			case exists:
				if req.Branch != "" && req.Branch != current.BranchName {
					return fmt.Errorf("%s already uses branch %q; omit --branch to reopen it", ticket.DisplayID, current.BranchName)
				}
			case ticket.SessionActive:
				if req.Branch != "" {
					return fmt.Errorf("%s already has an active session; omit --branch to focus it", ticket.DisplayID)
				}
			case req.Branch == "":
				return fmt.Errorf("Git worktree required for board %q; run kanbi open %s --board %q --branch <new-branch-name>", ticket.BoardName, ticket.DisplayID, ticket.BoardName)
			default:
				_, err := l.manager.workspaceService().Provision(ctx, workspace.ProvisionOptions{
					BoardID: ticket.BoardID, BoardUUID: ticket.BoardUUID, BoardCWD: ticket.BoardWorkdir,
					TicketID: ticket.ID, Branch: req.Branch, RequireCleanSource: true,
				})
				if err != nil {
					return fmt.Errorf("prepare ticket worktree: %w", err)
				}
				// Like the TUI, a migrated ticket starts its first attempt in the new worktree.
				req.StartFresh = ticket.SessionID.Valid
				req.SendPrompt = true
			}
		}
	}

	if req.Ticket.BoardWorktreeMode == storage.WorktreeModeGit && (!req.Ticket.SessionActive || req.StartFresh) {
		workspace, ok, err := l.manager.Store.CurrentWorkspace(ctx, req.Ticket.ID)
		if err != nil {
			return err
		}
		if ok {
			service := l.manager.workspaceService()
			if workspace.State == storage.WorkspaceStateIntegrated {
				if _, err := service.Rehydrate(ctx, workspace); err != nil {
					return err
				}
			} else if err := service.ValidateCurrent(ctx, workspace); err != nil {
				if markErr := l.manager.Store.RecordWorkspaceMismatch(ctx, workspace, err.Error()); markErr != nil {
					return markErr
				}
				reason := "validate ticket workspace: " + err.Error()
				if !req.Ticket.SessionActive && (workspace.State == storage.WorkspaceStateReady || workspace.State == storage.WorkspaceStateRepairNeeded) {
					if branch, e := service.AdoptionCandidate(ctx, workspace); e == nil {
						return session.RepairNeededError{Ticket: req.Ticket, Reason: reason, AdoptBranch: branch}
					}
				}
				return errors.New(reason)
			}
			fresh, err := l.manager.Store.TicketByID(ctx, req.Ticket.ID)
			if err != nil {
				return err
			}
			if !req.StartFresh {
				fresh.Harness = req.Ticket.Harness
			}
			req.Ticket = fresh
		}
	}
	if req.StartFresh && req.Ticket.SessionActive {
		if err := l.manager.CloseSession(ctx, req.Ticket); err != nil {
			return err
		}
	}
	decision, err := l.Decide(ctx, req)
	if err != nil {
		return err
	}
	switch decision.Action {
	case lifecycleActionSwitch:
		if ctx.Value(operatorWakeContextKey{}) != nil {
			return nil
		}
		ref := ContainerRefFromTicket(decision.Ticket)
		a, e := l.manager.multiplexerAdapter(ref.Kind)
		if e != nil {
			return e
		}
		return a.Focus(ctx, ref)
	case lifecycleActionRepair:
		return RepairNeededError{Ticket: decision.Ticket, Reason: decision.Reason}
	case lifecycleActionStart, lifecycleActionResume:
		return l.launch(ctx, decision, req.SendPrompt, req.OperatorWakeID)
	default:
		return fmt.Errorf("unknown lifecycle action %q", decision.Action)
	}
}

func (l ticketLifecycle) Decide(ctx context.Context, req lifecycleRequest) (lifecycleDecision, error) {
	ticket := req.Ticket
	var err error
	if !req.SendPrompt && !req.StartFresh {
		ticket, err = l.manager.recoverMissingSessionRef(ctx, ticket)
		if err != nil {
			return lifecycleDecision{}, err
		}
	}
	policyReq := session.Request{Ticket: ticket, SendPrompt: req.SendPrompt, StartFresh: req.StartFresh}
	if !req.StartFresh && !req.SendPrompt && ticket.SessionID.Valid && ticket.SessionActive {
		name := TicketWindowName(ticket)
		containerRef := ContainerRefFromTicket(ticket)
		if containerRef.Name == "" {
			containerRef.Name = name
		}
		if !supportedKind(containerRef.Kind) {
			return lifecycleDecision{}, RepairNeededError{Ticket: ticket, Reason: "legacy runtime retired; close the old terminal externally before explicitly starting a new attempt"}
		}
		a, _ := l.manager.multiplexerAdapter(containerRef.Kind)
		valid, validateErr := a.Validate(ctx, containerRef)
		if validateErr != nil {
			return lifecycleDecision{}, validateErr
		}
		if valid {
			policyReq.ContainerValid = true
			policyReq.ContainerRef = containerRef.Target()
		}

	}
	return session.Decide(policyReq)
}

func (l ticketLifecycle) launch(ctx context.Context, decision lifecycleDecision, sendPrompt bool, wakeID int64) error {
	ticket := decision.Ticket
	name := TicketWindowName(ticket)
	var renderedPrompt string
	var promptAlreadySent bool
	var refFile string
	var refToken string
	var err error
	if sendPrompt && ticket.Harness == "codex" && decision.Action != lifecycleActionResume {
		unlock, lockErr := l.manager.acquireCodexCaptureLock(ctx)
		if lockErr != nil {
			return lockErr
		}
		defer unlock()
	}
	launchStartedAt := time.Now().UTC()
	if sendPrompt {
		renderedPrompt = prompt.Render(ticket.DisplayID, ticket.Title, ticket.Body)
	}
	muxKind := l.manager.configuredKind()
	command, err := harness.StartCommand(l.manager.Config.Harnesses, ticket.Harness)
	if err != nil {
		return err
	}
	herdrPaneFirst := muxKind == multiplexer.KindHerdr && l.manager.herdrAdapter().UsesAgentStart(command, ticket.Harness)
	resuming := decision.Action == lifecycleActionResume
	if resuming {
		command, err = harness.ResumeCommand(l.manager.Config.Harnesses, ticket.Harness, ticket.SessionRef.String)
		if err != nil {
			return err
		}
	} else if !herdrPaneFirst || !sendPrompt {
		command, promptAlreadySent, err = harness.StartCommandWithPrompt(l.manager.Config.Harnesses, ticket.Harness, renderedPrompt, sendPrompt)
		if err != nil {
			return err
		}
	}
	if ticket.Harness == "pi" && sendPrompt {
		command, refFile, refToken, err = l.manager.commandWithPiSessionRefCapture(ticket, command)
		if err != nil {
			return err
		}
	}

	launchCWD := ticket.BoardWorkdir
	var launchWorkspace storage.Workspace
	if ticket.BoardWorktreeMode == storage.WorktreeModeGit {
		service := l.manager.workspaceService()
		if service == nil || l.manager.Store == nil {
			return errors.New("Git worktree mode requires durable storage and a workspace service")
		}
		var ok bool
		launchWorkspace, ok, err = l.manager.Store.CurrentWorkspace(ctx, ticket.ID)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("ticket has no prepared Git workspace; reopen it and choose a branch")
		}
		if err := service.ValidateCurrent(ctx, launchWorkspace); err != nil {
			_ = l.manager.Store.RecordWorkspaceMismatch(ctx, launchWorkspace, err.Error())
			return fmt.Errorf("validate ticket workspace: %w", err)
		}
		launchCWD = launchWorkspace.LaunchCWD
	}
	claim := storage.Session{TicketID: ticket.ID, Harness: ticket.Harness, Multiplexer: string(muxKind), Status: kanban.StateStarting, LaunchCWD: sql.NullString{String: launchCWD, Valid: strings.TrimSpace(launchCWD) != ""}}
	if launchWorkspace.ID != 0 {
		claim.WorkspaceID = sql.NullInt64{Int64: launchWorkspace.ID, Valid: true}
	}
	if ticket.SessionRef.Valid {
		claim.HarnessSessionRef = ticket.SessionRef
	}
	if muxKind == multiplexer.KindHerdr {
		claim.MuxContainerName = sql.NullString{String: name, Valid: true}
		if namespace := l.manager.currentHerdrWorkspace(ctx); namespace != "" {
			claim.MuxNamespace = sql.NullString{String: namespace, Valid: true}
		}
	}
	var claimID int64
	if l.manager.Store != nil {
		if wakeID != 0 {
			claimID, err = l.manager.Store.ClaimOperatorWakeSession(ctx, ticket.OperatorID, claim, wakeID)
		} else {
			claimID, err = l.manager.Store.ClaimSession(ctx, ticket.ID, claim, decision.ReplaceActive)
		}
		if err != nil {
			return err
		}
	}
	// Only opt in at a known pre-submission failure with verified cleanup.
	retryable := false
	failClaim := func(cause error) error {
		if l.manager.Store == nil || claimID == 0 {
			return cause
		}
		saveCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if wakeID != 0 && !resuming {
			if markErr := l.manager.Store.FailOperatorWakeLaunch(saveCtx, ticket.OperatorID, wakeID, claimID, cause.Error(), retryable); markErr != nil {
				return errors.Join(cause, fmt.Errorf("record scheduled launch failure: %w", markErr))
			}
			return recordedWakeFailure{cause}
		}
		if markErr := l.manager.Store.FailSessionLaunch(saveCtx, claimID, cause.Error()); markErr != nil {
			return errors.Join(cause, fmt.Errorf("mark launch failed: %w", markErr))
		}
		return cause
	}

	if claimID != 0 {
		messageDBPath := l.manager.Config.DBPath
		if messageDBPath != "" {
			messageDBPath, err = filepath.Abs(messageDBPath)
			if err != nil {
				return failClaim(fmt.Errorf("resolve mailbox database path: %w", err))
			}
		}
		command, err = l.manager.prepareMessageLaunch(command, claimID, ticket.Harness, launchCWD)
		if err != nil {
			return failClaim(err)
		}
		command = commandWithMessageIdentity(command, claimID, messageDBPath)
	}

	var containerRef multiplexer.ContainerRef
	namespace := claim.MuxNamespace.String
	if muxKind == multiplexer.KindHerdrCore {
		namespace = l.manager.Config.Multiplexer.HerdrCore.Session
	}
	adapter, adapterErr := l.manager.multiplexerAdapter(muxKind)
	if adapterErr != nil {
		err = adapterErr
	} else {
		containerRef, err = adapter.Launch(ctx, multiplexer.LaunchSpec{Name: name, CWD: launchCWD, Command: command, AgentKind: ticket.Harness, Namespace: namespace})
	}
	if err != nil {
		_, beforePrompt := err.(herdrmux.BeforePromptError)
		retryable = beforePrompt && !promptAlreadySent
		err = failClaim(err)
		if resuming {
			return ResumeFailedError{Ticket: ticket, Err: err}
		}
		return err
	}
	// Some interactive Pi and Claude versions only populate their editor from an
	// initial prompt argument. Explicitly submit once after the container is live.
	// Versions that auto-submit positional prompts treat Enter on the now-empty
	// editor as a no-op.
	if (ticket.Harness == "pi" || ticket.Harness == "claude") && sendPrompt && promptAlreadySent {
		adapter, adapterErr := l.manager.multiplexerAdapter(containerRef.Kind)
		if adapterErr != nil {
			if cleanupErr := l.cleanupLaunchedContainer(ctx, containerRef); cleanupErr != nil {
				adapterErr = errors.Join(adapterErr, fmt.Errorf("cleanup failed container: %w", cleanupErr))
			}
			return failClaim(adapterErr)
		}
		if submitErr := adapter.SendKeys(ctx, containerRef, "Enter"); submitErr != nil {
			if cleanupErr := l.cleanupLaunchedContainer(ctx, containerRef); cleanupErr != nil {
				submitErr = errors.Join(submitErr, fmt.Errorf("cleanup failed container: %w", cleanupErr))
			}
			return fmt.Errorf("submit %s initial prompt: %w", ticket.Harness, failClaim(submitErr))
		}
	}
	if resuming {
		checkAfter := l.manager.ResumeCheckAfter
		if checkAfter <= 0 {
			checkAfter = defaultResumeCheckAfter
		}
		liveErr := l.manager.waitHerdrContainerLive(ctx, containerRef, checkAfter)
		if liveErr != nil {
			if cleanupErr := l.cleanupLaunchedContainer(ctx, containerRef); cleanupErr != nil {
				liveErr = errors.Join(liveErr, fmt.Errorf("cleanup failed container: %w", cleanupErr))
			}
			return ResumeFailedError{Ticket: ticket, Err: failClaim(liveErr)}
		}
	}

	ses := storage.Session{TicketID: ticket.ID, Harness: ticket.Harness, Multiplexer: string(containerRef.Kind), Status: kanban.StateRunning, LaunchCWD: sql.NullString{String: launchCWD, Valid: strings.TrimSpace(launchCWD) != ""}}
	if launchWorkspace.ID != 0 {
		ses.WorkspaceID = sql.NullInt64{Int64: launchWorkspace.ID, Valid: true}
	}
	if ses.Multiplexer == "" {
		ses.Multiplexer = string(multiplexer.KindHerdr)
	}
	ApplyContainerRefToSession(&ses, containerRef)
	if ticket.SessionRef.Valid {
		ses.HarnessSessionRef = sql.NullString{String: ticket.SessionRef.String, Valid: true}
	} else if promptAlreadySent && l.manager.Store != nil {
		deadline := time.Now().Add(2 * time.Second)
		for {
			out, readErr := adapter.Read(ctx, containerRef, multiplexer.ReadOptions{Lines: 200})
			if errors.Is(readErr, multiplexer.ErrContainerNotFound) {
				return failClaim(fmt.Errorf("harness exited during startup: %w", readErr))
			}
			if readErr == nil {
				if ref, ok := harness.ParseSessionRef(out, harness.SessionRefPattern(l.manager.Config.Harnesses, ticket.Harness)); ok {
					ses.HarnessSessionRef = sql.NullString{String: ref, Valid: true}
					break
				}
			}
			if l.manager.nativeHarness(ticket.Harness) || time.Now().After(deadline) {
				break
			}
			select {
			case <-ctx.Done():
				cause := ctx.Err()
				if cleanupErr := l.cleanupLaunchedContainer(ctx, containerRef); cleanupErr != nil {
					cause = errors.Join(cause, cleanupErr)
				}
				return failClaim(cause)
			case <-time.After(50 * time.Millisecond):
			}
		}
		if ref, ok := l.manager.captureSessionRef(ctx, ticket.Harness, renderedPrompt, launchCWD, launchStartedAt, refFile, refToken, containerRef); ok && !ses.HarnessSessionRef.Valid {
			ses.HarnessSessionRef = sql.NullString{String: ref, Valid: true}
		}
	}
	if l.manager.Store != nil {
		if err := l.manager.Store.CompleteSessionLaunch(ctx, claimID, ses); err != nil {
			if cleanupErr := l.cleanupLaunchedContainer(ctx, containerRef); cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("cleanup failed container: %w", cleanupErr))
			}
			return failClaim(err)
		}
		insertedSessionID := claimID
		if !ses.HarnessSessionRef.Valid && !sendPrompt {
			if ref, ok := l.manager.captureNativeSessionRef(ctx, containerRef, ticket.Harness); ok {
				if err := l.manager.Store.CaptureSessionRef(ctx, claimID, ref); err != nil {
					return err
				}
				ses.HarnessSessionRef = sql.NullString{String: ref, Valid: true}
			}
		}
		// If we didn't capture the ref before upserting (e.g. Pi extension fires slowly),
		// keep polling and update exactly the session row created by this launch.
		if !ses.HarnessSessionRef.Valid && sendPrompt && refFile != "" {
			l.manager.startSessionRefCapture(insertedSessionID, ticket.Harness, defaultPiRefCaptureTimeout, func() (string, bool) {
				if ref, ok := readPiSessionRefFile(refFile, refToken); ok {
					return ref, true
				}
				if !l.manager.nativeHarness(ticket.Harness) {
					return "", false
				}
				if ref, ok := l.manager.captureNativeSessionRef(l.manager.background.ctx, containerRef, ticket.Harness); ok {
					return ref, true
				}
				return harness.CaptureSessionRefInCWD(ticket.Harness, renderedPrompt, launchCWD, launchStartedAt)
			})
		}
		if !ses.HarnessSessionRef.Valid && sendPrompt && !promptAlreadySent && ticket.Harness == "copilot" && l.manager.nativeHarness(ticket.Harness) {
			harnessName := ticket.Harness
			cwd := launchCWD
			promptText := renderedPrompt
			since := launchStartedAt
			l.manager.startSessionRefCapture(insertedSessionID, harnessName, defaultPiRefCaptureTimeout, func() (string, bool) {
				if ref, ok := l.manager.captureNativeSessionRef(l.manager.background.ctx, containerRef, harnessName); ok {
					return ref, true
				}
				return harness.CaptureSessionRefInCWD(harnessName, promptText, cwd, since)
			})
		}
		// Claude Code can sit on the workspace-trust dialog for an unbounded
		// amount of time, so keep observing Herdr (with history fallback)
		// well past the synchronous capture deadline, even for open-only launches.
		if !ses.HarnessSessionRef.Valid && ticket.Harness == "claude" && l.manager.nativeHarness(ticket.Harness) {
			harnessName := ticket.Harness
			cwd := launchCWD
			promptText := renderedPrompt
			since := launchStartedAt
			l.manager.startSessionRefCapture(insertedSessionID, harnessName, defaultClaudeRefCaptureTimeout, func() (string, bool) {
				if ref, ok := l.manager.captureNativeSessionRef(l.manager.background.ctx, containerRef, harnessName); ok {
					return ref, true
				}
				return harness.CaptureSessionRefInCWD(harnessName, promptText, cwd, since)
			})
		}
	}
	if sendPrompt && !promptAlreadySent {
		ready := harness.PromptReadyPattern(l.manager.Config.Harnesses, ticket.Harness)
		adapter, adapterErr := l.manager.multiplexerAdapter(containerRef.Kind)
		if adapterErr != nil {
			return failClaim(adapterErr)
		}
		readOptions := multiplexer.ReadOptions{}
		if containerRef.Kind == multiplexer.KindHerdr {
			readOptions.Lines = 200
		}
		var promptErr error
		if herdrPaneFirst {
			promptErr = l.manager.herdrAdapter().SubmitPrompt(ctx, containerRef, renderedPrompt, l.manager.Config.PromptReadyTimeout)
		} else {
			promptErr = l.manager.WaitAndSendPrompt(ctx, adapter, containerRef, readOptions, renderedPrompt, ready, l.manager.Config.PromptReadyTimeout)
		}
		var confirmedClaudeRef string
		if errors.Is(promptErr, herdrmux.ErrPromptAcceptanceTimeout) &&
			ticket.Harness == "claude" && l.manager.nativeHarness("claude") {
			// A short Claude turn can finish without Herdr observing the status
			// transition. Require both the current pane's native identity and
			// its persisted user prompt before treating the turn as accepted.
			native, hasNative := l.manager.captureNativeSessionRef(ctx, containerRef, "claude")
			if hasNative {
				history, found := harness.CaptureSessionRefInCWD("claude", renderedPrompt, launchCWD, launchStartedAt)
				if found && history == native {
					confirmedClaudeRef = native
					promptErr = nil
				}
			}
		}
		if promptErr != nil {
			if cleanupErr := l.cleanupLaunchedContainer(ctx, containerRef); cleanupErr != nil {
				promptErr = errors.Join(promptErr, fmt.Errorf("cleanup failed container: %w", cleanupErr))
			} else {
				switch promptErr.(type) {
				case herdrmux.BeforePromptError, errEditorTimeout:
					retryable = true
				}
			}
			return PromptReadyError{WindowName: name, Prompt: renderedPrompt, Ready: ready, Err: failClaim(promptErr)}
		}
		promptSubmittedAt := time.Now().UTC()
		if l.manager.Store != nil {
			ref, captured := confirmedClaudeRef, confirmedClaudeRef != ""
			if !captured {
				out, _ := adapter.Read(ctx, containerRef, readOptions)
				ref, captured = harness.ParseSessionRef(out, harness.SessionRefPattern(l.manager.Config.Harnesses, ticket.Harness))
			}
			if !captured && herdrPaneFirst {
				// Pane-first launches deliver the prompt after the durable claim is
				// completed. Capture synchronously so short-lived CLI commands do not
				// cancel the only opportunity to persist the resume handle on exit.
				ref, captured = l.manager.captureSessionRef(ctx, ticket.Harness, renderedPrompt, launchCWD, launchStartedAt, refFile, refToken, containerRef)
			}
			if captured {
				// Prompt delivery can outlive this claim if another process starts
				// fresh. Persist against the claim created for this launch, never
				// whichever attempt happens to be active now.
				if err := l.manager.Store.CaptureSessionRef(ctx, claimID, ref); err != nil {
					l.manager.reportBackgroundError(fmt.Errorf("capture %s session ref for session %d: %w", ticket.Harness, claimID, err))
				}
			} else if ticket.Harness == "codex" && herdrPaneFirst && l.manager.nativeHarness(ticket.Harness) {
				// Codex may write history after Herdr accepts the prompt. Bound
				// retries by session creation time so a later identical launch
				// cannot be mistaken for this attempt.
				l.manager.startSessionRefCapture(claimID, ticket.Harness, defaultCodexRefCaptureTimeout, func() (string, bool) {
					if ref, ok := l.manager.captureNativeSessionRef(l.manager.background.ctx, containerRef, ticket.Harness); ok {
						return ref, true
					}
					return harness.CaptureCodexSessionRefBefore(renderedPrompt, launchCWD, launchStartedAt, promptSubmittedAt)
				})
			}
		}
	}
	if l.manager.Store != nil && claimID != 0 {
		notifyCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		if err := l.manager.NotifySessionMessages(notifyCtx, claimID); err != nil && notifyCtx.Err() == nil {
			l.manager.reportBackgroundError(err)
		}
		cancel()
	}
	if ((muxKind == multiplexer.KindHerdr && l.manager.Config.Multiplexer.Herdr.FocusOnOpen) || (muxKind == multiplexer.KindHerdrCore && l.manager.Config.Multiplexer.HerdrCore.FocusOnOpen)) && ctx.Value(operatorWakeContextKey{}) == nil {
		return adapter.Focus(ctx, containerRef)
	}
	return nil
}

func (l ticketLifecycle) cleanupLaunchedContainer(ctx context.Context, ref multiplexer.ContainerRef) error {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	cleanupCtx = multiplexer.WithOperationLock(cleanupCtx, multiplexer.OperationLock(ctx))
	defer cancel()
	a, e := l.manager.multiplexerAdapter(ref.Kind)
	if e != nil {
		return e
	}
	return a.Close(cleanupCtx, ref)
}
