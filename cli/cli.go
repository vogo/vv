package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/lipgloss"
	largemodel "github.com/vogo/largemodel/model"
	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/agent"
	"github.com/vogo/vage/checkpoint"
	"github.com/vogo/vage/memory"
	"github.com/vogo/vage/session"
	"github.com/vogo/vv/compaction"
	"github.com/vogo/vv/configs"
	"github.com/vogo/vv/sessionlogs"
	"github.com/vogo/vv/skillevolve"
	"github.com/vogo/vv/traces/budgets"
	"github.com/vogo/vv/traces/costtraces"
)

// App holds the CLI TUI application state.
type App struct {
	managed         *compaction.Coordinator
	orchestrator    agent.StreamAgent // replaces routeFn + routes
	cfg             *configs.Config
	sessionID       string
	history         []schema.Message
	messages        []DisplayMessage
	program         *tea.Program
	persistentMem   memory.Memory // for /memory commands
	interactor      *CLIInteractor
	compactor       *memory.ConversationCompactor
	estimatedTokens int // running total of estimated tokens in history
	contextCfg      configs.ContextConfig
	costTracker     *costtraces.Tracker
	sessionBudget   *budgets.Tracker      // nil if session budget disabled
	dailyBudget     *budgets.Tracker      // nil if daily budget disabled
	permissionState *PermissionState      // shared state for /permission command
	confirmCh       chan PermissionAction // channel for confirmation dialog results

	// Session subsystem wiring; nil when --session subsystem is disabled.
	sessionStore       session.SessionStore
	requestedSessionID string // user-supplied --session id; "" = mint new
	transcripts        *sessionlogs.Store
	skillEvolve        *skillevolve.Engine

	// Set by Run() once a session id is bound, recording how the resume was
	// resolved so the welcome banner can describe it.
	sessionResumeMode SessionResumeMode
	sessionMeta       *session.Session // populated only for SessionResumeExisting

	// restoredMessages counts what a resume pulled back into history; -1
	// means no restore was attempted. Drives the welcome banner.
	restoredMessages int
}

// WithPermissionState sets the shared permission state on the App.
func WithPermissionState(state *PermissionState) func(*App) {
	return func(a *App) {
		a.permissionState = state
	}
}

// WithBudgetTrackers supplies session- and daily-level budget trackers shared
// with setup.Init. Either may be nil to leave that layer unmonitored.
func WithBudgetTrackers(session, daily *budgets.Tracker) func(*App) {
	return func(a *App) {
		a.sessionBudget = session
		a.dailyBudget = daily
	}
}

// WithSessionResume binds a SessionStore and the requested session id (from
// --session). When store is non-nil, App.Run resolves the id via
// PrepareSessionID instead of minting a fresh random one. requestedID = ""
// means "mint new"; a non-empty value triggers resume / id-binding.
func WithSessionResume(store session.SessionStore, requestedID string) func(*App) {
	return func(a *App) {
		a.sessionStore = store
		a.requestedSessionID = requestedID
	}
}

// WithTranscriptStore supplies the session transcript backend so resuming
// an existing id restores the conversation itself, not just the id.
//
// Optional: when absent (or nil) the App keeps the previous id-only
// behaviour and says so in the banner.
func WithTranscriptStore(store *sessionlogs.Store) func(*App) {
	return func(a *App) {
		a.transcripts = store
	}
}

// WithSkillEvolve supplies the opt-in skill-evolution engine. nil prints
// "Skill evolution is not configured." for /skill-* commands and still
// intercepts the slash (CLI-R8).
func WithSkillEvolve(eng *skillevolve.Engine) func(*App) {
	return func(a *App) {
		a.skillEvolve = eng
	}
}

// New creates a new CLI App.
func New(
	orchestrator agent.StreamAgent,
	cfg *configs.Config,
	persistentMem memory.Memory,
	interactor *CLIInteractor,
	compactor *memory.ConversationCompactor,
	opts ...func(*App),
) *App {
	pricing := costtraces.LookupPricing(cfg.LLM.Model, configs.ConvertPricing(cfg.ModelPricing))

	a := &App{
		orchestrator:  orchestrator,
		cfg:           cfg,
		persistentMem: persistentMem,
		interactor:    interactor,
		compactor:     compactor,
		contextCfg:    cfg.Context,
		costTracker:   costtraces.New(cfg.LLM.Model, pricing),
		confirmCh:     make(chan PermissionAction, 1),

		restoredMessages: -1,
	}

	if provider, ok := orchestrator.(interface {
		GoalCompactor() *compaction.Coordinator
	}); ok {
		a.managed = provider.GoalCompactor()
	}
	for _, opt := range opts {
		opt(a)
	}

	return a
}

// Run starts the bubbletea program and blocks until exit.
func (a *App) Run(ctx context.Context) error {
	// Resolve the session id. When a SessionStore is bound, --session value
	// is consulted: an existing id loads metadata for the resume banner; a
	// missing id is bound as-is and SessionHook auto-creates on first event.
	// Without a store, the legacy random per-process id is preserved so that
	// trace logs and ad-hoc tooling still see a stable session label.
	if a.sessionStore != nil {
		id, mode, prev, err := PrepareSessionID(ctx, a.sessionStore, a.requestedSessionID)
		if err != nil {
			return err
		}
		a.sessionID = id
		a.sessionResumeMode = mode
		a.sessionMeta = prev

		// Touch metadata so list views show fresh activity. New sessions are
		// created here too, ensuring a meta.json exists even if no event ever
		// fires (e.g. user exits before sending a message).
		if terr := TouchSession(ctx, a.sessionStore, id, ""); terr != nil {
			slog.Warn("vv: touch session failed", "session_id", id, "error", terr)
		}

		if mode == SessionResumeExisting {
			a.restoreHistory(ctx)
		}
	} else {
		b := make([]byte, 8)
		_, _ = rand.Read(b)
		a.sessionID = hex.EncodeToString(b)
	}

	// Redirect slog to a file to avoid corrupting TUI.
	logFile, err := os.OpenFile(
		filepath.Join(configs.DefaultDir(), "vv.log"),
		os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600,
	)
	if err != nil {
		slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	} else {
		defer func() { _ = logFile.Close() }()
		slog.SetDefault(slog.New(slog.NewTextHandler(logFile, nil)))
	}

	// Probe the terminal background while stdin is still ours; afterwards
	// bubbletea owns it and any OSC reply would land in the input textarea.
	initMarkdownStyle()

	m := newModel(a, ctx)

	// Inline mode: no WithAltScreen so output stays in terminal scrollback.
	p := tea.NewProgram(m)
	a.program = p

	// Wire up the permission executor now that a.program is set.
	// The confirmFn closure references a.program.Send, so this must come
	// after the program is assigned.
	a.wireConfirmFn()

	// Wire the CLIInteractor's program reference for ask_user support.
	if a.interactor != nil {
		a.interactor.SetProgram(p)
	}

	_, err = p.Run()

	return err
}

// wireConfirmFn wires the permission executor's confirmFn to the TUI
// confirmation dialog via the program reference.
func (a *App) wireConfirmFn() {
	if a.permissionState == nil {
		return
	}

	confirmCh := a.confirmCh

	a.permissionState.SetConfirmFn(func(ctx context.Context, toolName, args string) (PermissionAction, error) {
		msg := confirmRequestMsg{toolName: toolName, arguments: args}
		msg.singleApproval, _ = ctx.Value(singleApprovalKey{}).(bool)
		if cls, ok := BashClassificationFromContext(ctx); ok {
			msg.tier = cls.Tier.String()
			msg.rule = cls.Rule
			msg.reason = cls.Reason
		}

		a.program.Send(msg)

		select {
		case action := <-confirmCh:
			return action, nil
		case <-ctx.Done():
			return PermissionDeny, ctx.Err()
		}
	})
}

// model is the bubbletea model for the CLI TUI.
type model struct {
	app *App
	ctx context.Context
	// UI components
	textarea textarea.Model
	spinner  spinner.Model
	width    int
	height   int

	// State
	status sessionStatus
	output strings.Builder

	// Live markdown streaming. output holds the raw text not yet committed
	// to scrollback; stream caches its rendered form for the live region.
	// outputCommitted keeps whatever overflow already printed, so the
	// DisplayMessage history can still record one entry per whole message.
	stream          streamRenderer
	outputCommitted strings.Builder
	agentPrefixDone bool

	// Nesting depth for indentation. 0 = top-level agent,
	// 1 = inside a sub-agent, etc.
	nestingDepth int

	// Sub-agent metrics tracking.
	toolCallCount int // tool calls in current sub-agent

	// Task-level stats accumulation.
	taskStart             time.Time
	totalPromptTokens     int
	totalCompletionTokens int
	totalToolCalls        int

	// lastStopReason holds the stop reason of the top-level agent for the
	// current turn. Anything other than "complete" means the turn was cut
	// short (iteration ceiling, token budget), which the completion line must
	// say out loud — rendering "task complete" over a truncated run is how a
	// failed turn gets mistaken for a successful one.
	lastStopReason schema.StopReason

	// Sub-agent level stats accumulation (for DAG path where SubAgentEndData
	// may lack token stats).
	subAgentPromptTokens     int
	subAgentCompletionTokens int
	subAgentCacheReadTokens  int

	// Confirmation
	confirmForm *huh.Form
	pendingTC   *schema.ToolCallStartData

	// Ask user
	askUserCh       chan string
	askUserForm     *huh.Form
	askUserQuestion string

	// Track whether we have a running cancel function for current processing.
	runCancel context.CancelFunc

	// emergencyCompacted prevents infinite retry loops on context overflow.
	emergencyCompacted bool
}

// newModel creates a new bubbletea model.
func newModel(app *App, ctx context.Context) *model {
	ta := textarea.New()
	ta.Placeholder = "Type your message... (Enter to send, /exit to quit)"
	ta.Focus()
	ta.SetHeight(3)
	ta.ShowLineNumbers = false
	ta.KeyMap.InsertNewline.SetEnabled(false)

	sp := spinner.New()
	sp.Spinner = spinner.Dot
	sp.Style = lipgloss.NewStyle().Foreground(lipgloss.Color("12"))

	m := &model{
		app:      app,
		ctx:      ctx,
		textarea: ta,
		spinner:  sp,
		status:   statusIdle,
	}

	return m
}

// toolDepth returns the indent depth for tool call output.
func (m *model) toolDepth() int {
	return toolRenderDepth(m.nestingDepth)
}

// streamWidth is the wrap width for agent text at the current nesting depth.
func (m *model) streamWidth() int {
	return m.width - 4 - (m.nestingDepth * indentUnit)
}

// maxLiveLines is how many rendered lines the live region may occupy before
// overflow has to be committed to scrollback. The reserved rows cover the
// status line, the status bar, the three-row textarea and some slack —
// in inline mode a View taller than the terminal tears the display.
func (m *model) maxLiveLines() int {
	if avail := m.height - 8; avail > 4 {
		return avail
	}

	return 4
}

// syncStream feeds accumulated text into the live renderer, committing a
// leading chunk to scrollback first when the live region has outgrown the
// screen. Returns a command for the committed chunk, or nil.
func (m *model) syncStream() tea.Cmd {
	var cmd tea.Cmd

	if line := m.commitStreamOverflow(); line != "" {
		cmd = tea.Println(line)
	}

	m.stream.set(m.output.String(), m.streamWidth())
	m.stream.refresh(time.Now(), renderAgentMessage)

	return cmd
}

// commitStreamOverflow moves a completed leading block out of the live
// region and into scrollback. It returns the rendered chunk to print, or
// "" when the live region still fits or no safe boundary exists yet.
func (m *model) commitStreamOverflow() string {
	// The previous render is the honest measure of live height: raw line
	// count ignores word wrapping and would let long lines overflow unseen.
	if strings.Count(m.stream.rendered, "\n") < m.maxLiveLines() {
		return ""
	}

	commit, rest := splitAtSafeBoundary(m.output.String())
	if commit == "" {
		return ""
	}

	m.outputCommitted.WriteString(commit)
	m.outputCommitted.WriteString("\n\n")
	m.output.Reset()
	m.output.WriteString(rest)
	m.stream.reset()

	return m.decorateAgentBlock(renderAgentMessage(commit, m.streamWidth()))
}

// decorateAgentBlock applies the "Agent: " prefix and nesting indent. The
// prefix is emitted once per message — repeating it on every committed
// chunk would read as several separate replies.
func (m *model) decorateAgentBlock(rendered string) string {
	line := rendered
	if !m.agentPrefixDone {
		line = agentStyle.Render("Agent: ") + rendered
		m.agentPrefixDone = true
	}

	return indentBlock(line, m.nestingDepth)
}

// resetStream clears all per-message streaming state.
func (m *model) resetStream() {
	m.stream.reset()
	m.outputCommitted.Reset()
	m.agentPrefixDone = false
}

// escapeSeqRe matches ANSI escape sequences and OSC responses that terminals
// may inject as input (e.g. ]11;rgb:1818/1818/1818\, CSI mouse sequences).
//
// The bare `11;rgb:...` alternative exists because bubbletea's key parser
// swallows the leading ESC and `]` of an unconsumed OSC 11 reply, leaving
// only the printable tail behind in the textarea.
// Alternation is leftmost-first, so the OSC branches must precede the
// generic ESC branch: `\x1b[^a-zA-Z]*[a-zA-Z]` would otherwise stop at the
// `r` of `rgb:` and leave `gb:158e/...` behind.
var escapeSeqRe = regexp.MustCompile(
	`\x1b\][^\x07\x1b\\]*(?:\x07|\x1b\\)` +
		`|\]?[0-9]+;rgb:[0-9a-fA-F/]*(?:\x1b)?\\?` +
		`|\][0-9]+;[^\x07\\\n]*\\?` +
		`|\x1b[^a-zA-Z]*[a-zA-Z]` +
		`|<[0-9;]+[mMhHlL]`,
)

// sanitizeInput strips terminal escape sequences from text.
func sanitizeInput(s string) string {
	return escapeSeqRe.ReplaceAllString(s, "")
}

// isExitCommand checks if the input is an exit command.
func isExitCommand(input string) bool {
	trimmed := strings.TrimSpace(input)
	return trimmed == "/exit" || trimmed == "/quit"
}

func (m *model) Init() tea.Cmd {
	header := m.headerView()
	welcome := fmt.Sprintf("Working directory: %s\nType a message to begin.",
		m.app.cfg.Tools.BashWorkingDir)

	if banner := m.app.sessionBanner(); banner != "" {
		welcome = banner + "\n" + welcome
	}

	return tea.Batch(
		textarea.Blink,
		m.spinner.Tick,
		tea.Println(header+"\n"+welcome),
	)
}

// restoreHistory replays a resumed session's conversation back into
// App.history from the transcript store.
//
// This is what the event stream could never do: schema.Event.Data is an
// interface whose markers are unexported, so events.jsonl decodes back
// with nil payloads. messages.jsonl stores concrete schema.Message
// values, so a resume can pick up where the conversation left off.
//
// Every failure is non-fatal — a session that cannot be replayed still
// opens, it just starts empty, and the banner says so.
func (a *App) restoreHistory(ctx context.Context) {
	if a.transcripts == nil {
		return
	}

	msgs, err := a.transcripts.Messages(ctx, a.sessionID, a.cfg.Session.EffectiveResumeMaxMessages())
	if err != nil {
		if !errors.Is(err, checkpoint.ErrCheckpointNotFound) {
			slog.Warn("vv: restore session history failed", "session_id", a.sessionID, "error", err)
		}

		a.restoredMessages = 0

		return
	}

	a.history = msgs
	a.restoredMessages = len(msgs)

	total := 0
	for _, m := range msgs {
		total += memory.DefaultTokenEstimator(m)
	}

	a.estimatedTokens = total
}

// sessionBanner returns a one-line description of how the session was bound,
// or "" when the session subsystem is disabled (legacy random id path).
func (a *App) sessionBanner() string {
	if a.sessionStore == nil {
		return ""
	}

	switch a.sessionResumeMode {
	case SessionResumeExisting:
		count := -1
		if a.sessionMeta != nil {
			if events, err := a.sessionStore.ListEvents(context.Background(), a.sessionID); err == nil {
				count = len(events)
			}
		}

		restored := "history not restored"
		if a.restoredMessages >= 0 {
			restored = fmt.Sprintf("restored %d messages", a.restoredMessages)
		}

		return fmt.Sprintf("Resuming session %s (events=%s, %s).",
			a.sessionID, formatCount(count), restored)
	case SessionResumeNotFound:
		return fmt.Sprintf("Starting session %s (id supplied, no prior data).", a.sessionID)
	default:
		return fmt.Sprintf("New session %s.", a.sessionID)
	}
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	switch msg := msg.(type) {
	case tea.KeyMsg:
		switch msg.Type {
		case tea.KeyCtrlC:
			return m.handleCtrlC()
		case tea.KeyEnter:
			if m.status == statusIdle {
				return m.handleSubmit()
			}
		}

	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.textarea.SetWidth(msg.Width)

		// Re-wrap the live region at the new width. Text already in
		// scrollback cannot be reflowed — that is inherent to inline mode.
		m.stream.set(m.output.String(), m.streamWidth())
		m.stream.refresh(time.Now(), renderAgentMessage)

		return m, nil

	case streamEventMsg:
		return m.handleStreamEvent(msg)

	case streamDoneMsg:
		return m.handleStreamDone(msg)

	case compactionDoneMsg:
		// Apply state changes from async compaction (sent from invokeAgent goroutine).
		if msg.compressed != nil {
			m.app.history = msg.compressed
			m.app.estimatedTokens = msg.newTokens
		}
		return m, m.printSystem(
			fmt.Sprintf("[context compressed: summarized %d messages to stay within model limits]", msg.summarizedCount),
		)

	case manualCompactResultMsg:
		m.app.history = msg.compressed
		m.app.estimatedTokens = msg.newTokens
		return m, m.printSystem(
			fmt.Sprintf("[context compressed: summarized %d messages]", msg.summarizedCount),
		)

	case emergencyCompactResultMsg:
		return m.handleEmergencyCompactResult(msg)

	case confirmRequestMsg:
		return m.handleConfirmRequest(msg)

	case askUserRequestMsg:
		return m.handleAskUserRequest(msg)

	case spinner.TickMsg:
		if m.status == statusProcessing {
			var cmd tea.Cmd
			m.spinner, cmd = m.spinner.Update(msg)
			cmds = append(cmds, cmd)

			// Pick up any render the throttle skipped between deltas, so
			// the live region never sits on stale text.
			m.stream.refresh(time.Now(), renderAgentMessage)
		}
	}

	// Handle confirm form updates.
	if m.status == statusConfirming && m.confirmForm != nil {
		form, cmd := m.confirmForm.Update(msg)
		if f, ok := form.(*huh.Form); ok {
			m.confirmForm = f
			if f.State == huh.StateCompleted {
				action := f.GetString("confirm")

				var pa PermissionAction

				switch action {
				case "allow_always":
					pa = PermissionAllowAlways
				case "deny":
					pa = PermissionDeny
				default:
					pa = PermissionAllow
				}

				m.app.confirmCh <- pa
				m.status = statusProcessing
				m.confirmForm = nil
				m.pendingTC = nil
			}
		}
		cmds = append(cmds, cmd)
		return m, tea.Batch(cmds...)
	}

	// Handle ask_user form updates.
	if m.status == statusAskingUser && m.askUserForm != nil {
		form, cmd := m.askUserForm.Update(msg)
		if f, ok := form.(*huh.Form); ok {
			m.askUserForm = f
			if f.State == huh.StateCompleted {
				response := f.GetString("response")
				m.askUserCh <- response
				m.status = statusProcessing
				m.askUserForm = nil
				m.askUserQuestion = ""
			}
		}
		cmds = append(cmds, cmd)
		return m, tea.Batch(cmds...)
	}

	// Always let the textarea process messages so it can absorb escape
	// sequences rather than leaving them in the input buffer.
	{
		var cmd tea.Cmd
		m.textarea, cmd = m.textarea.Update(msg)
		cmds = append(cmds, cmd)
	}
	// Strip terminal escape sequences that leak into the textarea
	// (e.g. OSC 11 background color responses from lipgloss/glamour).
	if v := m.textarea.Value(); v != "" {
		if cleaned := sanitizeInput(v); cleaned != v {
			m.textarea.SetValue(cleaned)
		}
	}

	return m, tea.Batch(cmds...)
}

func (m *model) headerView() string {
	dir := m.app.cfg.Tools.BashWorkingDir
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(dir, home) {
		dir = "~" + dir[len(home):]
	}

	headerStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("8")) // dim gray
	providerModel := fmt.Sprintf("vv · %s · %s · %s",
		m.app.cfg.LLM.Provider, m.app.cfg.LLM.Model, m.app.cfg.LLM.EndpointLabel())
	line1 := headerStyle.Render(providerModel)
	dirStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("12")).Bold(true)
	line2 := "  " + dirStyle.Render(dir)

	return line1 + "\n" + line2
}

func (m *model) View() string {
	var sb strings.Builder

	// Show current streaming output above input (live, not yet committed to
	// scrollback). The body is markdown-rendered from the full accumulated
	// text; View only reads the cache, Update drives the rendering.
	if m.output.Len() > 0 {
		body := tailLines(m.stream.view(), m.maxLiveLines())

		line := body
		if !m.agentPrefixDone {
			line = agentStyle.Render("Agent: ") + body
		}

		sb.WriteString(indentBlock(line, m.nestingDepth))
		sb.WriteString("\n")
	}

	// Status line.
	switch m.status {
	case statusProcessing:
		sb.WriteString(m.spinner.View())
		sb.WriteString(" Processing...")
		sb.WriteString("\n")
	case statusConfirming:
		if m.confirmForm != nil {
			sb.WriteString(m.confirmForm.View())
			sb.WriteString("\n")
		}
	case statusAskingUser:
		if m.askUserForm != nil {
			sb.WriteString(m.askUserForm.View())
			sb.WriteString("\n")
		}
	default:
		sb.WriteString("\n")
	}

	// Persistent status bar.
	sb.WriteString(m.statusBarView())
	sb.WriteString("\n")

	// Input area.
	sb.WriteString(m.textarea.View())

	return sb.String()
}

// handleCtrlC handles Ctrl+C based on current status.
func (m *model) handleCtrlC() (tea.Model, tea.Cmd) {
	switch m.status {
	case statusProcessing:
		if m.runCancel != nil {
			m.runCancel()
		}
		m.status = statusIdle
		m.textarea.Focus()
		return m, m.printSystem("Request cancelled.")
	case statusConfirming:
		// Reject the confirmation and cancel the run.
		select {
		case m.app.confirmCh <- PermissionDeny:
		default:
		}
		if m.runCancel != nil {
			m.runCancel()
		}
		m.status = statusIdle
		m.confirmForm = nil
		m.pendingTC = nil
		m.textarea.Focus()
		return m, m.printSystem("Confirmation cancelled.")
	case statusAskingUser:
		// Cancel the ask_user interaction.
		if m.runCancel != nil {
			m.runCancel()
		}
		m.status = statusIdle
		m.askUserForm = nil
		m.askUserQuestion = ""
		m.textarea.Focus()
		return m, m.printSystem("User question cancelled.")
	default:
		m.status = statusQuitting
		return m, tea.Quit
	}
}

// handleSubmit handles message submission.
func (m *model) handleSubmit() (tea.Model, tea.Cmd) {
	input := strings.TrimSpace(m.textarea.Value())
	if input == "" {
		return m, nil
	}

	if isExitCommand(input) {
		return m, tea.Quit
	}

	// Handle /memory commands before agent routing.
	if cmd := m.handleCommand(input); cmd != nil {
		m.textarea.Reset()
		return m, cmd
	}

	m.textarea.Reset()
	m.textarea.Blur()
	m.status = statusProcessing

	// Add user message to display and history.
	m.app.messages = append(m.app.messages, DisplayMessage{
		Role:      RoleUser,
		Content:   input,
		Timestamp: time.Now(),
	})
	userMsg := schema.NewUserMessage(m.app.orchestrator.Protocol(), input)
	if m.app.managed != nil {
		// The dispatcher reads the authoritative transcript after resolving the goal.
		m.app.history = nil
		m.app.estimatedTokens = 0
	}
	m.app.history = append(m.app.history, userMsg)

	// Update running token estimate.
	m.app.estimatedTokens += memory.DefaultTokenEstimator(userMsg)

	// Reset emergency compacted flag for new turn.
	m.emergencyCompacted = false

	// Reset output builder and task-level stats for this round.
	m.output.Reset()
	m.resetStream()
	m.taskStart = time.Now()
	m.totalPromptTokens = 0
	m.totalCompletionTokens = 0
	m.totalToolCalls = 0
	m.lastStopReason = ""

	// Create a cancellable context for this run.
	runCtx, cancel := context.WithCancel(m.ctx)
	m.runCancel = cancel

	// Print user message to scrollback, then start agent.
	return m, tea.Batch(
		tea.Println(renderUserMessage(input)),
		m.invokeAgent(runCtx, input),
	)
}

// invokeAgent creates a tea.Cmd that runs the agent asynchronously.
func (m *model) invokeAgent(ctx context.Context, _ string) tea.Cmd {
	// Snapshot fields needed by the goroutine under the single-threaded Update context.
	history := m.app.history
	estimatedTokens := m.app.estimatedTokens
	sessionID := m.app.sessionID

	return func() tea.Msg {
		// Check if auto-compact is needed before building the request.
		if m.app.managed != nil && len(history) > 0 {
			history = history[len(history)-1:]
			ctx = compaction.WithObserver(ctx, func(r compaction.Report) {
				if r.Result == "committed" && m.app.program != nil {
					m.app.program.Send(compactionDoneMsg{summarizedCount: r.Covered, newTokens: r.After})
				}
			})
		} else if m.app.compactor != nil {
			safetyMargin := 0.10 // reserve 10% for system prompts and agent overhead
			effectiveMax := float64(m.app.contextCfg.ModelMaxContextTokens) * (1.0 - safetyMargin)
			threshold := int(effectiveMax * m.app.contextCfg.EffectiveCompressionThreshold())

			if estimatedTokens >= threshold {
				compressed, newTokens, compacted, err := memory.CompactIfNeeded(
					ctx, m.app.compactor, history, threshold,
				)
				if err == nil && compacted {
					n := len(history) - len(compressed)
					history = compressed
					estimatedTokens = newTokens
					// Send notification to TUI (Update will apply state changes).
					m.app.program.Send(compactionDoneMsg{
						summarizedCount: n,
						compressed:      compressed,
						newTokens:       newTokens,
					})
				}
			}
		}

		// Build request with (possibly compressed) history.
		req := &schema.RunRequest{
			Messages:  history,
			SessionID: sessionID,
		}

		// Run stream via orchestrator.
		stream, err := m.app.orchestrator.RunStream(ctx, req)
		if err != nil {
			return streamDoneMsg{err: err}
		}

		// Consume stream in a goroutine, sending events to the TUI.
		go func() {
			defer func() { _ = stream.Close() }()

			for {
				event, recvErr := stream.Recv()
				if recvErr != nil {
					if errors.Is(recvErr, io.EOF) {
						m.app.program.Send(streamDoneMsg{})
					} else {
						m.app.program.Send(streamDoneMsg{err: recvErr})
					}

					return
				}

				m.app.program.Send(streamEventMsg{event: event})
			}
		}()

		return nil // The goroutine will send messages.
	}
}

// handleStreamEvent processes a streaming event from the agent.
func (m *model) handleStreamEvent(msg streamEventMsg) (tea.Model, tea.Cmd) {
	event := msg.event

	switch event.Type {
	case schema.EventAgentStart, schema.EventIterationStart:
		// Suppressed for cleaner UX.

	case schema.EventTextDelta:
		if data, ok := event.Data.(schema.TextDeltaData); ok {
			m.output.WriteString(data.Delta)

			return m, m.syncStream()
		}

	case schema.EventToolCallStart:
		if data, ok := event.Data.(schema.ToolCallStartData); ok {
			// Flush any accumulated LLM text before showing the tool call.
			flushLine := m.flushAgentOutputLine()

			m.toolCallCount++
			m.totalToolCalls++
			rendered := renderToolCallStart(data.ToolName, data.Arguments, m.toolDepth())
			m.app.messages = append(m.app.messages, DisplayMessage{
				Role:      RoleTool,
				Content:   rendered,
				Timestamp: time.Now(),
				Rendered:  true,
			})

			if flushLine != "" {
				return m, tea.Println(flushLine + "\n" + rendered)
			}

			return m, tea.Println(rendered)
		}

	case schema.EventToolCallEnd:
		// Suppressed — result event provides richer info.

	case schema.EventToolResult:
		if data, ok := event.Data.(schema.ToolResultData); ok {
			resultText := ""
			for _, part := range data.Result.Content {
				if part.Type == "text" {
					resultText = part.Text
					break
				}
			}
			rendered := renderToolCallResult(data.ToolName, resultText, m.toolDepth())
			if rendered != "" {
				m.app.messages = append(m.app.messages, DisplayMessage{
					Role:      RoleToolResult,
					Content:   rendered,
					Timestamp: time.Now(),
					Rendered:  true,
				})
				return m, tea.Println(rendered)
			}
		}

	case schema.EventTokenBudgetExhausted:
		if data, ok := event.Data.(schema.TokenBudgetExhaustedData); ok {
			return m, m.printSystem(fmt.Sprintf("Token budget exhausted (used %d/%d in %d iterations)", data.Used, data.Budget, data.Iterations))
		}

	case schema.EventTodoUpdate:
		if data, ok := event.Data.(schema.TodoUpdateData); ok {
			rendered := renderTodoList(data, m.toolDepth())
			m.app.messages = append(m.app.messages, DisplayMessage{
				Role:      RoleTool,
				Content:   rendered,
				Timestamp: time.Now(),
				Rendered:  true,
			})
			return m, tea.Println(rendered)
		}

	case schema.EventAgentEnd:
		// Record the top-level stop reason; nested agents report their own
		// completion through SubAgentEnd, so only depth 0 speaks for the turn.
		if data, ok := event.Data.(schema.AgentEndData); ok && m.nestingDepth == 0 {
			m.lastStopReason = data.StopReason
		}

		// Finalize any remaining text from the agent.
		return m, m.flushAgentOutput()

	case schema.EventError:
		if data, ok := event.Data.(schema.ErrorData); ok {
			return m, m.printError(data.Message)
		}

	case schema.EventPhaseStart:
		if data, ok := event.Data.(schema.PhaseStartData); ok {
			rendered := renderPhaseTransition(data.Phase, true, execStats{}, 0)
			m.app.messages = append(m.app.messages, DisplayMessage{
				Role:      RolePhase,
				Content:   rendered,
				Timestamp: time.Now(),
				Rendered:  true,
			})
			return m, tea.Println(rendered)
		}

	case schema.EventPhaseEnd:
		if data, ok := event.Data.(schema.PhaseEndData); ok {
			var lines []string

			// Render phase summary if available (e.g., plan overview).
			if data.Summary != "" {
				summary := renderPhaseSummary(data.Summary, 1)
				m.app.messages = append(m.app.messages, DisplayMessage{
					Role:      RolePhase,
					Content:   summary,
					Timestamp: time.Now(),
					Rendered:  true,
				})
				lines = append(lines, summary)
			}

			stats := execStats{
				ToolCalls:        data.ToolCalls,
				DurationMs:       data.Duration,
				PromptTokens:     data.PromptTokens,
				CompletionTokens: data.CompletionTokens,
				CacheReadTokens:  data.CacheReadTokens,
			}
			rendered := renderPhaseTransition(data.Phase, false, stats, 1)
			m.app.messages = append(m.app.messages, DisplayMessage{
				Role:      RolePhase,
				Content:   rendered,
				Timestamp: time.Now(),
				Rendered:  true,
			})
			lines = append(lines, rendered)

			return m, tea.Println(strings.Join(lines, "\n"))
		}

	case schema.EventSubAgentStart:
		if data, ok := event.Data.(schema.SubAgentStartData); ok {
			m.nestingDepth++
			m.toolCallCount = 0 // reset tool call counter
			m.subAgentPromptTokens = 0
			m.subAgentCompletionTokens = 0
			m.subAgentCacheReadTokens = 0
			rendered := renderSubAgentStart(data.AgentName, data.StepID, data.Description, data.StepIndex, data.TotalSteps, m.nestingDepth)
			m.app.messages = append(m.app.messages, DisplayMessage{
				Role:      RoleSubAgent,
				Content:   rendered,
				Timestamp: time.Now(),
				Rendered:  true,
			})
			return m, tea.Println(rendered)
		}

	case schema.EventSubAgentEnd:
		if data, ok := event.Data.(schema.SubAgentEndData); ok {
			// Flush any remaining text from the sub-agent before showing its summary.
			flushLine := m.flushAgentOutputLine()

			toolCalls := data.ToolCalls
			if toolCalls == 0 {
				toolCalls = m.toolCallCount
			}

			promptTokens := data.PromptTokens
			if promptTokens == 0 {
				promptTokens = m.subAgentPromptTokens
			}

			completionTokens := data.CompletionTokens
			if completionTokens == 0 {
				completionTokens = m.subAgentCompletionTokens
			}

			cacheReadTokens := data.CacheReadTokens
			if cacheReadTokens == 0 {
				cacheReadTokens = m.subAgentCacheReadTokens
			}

			stats := execStats{
				ToolCalls:        toolCalls,
				DurationMs:       data.Duration,
				PromptTokens:     promptTokens,
				CompletionTokens: completionTokens,
				CacheReadTokens:  cacheReadTokens,
			}
			rendered := renderSubAgentEnd(data.AgentName, data.StepID, stats, m.nestingDepth)
			m.app.messages = append(m.app.messages, DisplayMessage{
				Role:      RoleSubAgent,
				Content:   rendered,
				Timestamp: time.Now(),
				Rendered:  true,
			})
			m.toolCallCount = 0
			m.subAgentPromptTokens = 0
			m.subAgentCompletionTokens = 0
			m.subAgentCacheReadTokens = 0
			m.nestingDepth--
			if m.nestingDepth < 0 {
				m.nestingDepth = 0
			}

			if flushLine != "" {
				return m, tea.Println(flushLine + "\n" + rendered)
			}

			return m, tea.Println(rendered)
		}

	// Suppress LLM call events for cleaner UX, but accumulate token stats.
	case schema.EventLLMCallStart, schema.EventLLMCallError:
		// Intentionally suppressed.
	case schema.EventLLMCallEnd:
		if data, ok := event.Data.(schema.LLMCallEndData); ok {
			m.totalPromptTokens += data.PromptTokens
			m.totalCompletionTokens += data.CompletionTokens
			m.subAgentPromptTokens += data.PromptTokens
			m.subAgentCompletionTokens += data.CompletionTokens
			m.subAgentCacheReadTokens += data.CacheReadTokens
			// Update cost tracker.
			m.app.costTracker.Add(data.PromptTokens, data.CompletionTokens, data.CacheReadTokens)
		}
	}

	return m, nil
}

// handleStreamDone handles stream completion.
func (m *model) handleStreamDone(msg streamDoneMsg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	// Check for context overflow error and attempt emergency compact.
	if m.app.managed == nil && m.totalToolCalls == 0 && msg.err != nil && largemodel.IsContextOverflowError(msg.err) && !m.emergencyCompacted {
		m.emergencyCompacted = true
		cmds = append(cmds, m.printSystem("[context overflow detected: attempting emergency compression...]"))
		cmds = append(cmds, m.emergencyCompactCmd())
		return m, tea.Batch(cmds...)
	}

	if msg.err != nil {
		cmds = append(cmds, m.printError(msg.err.Error()))
	}

	// Add agent response to conversation history for multi-turn context.
	// Overflow commits move text out of output and into outputCommitted, so
	// history must read both — output alone would drop everything already
	// printed to scrollback and silently truncate the multi-turn context.
	if m.output.Len() > 0 || m.outputCommitted.Len() > 0 {
		agentMsg := schema.NewTextMessage(
			m.app.orchestrator.Protocol(),
			schema.RoleAssistant,
			m.outputCommitted.String()+m.output.String(),
		)
		m.app.history = append(m.app.history, agentMsg)
		m.app.estimatedTokens += memory.DefaultTokenEstimator(agentMsg)
		cmds = append(cmds, m.flushAgentOutput())
	}

	// Render task completion line.
	if !m.taskStart.IsZero() {
		taskDuration := time.Since(m.taskStart).Milliseconds()
		stats := execStats{
			DurationMs:       taskDuration,
			PromptTokens:     m.totalPromptTokens,
			CompletionTokens: m.totalCompletionTokens,
		}
		rendered := renderTaskEnd(m.lastStopReason, stats)
		cmds = append(cmds, tea.Println(rendered))
	}

	m.status = statusIdle
	m.textarea.SetValue("") // Clear any escape sequences accumulated while blurred.
	m.textarea.Focus()
	m.runCancel = nil

	if len(cmds) > 0 {
		return m, tea.Batch(cmds...)
	}
	return m, nil
}

// handleConfirmRequest shows a confirmation dialog. Dangerous bash commands
// drop the "Allow Always" option and are labelled in the title.
func (m *model) handleConfirmRequest(msg confirmRequestMsg) (tea.Model, tea.Cmd) {
	m.status = statusConfirming
	m.pendingTC = &schema.ToolCallStartData{
		ToolName:  msg.toolName,
		Arguments: msg.arguments,
	}

	title := fmt.Sprintf("Allow tool call: %s?", msg.toolName)
	if msg.tier == "dangerous" {
		if msg.rule != "" {
			title = fmt.Sprintf("[DANGEROUS: %s] Allow tool call: %s?", msg.rule, msg.toolName)
		} else {
			title = fmt.Sprintf("[DANGEROUS] Allow tool call: %s?", msg.toolName)
		}
	}

	desc := truncate(msg.arguments, 200)
	if msg.reason != "" {
		desc = msg.reason + "\n" + desc
	}

	options := []huh.Option[string]{huh.NewOption("Allow", "allow")}
	if !msg.singleApproval && msg.tier != "dangerous" {
		options = append(options, huh.NewOption("Allow Always (this session)", "allow_always"))
	}

	options = append(options, huh.NewOption("Deny", "deny"))

	var action string

	m.confirmForm = huh.NewForm(
		huh.NewGroup(
			huh.NewSelect[string]().
				Key("confirm").
				Title(title).
				Description(desc).
				Options(options...).
				Value(&action),
		),
	).WithShowHelp(false)

	return m, m.confirmForm.Init()
}

// handleAskUserRequest shows a text input dialog for the agent's question.
func (m *model) handleAskUserRequest(msg askUserRequestMsg) (tea.Model, tea.Cmd) {
	m.status = statusAskingUser
	m.askUserQuestion = msg.question

	// Wire the response channel from the CLIInteractor.
	if m.app.interactor != nil {
		m.askUserCh = m.app.interactor.respCh
	}

	var response string

	m.askUserForm = huh.NewForm(
		huh.NewGroup(
			huh.NewText().
				Key("response").
				Title("Agent asks: " + msg.question).
				Value(&response),
		),
	).WithShowHelp(false)

	return m, m.askUserForm.Init()
}

// printSystem stores a system message and returns a tea.Cmd to print it to scrollback.
func (m *model) printSystem(text string) tea.Cmd {
	m.app.messages = append(m.app.messages, DisplayMessage{
		Role:      RoleSystem,
		Content:   text,
		Timestamp: time.Now(),
	})
	return tea.Println(renderSystemMessage(text))
}

// printError stores an error message and returns a tea.Cmd to print it to scrollback.
func (m *model) printError(text string) tea.Cmd {
	m.app.messages = append(m.app.messages, DisplayMessage{
		Role:      RoleError,
		Content:   text,
		Timestamp: time.Now(),
	})
	return tea.Println(errorStyle.Render("Error: " + text))
}

// flushAgentOutput finalizes any accumulated LLM text, returns a tea.Cmd to
// print it to the terminal scrollback, and resets the output buffer.
// flushAgentOutputLine flushes accumulated agent text and returns the rendered line.
// Returns empty string if there is nothing to flush.
func (m *model) flushAgentOutputLine() string {
	if m.output.Len() == 0 && m.outputCommitted.Len() == 0 {
		return ""
	}

	text := m.output.String()
	width := m.streamWidth()

	// History keeps one entry per agent message, so it records the whole
	// text even when overflow already printed a leading part of it.
	full := m.outputCommitted.String() + text
	m.app.messages = append(m.app.messages, DisplayMessage{
		Role:      RoleAgent,
		Content:   renderAgentMessage(full, width),
		Timestamp: time.Now(),
		Rendered:  true,
	})

	m.output.Reset()

	line := ""
	if text != "" {
		line = m.decorateAgentBlock(renderAgentMessage(text, width))
	}

	m.resetStream()

	return line
}

// flushAgentOutput flushes accumulated agent text as a tea.Println command.
func (m *model) flushAgentOutput() tea.Cmd {
	line := m.flushAgentOutputLine()
	if line == "" {
		return nil
	}

	return tea.Println(line)
}

// emergencyCompactCmd creates a tea.Cmd that runs emergency compression asynchronously.
func (m *model) emergencyCompactCmd() tea.Cmd {
	return func() tea.Msg {
		if m.app.compactor == nil {
			return emergencyCompactResultMsg{err: fmt.Errorf("compactor not configured")}
		}

		emergencyCompactor := memory.NewConversationCompactor(m.app.compactor.Summarizer(), 1).WithMaxInputTokens(m.app.contextCfg.ModelMaxContextTokens * 8 / 10)
		compressed, newTokens, err := emergencyCompactor.Compact(m.ctx, m.app.history)
		if err != nil {
			return emergencyCompactResultMsg{err: err}
		}

		return emergencyCompactResultMsg{
			compressed: compressed,
			newTokens:  newTokens,
		}
	}
}

// handleEmergencyCompactResult processes the result of emergency compression.
func (m *model) handleEmergencyCompactResult(msg emergencyCompactResultMsg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	if msg.err != nil {
		cmds = append(cmds,
			m.printError("Context overflow persists after emergency compression. Please start a new session."))
		m.status = statusIdle
		m.textarea.Focus()
		return m, tea.Batch(cmds...)
	}

	m.app.history = msg.compressed
	m.app.estimatedTokens = msg.newTokens
	cmds = append(cmds, m.printSystem("[emergency context compression complete: retrying...]"))

	// Retry the agent invocation once.
	runCtx, cancel := context.WithCancel(m.ctx)
	m.runCancel = cancel
	cmds = append(cmds, m.invokeAgent(runCtx, ""))

	return m, tea.Batch(cmds...)
}

// statusBarView renders a persistent status bar with session cost and token info.
func (m *model) statusBarView() string {
	snap := m.app.costTracker.Snapshot()

	status := "idle"
	if m.status == statusProcessing {
		status = "working"
	}

	model := shortModelName(m.app.costTracker.Model())
	cost := formatCost(snap.EstimatedCostUSD)
	tokens := formatCompactTokens(snap.TotalTokens) + " tokens"

	parts := []string{"vv", status, model, cost, tokens}

	return dimStyle.Render(strings.Join(parts, " | "))
}
