package cli

import (
	"time"

	"github.com/vogo/largemodel/schema"
)

// compactionDoneMsg signals that context compression completed.
// When triggered from invokeAgent (async), it carries the compressed
// history so the Update handler can apply the state change safely.
type compactionDoneMsg struct {
	summarizedCount int
	compressed      []schema.Message // nil when no state update needed (already applied)
	newTokens       int
}

// emergencyCompactResultMsg signals the result of emergency compression.
type emergencyCompactResultMsg struct {
	compressed []schema.Message
	newTokens  int
	err        error
}

// manualCompactResultMsg signals the result of a manual /compact command.
type manualCompactResultMsg struct {
	compressed      []schema.Message
	newTokens       int
	summarizedCount int
}

// streamEventMsg wraps a schema.Event received from RunStream.
type streamEventMsg struct {
	event schema.Event
}

// streamDoneMsg signals the stream has ended (EOF or error).
type streamDoneMsg struct {
	err error
}

// confirmRequestMsg signals that a tool call needs user confirmation.
type confirmRequestMsg struct {
	singleApproval bool
	toolName       string
	arguments      string

	// Classification fields are populated for bash commands when a classifier
	// is configured; empty otherwise. tier is one of "caution" | "dangerous".
	tier   string
	rule   string
	reason string
}

// sessionStatus represents the current state of the CLI session.
type sessionStatus int

const (
	statusIdle sessionStatus = iota
	statusProcessing
	statusConfirming
	statusAskingUser
	statusQuitting
)

// Display message role constants.
const (
	RoleUser       = "user"
	RoleAgent      = "agent"
	RoleSystem     = "system"
	RoleTool       = "tool"
	RoleToolResult = "tool_result"
	RoleError      = "error"
	RolePhase      = "phase"
	RoleSubAgent   = "subagent"
)

// DisplayMessage represents a rendered message in the conversation history.
type DisplayMessage struct {
	Role      string
	Content   string // rendered text content
	Timestamp time.Time
	Rendered  bool // true if Content is already styled (skip default styling in refreshViewport)
}
