package herdr

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/carlotran4/kanbi/internal/kanban"
	"github.com/carlotran4/kanbi/internal/multiplexer"
)

type Config struct {
	Binary            string
	Session           string
	WorkspaceStrategy string
	FocusOnOpen       bool
}

type Runner interface {
	Run(ctx context.Context, name string, args ...string) (string, error)
}

type ExecRunner struct {
	Session string
	// Preview bounds do not apply to normal runtime transcript reads.
	Preview bool
}

func (r ExecRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if file := multiplexer.OperationLock(ctx); file != nil {
		cmd.ExtraFiles = []*os.File{file}
	}
	if r.Session != "" {
		cmd.Env = append(cmd.Environ(), "HERDR_SESSION="+r.Session)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if r.Preview {
		bounded := &previewBuffer{}
		cmd.Stdout, cmd.Stderr = bounded, bounded
		err := cmd.Run()
		return bounded.String(), err
	}
	err := cmd.Run()
	return out.String(), err
}

type Adapter struct {
	Config Config
	Runner Runner
}

func NewAdapter(cfg Config) *Adapter {
	if cfg.Binary == "" {
		cfg.Binary = "herdr"
	}
	if cfg.Session == "" {
		cfg.Session = "default"
	}
	if cfg.WorkspaceStrategy == "" {
		cfg.WorkspaceStrategy = "board"
	}
	return &Adapter{Config: cfg, Runner: ExecRunner{Session: cfg.Session}}
}

var _ multiplexer.Interface = (*Adapter)(nil)

func (a *Adapter) Kind() multiplexer.Kind { return multiplexer.KindHerdr }

func (a *Adapter) Ensure(ctx context.Context, namespace string) error {
	if namespace == "" {
		return nil
	}
	_, err := a.run(ctx, "workspace", "get", namespace)
	return err
}

// CurrentWorkspace returns the workspace ID of the Herdr pane this process is
// running in, so ticket panes can be opened as new tabs alongside it instead
// of spawning a separate workspace.
func (a *Adapter) CurrentWorkspace(ctx context.Context) (string, error) {
	out, err := a.run(ctx, "pane", "current")
	if err != nil {
		return "", err
	}
	obj := parseObject(out)
	workspaceID := firstString(obj, "result.pane.workspace_id", "pane.workspace_id", "workspace_id", "workspaceId")
	if workspaceID == "" {
		return "", errors.New("herdr pane current: missing workspace id")
	}
	return workspaceID, nil
}

func (a *Adapter) Launch(ctx context.Context, spec multiplexer.LaunchSpec) (multiplexer.ContainerRef, error) {
	if err := a.CheckLaunchContract(ctx); err != nil {
		return multiplexer.ContainerRef{}, BeforePromptError{err}
	}
	workspaceID := spec.Namespace
	if workspaceID == "" {
		var err error
		workspaceID, err = a.workspaceForLaunch(ctx, spec)
		if err != nil {
			return multiplexer.ContainerRef{}, BeforePromptError{err}
		}
	}
	return a.launchPaneFirst(ctx, spec, workspaceID)
}

// CheckLaunchContract rejects unsupported Herdr commands before creating resources.
// Herdr 0.9.3 is the minimum tested release.
func (a *Adapter) CheckLaunchContract(ctx context.Context) error {
	out, err := a.run(ctx, "agent", "start", "--help")
	if err != nil {
		return herdrCommandError("check launch contract (install Herdr 0.9.3 or newer)", out, err)
	}
	return ValidateLaunchHelp(out)
}

// ValidateLaunchHelp checks the required agent launch command surface.
func ValidateLaunchHelp(out string) error {
	if !strings.Contains(out, "--kind") || !strings.Contains(out, "--pane") {
		return errors.New("unsupported Herdr launch API; install Herdr 0.9.3 or newer with agent start --kind and --pane")
	}
	return nil
}

// UsesAgentStart distinguishes recognized-agent readiness from raw command launch.
func (a *Adapter) UsesAgentStart(command []string, kind string) bool {
	_, _, _, err := paneFirstInvocation(multiplexer.LaunchSpec{Command: command, AgentKind: kind})
	return err == nil
}

func (a *Adapter) Rename(ctx context.Context, ref multiplexer.ContainerRef, name string) error {
	if err := a.checkTerminalIdentity(ctx, ref); err != nil {
		return err
	}
	tab := refMeta(ref, "tab_id", "result.tab.tab_id")
	if tab == "" {
		return nil
	}
	_, err := a.run(ctx, "tab", "rename", tab, name)
	return err
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }

func (a *Adapter) launchPaneFirst(ctx context.Context, spec multiplexer.LaunchSpec, workspaceID string) (multiplexer.ContainerRef, error) {
	name := spec.Name
	if name == "" {
		name = "kanbi-agent"
	}
	kind, env, agentArgs, invocationErr := paneFirstInvocation(spec)
	raw := invocationErr != nil
	if raw {
		env = nil
	}

	// Create the shell directly in its own tab. Splitting the board and then
	// moving that pane produces a visible half-width resize during every launch.
	createArgs := []string{"tab", "create", "--workspace", workspaceID, "--label", name}
	if spec.CWD != "" {
		createArgs = append(createArgs, "--cwd", spec.CWD)
	}
	for _, assignment := range env {
		createArgs = append(createArgs, "--env", assignment)
	}
	createArgs = append(createArgs, "--no-focus")
	createOut, err := a.run(ctx, createArgs...)
	if err != nil {
		return multiplexer.ContainerRef{}, herdrCommandError("create agent tab", createOut, err)
	}
	createInfo := parseObject(createOut)
	paneID := firstString(createInfo, "result.root_pane.pane_id", "root_pane.pane_id")
	if paneID == "" {
		cause := errors.New("herdr tab create: missing root pane id")
		if tabID := firstString(createInfo, "result.tab.tab_id", "tab.tab_id"); tabID != "" {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			cleanupCtx = multiplexer.WithOperationLock(cleanupCtx, multiplexer.OperationLock(ctx))
			defer cancel()
			if out, err := a.run(cleanupCtx, "tab", "close", tabID); err != nil {
				return multiplexer.ContainerRef{}, errors.Join(cause, herdrCommandError("clean up agent tab", out, err))
			}
		}
		return multiplexer.ContainerRef{}, cause
	}
	cleanup := func(cause error) error {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		cleanupCtx = multiplexer.WithOperationLock(cleanupCtx, multiplexer.OperationLock(ctx))
		defer cancel()
		closeOut, closeErr := a.run(cleanupCtx, "pane", "close", paneID)
		if closeErr != nil {
			return errors.Join(cause, herdrCommandError("clean up agent pane", closeOut, closeErr))
		}
		return cause
	}

	agentName := paneFirstAgentName(name, paneID)
	args := []string{"agent", "start", agentName, "--kind", kind, "--pane", paneID, "--"}
	args = append(args, agentArgs...)
	var startOut string
	if raw {
		parts := make([]string, len(spec.Command))
		for i, arg := range spec.Command {
			parts[i] = shellQuote(arg)
		}
		startOut, err = a.run(ctx, "pane", "run", paneID, "exec "+strings.Join(parts, " "))
	} else {
		startOut, err = a.startAgentWhenPaneReady(ctx, args)
	}
	if err != nil {
		cause := herdrCommandError("start agent", startOut, err)
		response := parseObject(startOut)
		if firstString(response, "error.code") == "agent_not_ready" &&
			strings.Contains(firstString(response, "error.message"), "blocked during startup") {
			if kind == "claude" {
				cause = fmt.Errorf("Claude Code is waiting during startup. Open Claude Code directly in the ticket directory to review its startup prompts, then use Start fresh in Kanbi: %w", cause)
			}
			return multiplexer.ContainerRef{}, cleanup(cause)
		}
		return multiplexer.ContainerRef{}, cleanup(BeforePromptError{cause})
	}
	startInfo := parseObject(startOut)
	agentTarget := firstString(startInfo, "target", "agent_target", "agentTarget", "agent.name", "name", "result.agent.name")
	if agentTarget == "" {
		agentTarget = agentName
		if raw {
			agentTarget = paneID
		}
	}
	info := mergeObjects(createInfo, startInfo)
	info["pane_id"] = paneID
	if terminal := firstString(createInfo, "result.root_pane.terminal_id", "root_pane.terminal_id"); terminal != "" {
		info["terminal_id"] = terminal
	}
	info["tab_id"] = firstString(createInfo, "result.tab.tab_id", "tab.tab_id")
	if socket, err := a.FleetServer(ctx); err == nil {
		info["server_socket"] = socket
	}
	metadata := mergeMetadata(spec.Metadata, info)
	return multiplexer.ContainerRef{Kind: multiplexer.KindHerdr, Namespace: workspaceID, ID: agentTarget, Name: name, Metadata: metadata}, nil
}

func (a *Adapter) Validate(ctx context.Context, ref multiplexer.ContainerRef) (bool, error) {
	if err := a.checkTerminalIdentity(ctx, ref); err != nil {
		if errors.Is(err, multiplexer.ErrContainerNotFound) {
			return false, nil
		}
		return false, err
	}
	detection, err := a.Detect(ctx, ref)
	if err != nil {
		return false, err
	}
	if detection.Source != multiplexer.DetectionSourceUnknown {
		return true, nil
	}
	if _, err := a.Read(ctx, ref, multiplexer.ReadOptions{Lines: 1}); err != nil {
		if errors.Is(err, multiplexer.ErrContainerNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (a *Adapter) Focus(ctx context.Context, ref multiplexer.ContainerRef) error {
	if err := a.checkTerminalIdentity(ctx, ref); err != nil {
		return err
	}
	target := ref.Target()
	if target == "" {
		return errors.New("herdr focus target is empty")
	}
	if _, err := a.run(ctx, "agent", "focus", target); err == nil {
		return nil
	}
	paneID := refMeta(ref, "pane_id", "paneId", "result.agent.pane_id", "result.pane_id")
	if paneID == "" {
		paneID = target
	}
	if refMeta(ref, "terminal_id") != "" {
		return a.FleetFocus(ctx, paneID)
	}
	tabID := refMeta(ref, "tab_id", "result.tab.tab_id")
	if tabID != "" {
		_, err := a.run(ctx, "tab", "focus", tabID)
		return err
	}
	_, err := a.run(ctx, "pane", "focus", "--pane", paneID)
	return err
}

func (a *Adapter) Read(ctx context.Context, ref multiplexer.ContainerRef, opts multiplexer.ReadOptions) (string, error) {
	if err := a.checkTerminalIdentity(ctx, ref); err != nil {
		return "", err
	}
	target := ref.Target()
	if target == "" {
		return "", errors.New("herdr read target is empty")
	}
	args := []string{"agent", "read", target, "--source", "recent-unwrapped"}
	if opts.Lines > 0 {
		args = append(args, "--lines", fmt.Sprint(opts.Lines))
	}
	out, err := a.run(ctx, args...)
	if err == nil {
		return readText(out), nil
	}
	paneID := refMeta(ref, "pane_id", "paneId", "result.agent.pane_id", "result.pane_id")
	if paneID == "" {
		paneID = target
	}
	args = []string{"pane", "read", paneID, "--source", "recent-unwrapped"}
	if opts.Lines > 0 {
		args = append(args, "--lines", fmt.Sprint(opts.Lines))
	}
	out, err = a.run(ctx, args...)
	if err != nil {
		if isNotFoundResponse(out, err) {
			return out, fmt.Errorf("%w: %s", multiplexer.ErrContainerNotFound, strings.TrimSpace(out))
		}
		return out, herdrCommandError("pane read", out, err)
	}
	return readText(out), nil
}

func isNotFoundResponse(out string, err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(out + " " + err.Error())
	return strings.Contains(text, "agent_not_found") ||
		strings.Contains(text, "pane_not_found") ||
		strings.Contains(text, "agent target") && strings.Contains(text, "not found") ||
		strings.Contains(text, "pane ") && strings.Contains(text, "not found")
}

func (a *Adapter) SendKeys(ctx context.Context, ref multiplexer.ContainerRef, keys ...string) error {
	if err := a.checkTerminalIdentity(ctx, ref); err != nil {
		return err
	}
	paneID := refMeta(ref, "pane_id", "paneId", "result.agent.pane_id", "result.pane_id")
	if paneID == "" {
		paneID = ref.Target()
	}
	if paneID == "" {
		return errors.New("herdr send target is empty")
	}
	args := append([]string{"pane", "send-keys", paneID}, herdrKeys(keys)...)
	_, err := a.run(ctx, args...)
	return err
}

func (a *Adapter) SendText(ctx context.Context, ref multiplexer.ContainerRef, text string) error {
	if err := a.checkTerminalIdentity(ctx, ref); err != nil {
		return err
	}
	paneID := refMeta(ref, "pane_id", "paneId", "result.agent.pane_id", "result.pane_id")
	if paneID == "" {
		paneID = ref.Target()
	}
	if paneID == "" {
		return errors.New("herdr send target is empty")
	}
	_, err := a.run(ctx, "pane", "send-text", paneID, text)
	return err
}

// ErrPromptAcceptanceTimeout indicates Herdr timed out after prompt submission
// began and could not confirm acceptance.
var ErrPromptAcceptanceTimeout = errors.New("Herdr could not confirm prompt acceptance")

// BeforePromptError distinguishes startup or editor failure from an
// ambiguous submission. Any pane created by a failed Launch was cleaned up.
type BeforePromptError struct{ Err error }

func (e BeforePromptError) Error() string { return e.Err.Error() }
func (e BeforePromptError) Unwrap() error { return e.Err }

// SubmitPrompt uses Herdr's harness-aware submission instead of racing pasted
// input with Enter. Wait only for acceptance, not the model's completed turn.
func (a *Adapter) SubmitPrompt(ctx context.Context, ref multiplexer.ContainerRef, text string, timeout time.Duration) error {
	if ref.Target() == "" {
		return errors.New("herdr prompt target is empty")
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	if err := a.waitPromptEditor(ctx, ref, timeout); err != nil {
		return BeforePromptError{err}
	}
	// Leave room for Herdr's fixed five-second stalled check even with the
	// default five-second readiness timeout.
	acceptTimeout := timeout
	if acceptTimeout < 6*time.Second {
		acceptTimeout = 6 * time.Second
	}
	out, err := a.run(ctx, "agent", "prompt", ref.Target(), text, "--wait", "--until", "working", "--until", "done", "--until", "blocked", "--timeout", fmt.Sprint(acceptTimeout.Milliseconds()))
	if err != nil && strings.Contains(out, "agent_prompt_stalled") {
		// Herdr 0.9.3 can detect readiness before the harness finishes startup.
		// Its stalled check leaves the pasted prompt in the editor. Submit that
		// existing input once after the check; never paste the prompt again.
		if keyErr := a.SendKeys(ctx, ref, "enter"); keyErr != nil {
			return errors.Join(herdrCommandError("submit prompt", out, err), keyErr)
		}
		out, err = a.run(ctx, "agent", "wait", ref.Target(), "--until", "working", "--until", "done", "--until", "blocked", "--timeout", fmt.Sprint(timeout.Milliseconds()))
	}
	if err != nil {
		cause := herdrCommandError("submit prompt", out, err)
		if firstString(parseObject(out), "error.code") == "timeout" {
			return fmt.Errorf("%w: %w", ErrPromptAcceptanceTimeout, cause)
		}
		if strings.Contains(out, "agent_not_running") {
			// The last Codex editor frame can remain visible after its process
			// exits. Herdr's error is authoritative; retain a known startup
			// failure from the pane before launch cleanup closes it.
			paneID := refMeta(ref, "pane_id", "result.agent.pane_id")
			if paneID != "" {
				if screen, readErr := a.run(ctx, "pane", "read", paneID, "--source", "visible", "--format", "text"); readErr == nil && strings.Contains(readText(screen), "account/read failed during TUI bootstrap") {
					return fmt.Errorf("Codex exited during startup: account/read failed during TUI bootstrap: %w", cause)
				}
			}
			return fmt.Errorf("agent exited before prompt submission: %w", cause)
		}
		return cause
	}
	return nil
}

// Cold-start executable installers can resemble a working agent before its
// editor exists. Confirm the observed harness input surface before pasting.
func (a *Adapter) waitPromptEditor(ctx context.Context, ref multiplexer.ContainerRef, timeout time.Duration) error {
	kind := refMeta(ref, "result.agent.agent", "agent.agent")
	var pattern string
	switch kind {
	case "pi":
		pattern = `(?m)^.*\d+(?:\.\d+)?%/\d+`
	case "codex":
		pattern = `(?m)^\s*›`
	case "claude":
		// Claude uses the same chevron as some shells. Require the editor borders.
		pattern = `(?m)^[ \t]*─{3,}[ \t]*\r?\n[ \t]*❯[^\n]*\n[ \t]*─{3,}[ \t]*\r?$`
	default:
		return nil
	}
	ready := regexp.MustCompile(pattern)
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		out, err := a.run(waitCtx, "pane", "read", refMeta(ref, "pane_id", "result.agent.pane_id"), "--source", "visible", "--format", "text")
		if err != nil {
			return herdrCommandError("wait for prompt editor", out, err)
		}
		if ready.MatchString(readText(out)) {
			return nil
		}
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("herdr %s prompt editor: %w", kind, waitCtx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (a *Adapter) Close(ctx context.Context, ref multiplexer.ContainerRef) error {
	if err := a.checkTerminalIdentity(ctx, ref); err != nil {
		return err
	}
	paneID := refMeta(ref, "pane_id", "paneId", "result.agent.pane_id", "result.pane_id")
	if paneID == "" {
		paneID = ref.Target()
	}
	if paneID == "" {
		return errors.New("herdr close target is empty")
	}
	_, err := a.run(ctx, "pane", "close", paneID)
	return err
}

func (a *Adapter) Detect(ctx context.Context, ref multiplexer.ContainerRef) (multiplexer.Detection, error) {
	if err := a.checkTerminalIdentity(ctx, ref); err != nil {
		return unknownDetection("terminal identity unavailable"), err
	}
	target := ref.Target()
	if target == "" {
		return unknownDetection("missing Herdr target"), nil
	}
	out, err := a.run(ctx, "agent", "get", target)
	if err != nil {
		detection := unknownDetection(herdrCommandError("agent get", out, err).Error())
		// Session reports are independent of agent-state detection. The pane can
		// have a verified ref even while agent.get cannot identify its process.
		paneID := refMeta(ref, "pane_id", "paneId", "result.agent.pane_id", "result.pane_id")
		if paneID == "" {
			paneID = ref.ID
		}
		if paneID != "" {
			if pane, paneErr := a.run(ctx, "pane", "get", paneID); paneErr == nil {
				detection.Session = parseAgentSession(parseObject(pane))
			}
		}
		return detection, nil
	}
	obj := parseObject(out)
	nativeSession := parseAgentSession(obj)
	state := strings.ToLower(firstString(obj, "result.agent.agent_status", "result.agent.status", "result.agent.state", "state", "status", "agent_state", "agentState", "agent.state", "agent.status"))
	if state == "" || state == "unknown" {
		detection := unknownDetection("Herdr returned unknown agent state")
		detection.Session = nativeSession
		return detection, nil
	}
	reason := firstString(obj, "result.agent.message", "result.agent.custom_status", "result.agent.customStatus", "message", "reason", "custom_status", "customStatus", "agent.message", "agent.custom_status")
	mapped := mapState(state, reason)
	if mapped == "" {
		detection := unknownDetection("Herdr returned unsupported agent state: " + state)
		detection.Session = nativeSession
		return detection, nil
	}
	ready, _ := dotted(obj, "result.agent.interactive_ready").(bool)
	if raw, ok := dotted(obj, "interactive_ready").(bool); ok {
		ready = raw
	}
	return multiplexer.Detection{InteractiveReady: ready, NativeState: state, Session: nativeSession, State: mapped, Reason: reasonFor(reason, "Herdr agent state: "+state), Source: multiplexer.DetectionSourceNative}, nil
}

func paneFirstAgentName(name, paneID string) string {
	var normalized strings.Builder
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			normalized.WriteRune(r)
		default:
			normalized.WriteByte('-')
		}
	}
	value := normalized.String()
	if value == "" {
		value = "kanbi-agent"
	}
	if value[0] < 'a' || value[0] > 'z' {
		value = "a-" + value
	}
	// Herdr retains completed agent names, so retrying the same ticket label must
	// not collide with an earlier attempt. The pane id is unique per launch;
	// hashing it keeps the internal target shell-safe and bounded.
	sum := sha256.Sum256([]byte(paneID))
	suffix := fmt.Sprintf("%x", sum[:4])
	maxBase := 32 - 1 - len(suffix)
	if len(value) > maxBase {
		value = value[:maxBase]
	}
	return value + "-" + suffix
}

func paneFirstInvocation(spec multiplexer.LaunchSpec) (kind string, env, args []string, err error) {
	command := append([]string(nil), spec.Command...)
	if len(command) == 0 {
		return "", nil, nil, errors.New("herdr agent command is empty")
	}
	if filepath.Base(command[0]) == "env" {
		command = command[1:]
		for len(command) > 0 && isEnvironmentAssignment(command[0]) {
			env = append(env, command[0])
			command = command[1:]
		}
	}
	if len(command) == 0 {
		return "", nil, nil, errors.New("herdr agent command has no executable")
	}
	kind = strings.TrimSpace(spec.AgentKind)
	if kind == "" {
		kind = filepath.Base(command[0])
	}
	if kind == "" {
		return "", nil, nil, errors.New("herdr agent kind is empty")
	}
	if command[0] != kind {
		return "", nil, nil, fmt.Errorf("pane-first Herdr requires canonical %q executable, but harness command starts with %q; custom harness executables use raw pane launch", kind, command[0])
	}
	return kind, env, command[1:], nil
}

func isEnvironmentAssignment(value string) bool {
	key, _, ok := strings.Cut(value, "=")
	if !ok || key == "" {
		return false
	}
	for i, r := range key {
		if !(r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || i > 0 && r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

func (a *Adapter) startAgentWhenPaneReady(ctx context.Context, args []string) (string, error) {
	const (
		maxAttempts = 40
		retryDelay  = 50 * time.Millisecond
	)
	var out string
	var err error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		out, err = a.run(ctx, args...)
		if err == nil || !isAgentPaneBusy(out) {
			return out, err
		}
		timer := time.NewTimer(retryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return out, ctx.Err()
		case <-timer.C:
		}
	}
	return out, err
}

func isAgentPaneBusy(out string) bool {
	return strings.Contains(strings.ToLower(out), "agent_pane_busy")
}

func herdrCommandError(operation, out string, err error) error {
	if text := strings.TrimSpace(out); text != "" {
		return fmt.Errorf("herdr %s: %w: %s", operation, err, text)
	}
	return fmt.Errorf("herdr %s: %w", operation, err)
}

func (a *Adapter) workspaceForLaunch(ctx context.Context, spec multiplexer.LaunchSpec) (string, error) {
	label := workspaceLabel(spec)
	out, err := a.run(ctx, "workspace", "list")
	if err == nil {
		if id := findWorkspace(out, spec.CWD, label); id != "" {
			return id, nil
		}
	}
	args := []string{"workspace", "create"}
	if spec.CWD != "" {
		args = append(args, "--cwd", spec.CWD)
	}
	if label != "" {
		args = append(args, "--label", label)
	}
	// Runtime creation is intentionally non-focusing. The lifecycle caller
	// focuses the finished agent only after launch and prompt delivery succeed.
	args = append(args, "--no-focus")
	out, err = a.run(ctx, args...)
	if err != nil {
		return "", err
	}
	obj := parseObject(out)
	return firstString(obj, "result.workspace.workspace_id", "result.workspace.id", "result.workspace_id", "result.workspaceId", "workspace_id", "workspaceId", "workspace.id", "id"), nil
}

func (a *Adapter) run(ctx context.Context, args ...string) (string, error) {
	if a.Runner == nil {
		a.Runner = ExecRunner{Session: a.Config.Session}
	}
	bin := a.Config.Binary
	if bin == "" {
		bin = "herdr"
	}
	return a.Runner.Run(ctx, bin, args...)
}

func mapState(state, reason string) string {
	switch state {
	case "working", "running":
		return kanban.StateRunning
	case "blocked":
		if hasPermissionEvidence(reason) {
			return kanban.StateNeedsPermission
		}
		return kanban.StateWaitingForUser
	case "done":
		return kanban.StateWaitingForUser
	case "idle":
		if strings.TrimSpace(reason) != "" {
			return kanban.StateWaitingForUser
		}
		return kanban.StateIdleUnknown
	}
	return ""
}

func hasPermissionEvidence(s string) bool {
	s = strings.ToLower(s)
	for _, needle := range []string{"permission", "approval", "approve", "allow", "authorize", "confirmation", "confirm"} {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}

func unknownDetection(reason string) multiplexer.Detection {
	return multiplexer.Detection{Reason: reason, Source: multiplexer.DetectionSourceUnknown}
}

func reasonFor(reason, fallback string) string {
	if strings.TrimSpace(reason) != "" {
		return reason
	}
	return fallback
}

func herdrKeys(keys []string) []string {
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		switch strings.ToLower(k) {
		case "enter":
			out = append(out, "enter")
		case "esc", "escape":
			out = append(out, "esc")
		case "c-c", "ctrl-c":
			out = append(out, "ctrl+c")
		default:
			out = append(out, k)
		}
	}
	return out
}

func workspaceLabel(spec multiplexer.LaunchSpec) string {
	if spec.CWD != "" {
		parts := strings.Split(strings.TrimRight(spec.CWD, "/"), "/")
		return parts[len(parts)-1]
	}
	return "kanbi"
}

func parseObject(out string) map[string]any {
	var obj map[string]any
	if err := json.Unmarshal([]byte(out), &obj); err == nil {
		return obj
	}
	var arr []map[string]any
	if err := json.Unmarshal([]byte(out), &arr); err == nil && len(arr) > 0 {
		return map[string]any{"items": arr}
	}
	return map[string]any{}
}

func findWorkspace(out, cwd, label string) string {
	var arr []map[string]any
	if err := json.Unmarshal([]byte(out), &arr); err != nil {
		var obj map[string]any
		if json.Unmarshal([]byte(out), &obj) != nil {
			return ""
		}
		for _, key := range []string{"workspaces", "result.workspaces"} {
			if v, ok := dotted(obj, key).([]any); ok {
				for _, item := range v {
					if m, ok := item.(map[string]any); ok && workspaceMatches(m, cwd, label) {
						return firstString(m, "id", "workspace_id", "workspaceId")
					}
				}
			}
		}
		return ""
	}
	for _, m := range arr {
		if workspaceMatches(m, cwd, label) {
			return firstString(m, "id", "workspace_id", "workspaceId")
		}
	}
	return ""
}

func workspaceMatches(m map[string]any, cwd, label string) bool {
	if cwd != "" && firstString(m, "cwd", "foreground_cwd", "workspace.cwd", "root_pane.cwd") == cwd {
		return true
	}
	return label != "" && firstString(m, "label", "name") == label
}

func firstString(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if v := dotted(m, key); v != nil {
			switch x := v.(type) {
			case string:
				if x != "" {
					return x
				}
			case fmt.Stringer:
				return x.String()
			}
		}
	}
	return ""
}

func mergeObjects(base, overlay map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(overlay))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range overlay {
		out[k] = v
	}
	return out
}

func dotted(m map[string]any, key string) any {
	cur := any(m)
	for _, part := range strings.Split(key, ".") {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = mm[part]
	}
	return cur
}

func mergeMetadata(existing string, obj map[string]any) string {
	base := map[string]any{}
	if existing != "" {
		_ = json.Unmarshal([]byte(existing), &base)
	}
	for k, v := range obj {
		base[k] = v
	}
	b, err := json.Marshal(base)
	if err != nil || string(b) == "{}" {
		return existing
	}
	return string(b)
}

func readText(out string) string {
	obj := parseObject(out)
	if text := firstString(obj, "result.read.text", "read.text", "text"); text != "" {
		return text
	}
	return out
}

func refMeta(ref multiplexer.ContainerRef, keys ...string) string {
	if ref.Metadata == "" {
		return ""
	}
	obj := map[string]any{}
	if json.Unmarshal([]byte(ref.Metadata), &obj) != nil {
		return ""
	}
	return firstString(obj, keys...)
}

// previewBuffer drains the command while retaining at most 256 KiB.
type previewBuffer struct{ bytes.Buffer }

func (b *previewBuffer) Write(p []byte) (int, error) {
	n := len(p)
	remaining := 256*1024 - b.Len()
	if remaining > 0 {
		_, _ = b.Buffer.Write(p[:min(len(p), remaining)])
	}
	return n, nil
}

// ReadScreen captures the current grid without altering the terminal dimensions.
func (a *Adapter) ReadScreen(ctx context.Context, ref multiplexer.ContainerRef) (string, error) {
	pane := refMeta(ref, "pane_id", "paneId", "result.agent.pane_id", "result.pane_id")
	if pane == "" {
		pane = ref.Target()
	}
	if pane == "" {
		return "", errors.New("herdr preview target is empty")
	}
	preview := *a
	if runner, ok := preview.Runner.(ExecRunner); ok {
		runner.Preview = true
		preview.Runner = runner
	} else if preview.Runner == nil {
		preview.Runner = ExecRunner{Session: a.Config.Session, Preview: true}
	}
	out, err := preview.run(ctx, "pane", "read", pane, "--source", "visible", "--format", "ansi", "--lines", "160")
	if err != nil {
		return "", err
	}
	return readText(out), nil
}

func parseAgentSession(obj map[string]any) *multiplexer.AgentSession {
	var nativeSession *multiplexer.AgentSession
	for _, prefix := range []string{"result.agent.agent_session", "result.pane.agent_session", "agent_session"} {
		value := firstString(obj, prefix+".value")
		if value != "" {
			nativeSession = &multiplexer.AgentSession{
				Source: firstString(obj, prefix+".source"),
				Agent:  firstString(obj, prefix+".agent"),
				Kind:   firstString(obj, prefix+".kind"),
				Value:  value,
			}
			break
		}
	}
	return nativeSession
}
