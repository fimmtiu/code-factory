package worker

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/fimmtiu/code-factory/internal/config"
	"github.com/fimmtiu/code-factory/internal/models"
)

// acpWorkerClient implements acp.Client on behalf of a worker goroutine.
// It streams session updates to the logfile and LastOutput buffer, and
// forwards permission requests to the main goroutine via the worker channels.
type acpWorkerClient struct {
	w       *Worker
	logFile *os.File
	logMu   sync.Mutex // guards logFile, partialLine, and committedLines

	// db and ticket state needed for permission handling.
	database     dbInterface
	identifier   string
	phase        models.TicketPhase
	activeStatus models.TicketStatus // status to restore when a permission request resolves

	// worktree is the ticket's working directory. The external permissions
	// checker is run here so it resolves relative paths and the project-level
	// config against the correct git repository.
	worktree string

	// allow holds compiled rules from the worktree's .claude/settings*.json.
	// When a permission request matches, we auto-approve without prompting,
	// since the claude-code-acp wrapper bounces every tool call through
	// canUseTool regardless of the underlying CLI's allowlist.
	allow *allowList

	logCh chan<- LogMessage

	// partialLine accumulates streaming text until a newline arrives.
	// committedLines holds up to OutputLines complete (newline-terminated) lines for display.
	partialLine    string
	committedLines []string
}

// dbInterface is the minimal subset of db.DB used by the ACP client.
// Defined as an interface so tests can substitute a fake.
type dbInterface interface {
	SetStatus(identifier string, phase models.TicketPhase, status models.TicketStatus) error
}

// toolUpdatePrefix starts each line that SessionUpdate writes for a tool call
// update.
const toolUpdatePrefix = "[tool-update]"

// flushPartialLine terminates any in-progress streaming text with a newline
// so that subsequent structured lines (like [tool] or [tool-update]) start on
// their own line in the logfile. Must be called without logMu held.
func (c *acpWorkerClient) flushPartialLine() {
	c.logMu.Lock()
	needsFlush := c.partialLine != ""
	c.logMu.Unlock()
	if needsFlush {
		c.appendOutput("\n")
	}
}

// appendOutput writes text to the logfile and updates LastOutput on the worker.
// Streaming text is accumulated in partialLine until a newline arrives, so the
// display always shows full lines rather than individual streaming fragments.
func (c *acpWorkerClient) appendOutput(text string) {
	c.logMu.Lock()
	defer c.logMu.Unlock()

	if c.logFile != nil && text != "" {
		_, _ = fmt.Fprint(c.logFile, text)
	}

	// Prepend any in-progress partial line, then split on newlines.
	parts := strings.Split(c.partialLine+text, "\n")

	// All parts except the last are complete lines. Tool-update lines carry
	// only a call ID and a status, so they go to the logfile but not the
	// display, where they would push more useful lines off the screen.
	for _, line := range parts[:len(parts)-1] {
		if line == "" || strings.HasPrefix(line, toolUpdatePrefix) {
			continue
		}
		c.committedLines = append(c.committedLines, line)
		if len(c.committedLines) > OutputLines {
			c.committedLines = c.committedLines[len(c.committedLines)-OutputLines:]
		}
	}

	// The last part has no trailing newline yet; hold it for the next call.
	c.partialLine = parts[len(parts)-1]

	// Build the display slice: committed lines, plus the partial line if
	// non-empty (so the view shows live streaming progress).
	display := c.committedLines
	if c.partialLine != "" {
		display = append(append([]string{}, c.committedLines...), c.partialLine)
		if len(display) > OutputLines {
			display = display[len(display)-OutputLines:]
		}
	}
	c.w.SetLastOutput(display)
}

// SessionUpdate receives streaming output from the agent and writes it to the
// logfile. Both agent messages and thought chunks are captured. It also updates
// the worker's Activity label and LastActivityAt timestamp for the Workers view.
func (c *acpWorkerClient) SessionUpdate(_ context.Context, params acp.SessionNotification) error {
	u := params.Update
	c.w.SetLastActivityAt(time.Now())
	switch {
	case u.AgentMessageChunk != nil:
		c.w.SetActivity("responding")
		if u.AgentMessageChunk.Content.Text != nil {
			c.appendOutput(u.AgentMessageChunk.Content.Text.Text)
		}
	case u.AgentThoughtChunk != nil:
		c.w.SetActivity("thinking")
		if u.AgentThoughtChunk.Content.Text != nil {
			c.appendOutput("[thought] " + u.AgentThoughtChunk.Content.Text.Text)
		}
	case u.ToolCall != nil:
		title := u.ToolCall.Title
		if u.ToolCall.Status == acp.ToolCallStatusCompleted || u.ToolCall.Status == acp.ToolCallStatusFailed {
			c.w.SetActivity("")
		} else {
			c.w.SetActivity("tool: " + title)
		}
		c.flushPartialLine()
		c.appendOutput(fmt.Sprintf("[tool] %s (%s)\n", title, u.ToolCall.Status))
	case u.ToolCallUpdate != nil:
		if u.ToolCallUpdate.Status != nil {
			s := *u.ToolCallUpdate.Status
			if s == acp.ToolCallStatusCompleted || s == acp.ToolCallStatusFailed {
				c.w.SetActivity("")
			}
		}
		status := ""
		if u.ToolCallUpdate.Status != nil {
			status = string(*u.ToolCallUpdate.Status)
		}
		c.flushPartialLine()
		c.appendOutput(fmt.Sprintf("%s %s: %s\n", toolUpdatePrefix, u.ToolCallUpdate.ToolCallId, status))
	}
	return nil
}

// RequestPermission is called by the agent when it needs the user to approve
// an action. This method:
//  1. Sets the worker status to AwaitingResponse.
//  2. Marks the ticket as needs-attention.
//  3. Sends a MsgPermissionRequest to the main goroutine.
//  4. Blocks until the main goroutine sends back a MsgResponse.
//
// Parallel tool calls within a single agent turn can call this concurrently
// on the same worker. The permSem serializes them so the second call waits
// until the first has been answered: only one prompt is on screen at a time
// and only one goroutine is selecting on ToWorker for any given response.
func (c *acpWorkerClient) RequestPermission(ctx context.Context, params acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	cancelled := acp.RequestPermissionResponse{
		Outcome: acp.RequestPermissionOutcome{
			Cancelled: &acp.RequestPermissionOutcomeCancelled{},
		},
	}
	select {
	case c.w.permSem <- struct{}{}:
		defer func() { <-c.w.permSem }()
	case <-ctx.Done():
		return cancelled, nil
	}

	title := ""
	if params.ToolCall.Title != nil {
		title = *params.ToolCall.Title
	}

	// Unsafe mode approves everything up front: no rule matching, no external
	// checker, no user prompt.
	if config.Current != nil && config.Current.UnsafeModeForLunatics {
		c.appendOutput(fmt.Sprintf("\n=== AUTO-ALLOW (unsafe mode) ===\n%s\n\n", title))
		if resp, ok := selectAllowAlways(params.Options); ok {
			return resp, nil
		}
	}

	// Short-circuit when the tool call matches a project allow rule. The
	// underlying CLI is meant to honor the allowlist before calling
	// canUseTool, but the claude-code-acp wrapper bounces everything through
	// requestPermission anyway, so we re-check rules here.
	if c.allow.matches(params.ToolCall) {
		c.appendOutput(fmt.Sprintf("\n=== AUTO-ALLOW (rule match) ===\n%s\n\n", title))
		for _, o := range params.Options {
			if o.Kind == acp.PermissionOptionKindAllowOnce {
				return acp.RequestPermissionResponse{
					Outcome: acp.NewRequestPermissionOutcomeSelected(o.OptionId),
				}, nil
			}
		}
		if len(params.Options) > 0 {
			return acp.RequestPermissionResponse{
				Outcome: acp.NewRequestPermissionOutcomeSelected(params.Options[0].OptionId),
			}, nil
		}
	}

	// Consult the external permissions checker before bothering the user. The
	// tool-call title is the semantic operation string the checker classifies.
	// When it approves, auto-allow with the broadest grant available so the
	// agent doesn't re-prompt for equivalent calls. On denial, a missing
	// binary, or any error, fall through to the interactive prompt below.
	if approved, reason := checkPermission(ctx, c.worktree, c.identifier, title); approved {
		c.appendOutput(fmt.Sprintf("\n=== AUTO-ALLOW (permissions-checker) ===\n%s\n\n", title))
		if resp, ok := selectAllowAlways(params.Options); ok {
			return resp, nil
		}
	} else if reason != "" {
		c.appendOutput(fmt.Sprintf("\n=== permissions-checker denied, prompting user ===\n%s\n%s\n\n", title, reason))
	}

	// Build structured options for the TUI and a text summary for the logfile.
	opts := make([]PermissionOption, len(params.Options))
	optionNames := make([]string, len(params.Options))
	for i, o := range params.Options {
		opts[i] = PermissionOption{Name: o.Name, Kind: string(o.Kind), OptionID: string(o.OptionId)}
		optionNames[i] = fmt.Sprintf("%s (%s)", o.Name, o.Kind)
	}
	payload := title
	if len(optionNames) > 0 {
		payload += "\nOptions: " + strings.Join(optionNames, ", ")
	}

	// Store structured options so the TUI can display a numbered chooser.
	c.w.SetPendingPermission(&PendingPermissionRequest{Title: title, Options: opts})

	c.w.Status = StatusAwaitingResponse
	_ = c.database.SetStatus(c.identifier, c.phase, models.StatusNeedsAttention)
	c.logCh <- NewLogMessage(c.w.Number, fmt.Sprintf("permission request for %s: %s", c.identifier, title))
	c.appendOutput(fmt.Sprintf("\n=== PERMISSION REQUEST ===\n%s\n", payload))
	c.w.notify(c.identifier+" needs attention", c.identifier)

	select {
	case <-ctx.Done():
		c.w.SetPendingPermission(nil)
		c.w.Status = StatusBusy
		_ = c.database.SetStatus(c.identifier, c.phase, c.activeStatus)
		return cancelled, nil

	case msg := <-c.w.ToWorker:
		c.w.SetPendingPermission(nil)
		c.w.Status = StatusBusy
		_ = c.database.SetStatus(c.identifier, c.phase, c.activeStatus)
		c.logCh <- NewLogMessage(c.w.Number, fmt.Sprintf("permission response for %s: %s", c.identifier, msg.Payload))
		c.appendOutput("\n=== USER RESPONSE ===\n")
		for _, line := range strings.Split(msg.Payload, "\n") {
			c.appendOutput(">>> " + line + "\n")
		}
		c.appendOutput("\n")

		for _, o := range params.Options {
			if strings.EqualFold(msg.Payload, string(o.Kind)) ||
				strings.EqualFold(msg.Payload, o.Name) {
				return acp.RequestPermissionResponse{
					Outcome: acp.NewRequestPermissionOutcomeSelected(o.OptionId),
				}, nil
			}
		}
		for _, o := range params.Options {
			if o.Kind == acp.PermissionOptionKindAllowOnce {
				return acp.RequestPermissionResponse{
					Outcome: acp.NewRequestPermissionOutcomeSelected(o.OptionId),
				}, nil
			}
		}
		if len(params.Options) > 0 {
			return acp.RequestPermissionResponse{
				Outcome: acp.NewRequestPermissionOutcomeSelected(params.Options[0].OptionId),
			}, nil
		}
		return cancelled, nil
	}
}

// ReadTextFile serves file read requests from the agent by reading from disk.
func (c *acpWorkerClient) ReadTextFile(_ context.Context, params acp.ReadTextFileRequest) (acp.ReadTextFileResponse, error) {
	b, err := os.ReadFile(params.Path)
	if err != nil {
		return acp.ReadTextFileResponse{}, fmt.Errorf("read %s: %w", params.Path, err)
	}
	return acp.ReadTextFileResponse{Content: string(b)}, nil
}

// WriteTextFile serves file write requests from the agent by writing to disk.
func (c *acpWorkerClient) WriteTextFile(_ context.Context, params acp.WriteTextFileRequest) (acp.WriteTextFileResponse, error) {
	if err := os.MkdirAll(strings.TrimSuffix(params.Path, "/"+lastSegment(params.Path)), 0o755); err != nil {
		return acp.WriteTextFileResponse{}, fmt.Errorf("mkdir for %s: %w", params.Path, err)
	}
	if err := os.WriteFile(params.Path, []byte(params.Content), 0o644); err != nil {
		return acp.WriteTextFileResponse{}, fmt.Errorf("write %s: %w", params.Path, err)
	}
	return acp.WriteTextFileResponse{}, nil
}

// Terminal methods are no-ops; we do not support terminal features.
func (c *acpWorkerClient) CreateTerminal(_ context.Context, params acp.CreateTerminalRequest) (acp.CreateTerminalResponse, error) {
	return acp.CreateTerminalResponse{TerminalId: "term-unsupported"}, nil
}

func (c *acpWorkerClient) KillTerminal(_ context.Context, _ acp.KillTerminalRequest) (acp.KillTerminalResponse, error) {
	return acp.KillTerminalResponse{}, nil
}

func (c *acpWorkerClient) TerminalOutput(_ context.Context, _ acp.TerminalOutputRequest) (acp.TerminalOutputResponse, error) {
	return acp.TerminalOutputResponse{Output: "", Truncated: false}, nil
}

func (c *acpWorkerClient) ReleaseTerminal(_ context.Context, _ acp.ReleaseTerminalRequest) (acp.ReleaseTerminalResponse, error) {
	return acp.ReleaseTerminalResponse{}, nil
}

func (c *acpWorkerClient) WaitForTerminalExit(_ context.Context, _ acp.WaitForTerminalExitRequest) (acp.WaitForTerminalExitResponse, error) {
	return acp.WaitForTerminalExitResponse{}, nil
}

// Ensure acpWorkerClient satisfies the acp.Client interface at compile time.
var _ acp.Client = (*acpWorkerClient)(nil)

// promptResult bundles the ACP prompt response with its error so both can be
// sent over a single channel.
type promptResult struct {
	resp acp.PromptResponse
	err  error
}

// awaitPromptCompletion waits for either the ACP prompt to complete or the
// subprocess to exit. If the subprocess exits before the prompt completes, it
// returns an error — even if the exit status is zero — because the ACP
// protocol requires a prompt response before the session ends. When both
// channels are ready simultaneously, the prompt result is preferred.
func awaitPromptCompletion(promptCh <-chan promptResult, waitCh <-chan error) (acp.StopReason, error, bool) {
	select {
	case result := <-promptCh:
		if result.err != nil {
			return "", fmt.Errorf("ACP prompt: %w", result.err), false
		}
		return result.resp.StopReason, nil, false
	case procErr := <-waitCh:
		// The process exited first. Check whether the prompt also
		// completed (the two channels may have raced).
		select {
		case result := <-promptCh:
			if result.err != nil {
				return "", fmt.Errorf("ACP prompt: %w", result.err), true
			}
			return result.resp.StopReason, nil, true
		default:
		}
		// Subprocess died before the prompt completed.
		if procErr != nil {
			return "", fmt.Errorf("ACP subprocess exited before prompt completed: %w", procErr), true
		}
		return "", fmt.Errorf("ACP subprocess exited before prompt completed"), true
	}
}

// runACP launches Claude Code as an ACP subprocess in the ticket's worktree
// directory, sends the prompt, and streams all output to the logfile.
// It returns after the prompt completes or the context is cancelled.
func runACP(
	ctx context.Context,
	w *Worker,
	database dbInterface,
	logCh chan<- LogMessage,
	params WorkParams,
) error {
	logFile, err := os.Create(params.LogfilePath)
	if err != nil {
		return fmt.Errorf("create logfile %s: %w", params.LogfilePath, err)
	}
	defer logFile.Close()

	acpArgs := []string{"-y", "@zed-industries/claude-code-acp@latest"}
	model := ""
	if config.Current != nil {
		model = config.Current.ModelForWork(string(params.Status), string(params.Phase))
		if config.Current.Effort != "" {
			acpArgs = append(acpArgs, "--effort", config.Current.Effort)
		}
	}
	cmd := exec.CommandContext(ctx, "npx", acpArgs...)
	cmd.Dir = params.WorktreePath
	cmd.Stderr = newPrefixWriter(logFile, "[stderr] ")
	childEnv, envWarnings := buildChildEnv(ctx, params.WorktreePath)
	cmd.Env = childEnv
	for _, warning := range envWarnings {
		_, _ = fmt.Fprintf(logFile, "[warn] %s\n", warning)
	}
	// Start in its own session, which does two things. First, it gives the
	// child its own process group so we can kill the entire tree (npx + its
	// child node process): without that, Kill() only hits npx, and the
	// orphaned child holds pipes open, blocking cmd.Wait(). Second, it leaves
	// the child with no controlling terminal, so nothing the agent runs can
	// open /dev/tty and write to our screen. Redirecting the child's stdio is
	// not enough on its own: /dev/tty reaches the controlling terminal whatever
	// the file descriptors point at, and an agent command that draws a spinner
	// or a progress bar that way leaves the cursor switched on over the UI.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("stdout pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start Claude Code: %w", err)
	}
	defer func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		}
	}()

	// Prevent the system from sleeping while the agent is running.
	// caffeinate -i (idle sleep) -w (watch PID) exits automatically
	// when the watched process exits, so no cleanup is needed.
	caffeinate := exec.Command("caffeinate", "-i", "-w", strconv.Itoa(cmd.Process.Pid))
	if err := caffeinate.Start(); err != nil {
		_, _ = fmt.Fprintf(logFile, "[warn] caffeinate: %v\n", err)
	}

	client := &acpWorkerClient{
		w:            w,
		logFile:      logFile,
		database:     database,
		identifier:   params.Identifier,
		phase:        params.Phase,
		activeStatus: params.Status,
		worktree:     params.WorktreePath,
		allow:        loadAllowList(params.WorktreePath),
		logCh:        logCh,
	}

	side := newACPSideChannel(stdin, stdout)
	conn := acp.NewClientSideConnection(client, side.Writer(), side.Reader())

	_, err = conn.Initialize(ctx, acp.InitializeRequest{
		ProtocolVersion: acp.ProtocolVersionNumber,
		ClientCapabilities: acp.ClientCapabilities{
			Fs: acp.FileSystemCapabilities{ReadTextFile: true, WriteTextFile: true},
		},
	})
	if err != nil {
		return fmt.Errorf("ACP initialize: %w", err)
	}

	sessResp, err := conn.NewSession(ctx, acp.NewSessionRequest{
		Cwd:        params.WorktreePath,
		McpServers: []acp.McpServer{},
	})
	if err != nil {
		return fmt.Errorf("ACP new session: %w", err)
	}

	// Put the session into "auto" mode so Claude grants routine permissions
	// without round-tripping through requestPermission. Undocumented in the
	// ACP spec and SDKs as of 2026-04, but accepted by the claude-code-acp
	// wrapper and honored by Claude itself.
	if _, err := conn.SetSessionMode(ctx, acp.SetSessionModeRequest{
		SessionId: sessResp.SessionId,
		ModeId:    "auto",
	}); err != nil {
		_, _ = fmt.Fprintf(logFile, "[warn] set session mode to auto: %v\n", err)
	}

	if model != "" {
		if err := setSessionModel(ctx, side, string(sessResp.SessionId), model); err != nil {
			w.warnModel(logFile, params.Identifier, fmt.Sprintf("could not set model %s: %v", model, err))
		} else {
			_, _ = fmt.Fprintf(logFile, "=== MODEL ===\n%s\n\n", model)
		}
	}

	_, _ = fmt.Fprintf(logFile, "=== SESSION ===\n%s\n\n=== PROMPT ===\n%s\n\n=== OUTPUT ===\n",
		sessResp.SessionId, params.Prompt)

	// Run the prompt and subprocess wait in separate goroutines so we
	// don't deadlock if the subprocess exits without sending a prompt
	// response or if conn.Prompt blocks after the subprocess finishes.
	promptCh := make(chan promptResult, 1)
	go func() {
		resp, err := conn.Prompt(ctx, acp.PromptRequest{
			SessionId: sessResp.SessionId,
			Prompt:    []acp.ContentBlock{acp.TextBlock(params.Prompt)},
		})
		promptCh <- promptResult{resp, err}
	}()

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	stopReason, resultErr, procExited := awaitPromptCompletion(promptCh, waitCh)
	resultErr = annotateAuthError(resultErr)

	// Always close the log with a terminal marker so a reader can tell a
	// clean end-of-turn apart from a subprocess crash, context cancellation,
	// or truncated stream — without cross-referencing the in-memory log
	// channel or the worker DB.
	client.flushPartialLine()
	if model != "" {
		w.checkModelsUsed(logFile, params.Identifier, model,
			sessionTranscriptPath(childEnv, params.WorktreePath, string(sessResp.SessionId)))
	}
	switch {
	case resultErr != nil:
		client.appendOutput(fmt.Sprintf("\n=== ERROR: %v ===\n", resultErr))
	case stopReason != "":
		client.appendOutput(fmt.Sprintf("\n=== STOP REASON: %s ===\n", stopReason))
	default:
		client.appendOutput("\n=== STOP REASON: (none) ===\n")
	}

	// Tear down the subprocess and its children.
	_ = stdin.Close()
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
	_ = stdout.Close()
	if !procExited {
		<-waitCh
	}

	return resultErr
}

// prefixWriter prepends a prefix string to every line written to the
// underlying writer.
type prefixWriter struct {
	w      *os.File
	prefix string
	buf    *bufio.Writer
}

func newPrefixWriter(f *os.File, prefix string) *prefixWriter {
	return &prefixWriter{w: f, prefix: prefix, buf: bufio.NewWriter(f)}
}

func (pw *prefixWriter) Write(p []byte) (int, error) {
	scanner := bufio.NewScanner(strings.NewReader(string(p)))
	for scanner.Scan() {
		_, _ = fmt.Fprintf(pw.buf, "%s%s\n", pw.prefix, scanner.Text())
	}
	_ = pw.buf.Flush()
	return len(p), nil
}

// lastSegment returns the last path segment of path.
func lastSegment(path string) string {
	idx := strings.LastIndex(path, "/")
	if idx < 0 {
		return path
	}
	return path[idx+1:]
}

// checkModelsUsed reads the session transcript at transcriptPath, records the
// models that served the main agent in logFile, and warns if any of them is
// not the requested model.
func (w *Worker) checkModelsUsed(logFile io.Writer, identifier, requested, transcriptPath string) {
	used, err := modelsUsed(transcriptPath)
	if err != nil {
		w.warnModel(logFile, identifier, fmt.Sprintf("could not check which model ran (%s): %v", transcriptPath, err))
		return
	}
	if len(used) == 0 {
		return
	}
	_, _ = fmt.Fprintf(logFile, "\n=== MODELS USED ===\n%s\n", strings.Join(used, ", "))
	if wrong := unexpectedModels(requested, used); len(wrong) > 0 {
		w.warnModel(logFile, identifier, fmt.Sprintf("requested model %s, but %s ran", requested, strings.Join(wrong, ", ")))
	}
}

// warnModel records a model problem in logFile, in the worker log, and as a
// notification, so that a run on the wrong model does not go unseen.
func (w *Worker) warnModel(logFile io.Writer, identifier, problem string) {
	_, _ = fmt.Fprintf(logFile, "[warn] %s\n", problem)
	w.logCh <- NewLogMessage(w.Number, fmt.Sprintf("model problem on %s: %s", identifier, problem))
	w.notify("Model problem on "+identifier, identifier)
}
