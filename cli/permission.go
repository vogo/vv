package cli

import (
	"context"
	"fmt"
	"sync"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/interrupt"
	"github.com/vogo/vage/tool"
	"github.com/vogo/vage/tool/bash"
	"github.com/vogo/vv/configs"
)

// PermissionAction represents the user's response to a confirmation dialog.
type PermissionAction int

const (
	PermissionAllow       PermissionAction = iota // approve this invocation only
	PermissionAllowAlways                         // approve this and future invocations in session
	PermissionDeny                                // reject this invocation
)

// PermissionState holds the mutable permission state shared across all
// permissionExecutor instances. This is necessary because setup.Init()
// creates a separate wrapped registry per agent, but permission policy
// must be uniform across all agents.
type PermissionState struct {
	mu               sync.Mutex
	mode             configs.PermissionMode
	sessionAllowed   map[string]tool.Effect
	executors        []*permissionExecutor
	classifier       *bash.Classifier
	pathGuardian     *bash.PathGuardian
	isNonInteractive bool
}

// NewPermissionState creates a PermissionState with the given initial mode.
func NewPermissionState(mode configs.PermissionMode) *PermissionState {
	return &PermissionState{
		mode:           mode,
		sessionAllowed: make(map[string]tool.Effect),
	}
}

// SetNonInteractive marks the state as running in a non-interactive context
// (e.g., HTTP service, headless CLI). When true, Dangerous-tier bash
// classifications are hard-rejected since no confirmation prompt can be shown.
func (s *PermissionState) SetNonInteractive(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.isNonInteractive = v
}

// Mode returns the current permission mode.
func (s *PermissionState) Mode() configs.PermissionMode {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.mode
}

// SetMode updates the permission mode and clears session-allowed tools.
func (s *PermissionState) SetMode(mode configs.PermissionMode) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.mode = mode
	s.sessionAllowed = make(map[string]tool.Effect)
}

// IsSessionAllowed returns true if the tool has been approved via "Allow Always".
func (s *PermissionState) IsSessionAllowed(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, ok := s.sessionAllowed[name]
	return ok
}

// AddSessionAllowed marks a tool as approved for the remainder of the session.
func (s *PermissionState) AddSessionAllowed(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.sessionAllowed[name] = tool.EffectUnknown
}

// Session grants from the dialog must not transfer to a different effect
// or an external tool reusing a local name. Explicit host grants retain
// their name-wide meaning for declared tools.
func (s *PermissionState) permits(name string, effect tool.Effect) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	allowed, ok := s.sessionAllowed[name]
	return ok && effect != tool.EffectUnknown && (allowed == effect || allowed == tool.EffectUnknown)
}

func (s *PermissionState) remember(name string, effect tool.Effect) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessionAllowed[name] = effect
}

// RegisterExecutor registers a permissionExecutor with the state.
func (s *PermissionState) RegisterExecutor(pe *permissionExecutor) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.executors = append(s.executors, pe)
}

// SetConfirmFn sets the confirm function on all registered executors.
func (s *PermissionState) SetConfirmFn(fn func(ctx context.Context, toolName, args string) (PermissionAction, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, pe := range s.executors {
		pe.confirmFn = fn
	}
}

// SetClassifier installs a bash command classifier. Pass nil to disable
// classifier-driven gating (behaviour falls back to tool-level approval only).
func (s *PermissionState) SetClassifier(c *bash.Classifier) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.classifier = c
}

// Classifier returns the currently installed bash classifier, or nil.
func (s *PermissionState) Classifier() *bash.Classifier {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.classifier
}

// SetPathGuardian installs a path guardian that runs alongside the classifier.
// The final Tier is the max of (classifier, guardian).
func (s *PermissionState) SetPathGuardian(g *bash.PathGuardian) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.pathGuardian = g
}

// PathGuardian returns the currently installed path guardian, or nil.
func (s *PermissionState) PathGuardian() *bash.PathGuardian {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.pathGuardian
}

// IsNonInteractive reports whether the runtime cannot display confirmation
// prompts (e.g., HTTP mode). Dangerous classifications are hard-rejected in
// that case.
func (s *PermissionState) IsNonInteractive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.isNonInteractive
}

// bashClassificationKey is the context key used to thread a bash
// classification from permissionExecutor.Execute into the confirm callback.
type bashClassificationKey struct{}

type singleApprovalKey struct{}

// withBashClassification attaches a classification to ctx.
func withBashClassification(ctx context.Context, cls bash.Classification) context.Context {
	return context.WithValue(ctx, bashClassificationKey{}, cls)
}

// BashClassificationFromContext retrieves a classification attached by
// permissionExecutor.Execute, if any.
func BashClassificationFromContext(ctx context.Context) (bash.Classification, bool) {
	cls, ok := ctx.Value(bashClassificationKey{}).(bash.Classification)

	return cls, ok
}

// permissionExecutor wraps a tool.ToolRegistry, intercepting Execute() calls
// based on the active permission mode and session-allowed tools.
type permissionExecutor struct {
	tool.ToolRegistry
	state     *PermissionState
	confirmFn func(ctx context.Context, toolName, args string) (PermissionAction, error)
}

// Execute intercepts tool calls and applies permission logic.
func (p *permissionExecutor) Execute(ctx context.Context, name, args string) (schema.ToolResult, error) {
	// 0. Bash classifier runs before mode checks so TierBlocked applies
	//    even in auto mode (defense-in-depth) and TierSafe skips prompts.
	//    TierDangerous and TierCaution fall through to normal mode logic; the
	//    classification is attached to ctx so the confirm callback can render it.
	var classification bash.Classification

	hasClassification := false

	ctx, effect := tool.BindEffect(ctx, p.ToolRegistry, name)
	if effect == tool.EffectBash {
		if cls, ok := tryClassifyBashMerged(p.state.Classifier(), p.state.PathGuardian(), args); ok {
			switch cls.Tier {
			case bash.TierBlocked:
				return schema.ErrorResult("",
					fmt.Sprintf("bash command blocked by rule %q: %s", cls.Rule, cls.Reason)), nil
			case bash.TierSafe:
				if p.state.Mode() != configs.PermissionModePlan {
					return p.ToolRegistry.Execute(ctx, name, args)
				}
			case bash.TierDangerous:
				if p.state.IsNonInteractive() && !interrupt.IsApprovedCall(ctx, interrupt.ExecutingCallID(ctx)) {
					return schema.ErrorResult("",
						fmt.Sprintf("bash command classified dangerous (rule %q) in non-interactive mode: %s", cls.Rule, cls.Reason)), nil
				}
				classification = cls
				hasClassification = true
				ctx = withBashClassification(ctx, cls)
			case bash.TierCaution:
				classification = cls
				hasClassification = true
				ctx = withBashClassification(ctx, cls)
			}
		}
	}

	mode := p.state.Mode()

	// 1. Auto mode: approve everything except pre-blocked commands handled above.
	if mode == configs.PermissionModeAuto {
		return p.ToolRegistry.Execute(ctx, name, args)
	}

	// CLI plan mode allows updates to checklists and memory. Managed goal
	// restrictions run separately and can still deny them.
	switch effect {
	case tool.EffectRead, tool.EffectStateRead, tool.EffectNetworkRead, tool.EffectSessionUpdate:
		return p.ToolRegistry.Execute(ctx, name, args)
	}
	if mode == configs.PermissionModePlan {
		return schema.ErrorResult("", fmt.Sprintf("Tool %q is not permitted in plan mode (read-only).", name)), nil
	}

	// 5. Accept-edits mode: also approve write and edit.
	if mode == configs.PermissionModeAcceptEdits && effect == tool.EffectFileEdit {
		return p.ToolRegistry.Execute(ctx, name, args)
	}

	// 6. Check session-allowed set. Dangerous bash commands skip this shortcut
	//    so they re-prompt every invocation; an earlier "Allow Always" on the
	//    bash tool must not silently approve a later dangerous call.
	isDangerous := hasClassification && classification.Tier == bash.TierDangerous
	if p.state.permits(name, effect) && !isDangerous {
		return p.ToolRegistry.Execute(ctx, name, args)
	}

	// Unknown and external tools cannot reuse an approval on the next call.
	single := isDangerous || effect == tool.EffectUnknown
	action, err := p.confirmFn(context.WithValue(ctx, singleApprovalKey{}, single), name, args)
	if err != nil {
		return schema.ErrorResult("", err.Error()), nil
	}

	switch action {
	case PermissionAllowAlways:
		// Never upgrade a dangerous invocation to session-wide approval,
		// even if the caller somehow returns AllowAlways. The dialog should
		// not offer that option in the first place; this is defense in depth.
		if !single {
			p.state.remember(name, effect)
		}

		return p.ToolRegistry.Execute(ctx, name, args)
	case PermissionAllow:
		return p.ToolRegistry.Execute(ctx, name, args)
	default:
		return schema.ErrorResult("", "Tool call rejected by user"), nil
	}
}

// tryClassifyBashMerged evaluates both the classifier and path guardian and
// returns the higher-Tier classification. Returns (zero, false) when neither
// is configured or args are malformed.
func tryClassifyBashMerged(c *bash.Classifier, g *bash.PathGuardian, args string) (bash.Classification, bool) {
	return configs.ClassifyBashArgs(c, g, args)
}

// WrapRegistryWithPermission wraps a tool.ToolRegistry with permission logic.
// The shared PermissionState ensures all wrapped registries (one per agent)
// share the same mode and session-allowed set.
func WrapRegistryWithPermission(
	inner tool.ToolRegistry,
	state *PermissionState,
) tool.ToolRegistry {
	pe := &permissionExecutor{
		ToolRegistry: inner,
		state:        state,
		confirmFn: func(_ context.Context, _, _ string) (PermissionAction, error) {
			// Default: allow all. App.wireConfirmFn() replaces this with the
			// real TUI confirmation function once the program is started.
			return PermissionAllow, nil
		},
	}

	state.RegisterExecutor(pe)

	return pe
}

// handlePermissionCommand handles the /permission CLI command.
func (m *model) handlePermissionCommand(args []string) tea.Cmd {
	ps := m.app.permissionState
	if ps == nil {
		return m.printSystem("Permission mode is not available.")
	}

	if len(args) == 0 {
		return m.printSystem(fmt.Sprintf("Current permission mode: %s", ps.Mode()))
	}

	mode := configs.PermissionMode(args[0])
	if !configs.IsValidPermissionMode(mode) {
		return m.printSystem(fmt.Sprintf(
			"Invalid permission mode: %q. Valid modes: default, accept-edits, auto, plan", args[0],
		))
	}

	ps.SetMode(mode)

	return m.printSystem(fmt.Sprintf("Permission mode changed to %s.", mode))
}

func (p *permissionExecutor) BindEffect(ctx context.Context, name string) (context.Context, tool.Effect) {
	return tool.BindEffect(ctx, p.ToolRegistry, name)
}

func (p *permissionExecutor) RegisterWithEffect(def schema.ToolDef, h tool.ToolHandler, effect tool.Effect) error {
	return tool.RegisterWithEffect(p.ToolRegistry, def, h, effect)
}
