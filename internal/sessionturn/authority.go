package sessionturn

import (
	"github.com/vogo/vage/session/goal"
	"github.com/vogo/vage/session/tree"
	"github.com/vogo/vage/tool"
	"github.com/vogo/vv/internal/goalintent"
)

type Mode uint8

const (
	Inspect Mode = iota
	ReadOnlyWork
	Work
)

// Authority captures a turn's permissions by value. It is valid only inside
// the manager callback or while holding a live tool binding.
type Authority struct {
	SessionID, GoalID string
	Revision          uint64
	Mode              Mode
}

func (a Authority) CanWrite() bool          { return a.Mode == Work }
func (a Authority) CanDelegate() bool       { return a.Mode == Work }
func (a Authority) CanCreatePlan() bool     { return a.Mode == Work }
func (a Authority) CanRecordProgress() bool { return a.Mode == ReadOnlyWork || a.Mode == Work }

// Allows maps local declarations to the current turn. Unclassified and
// external tools require the same authority as a write.
func (a Authority) Allows(effect tool.Effect) bool {
	switch effect {
	case tool.EffectRead:
		return true
	case tool.EffectProgress:
		return a.CanRecordProgress()
	case tool.EffectDelegate:
		return a.CanDelegate()
	case tool.EffectPlan:
		return a.CanCreatePlan()
	default:
		return a.CanWrite()
	}
}

func authorityFor(s goal.Scope) Authority {
	a := Authority{SessionID: s.Tree.SessionID}
	if g := s.Selected; g != nil {
		a.GoalID, a.Revision = g.ID, g.Revision
		if !s.Inspect && g.Status == tree.StatusActive && g.Goal != nil {
			a.Mode = ReadOnlyWork
			if !s.ReadOnly() {
				a.Mode = Work
			}
		}
	}
	return a
}

func authorize(t *tree.SessionTree, decision goalintent.Decision, changed []string) (goal.Scope, Authority) {
	g := t.Focus()
	if decision.Inspect != "" {
		g = t.Nodes[decision.Inspect]
	}
	// A one-turn restriction must reach both GoalSource and the tool gates
	// without changing the persisted spec or converting work to an inspection.
	if decision.ReadOnly && g != nil && g.Goal != nil {
		selected, spec := *g, *g.Goal
		spec.ReadOnly = true
		selected.Goal = &spec
		g = &selected
	}
	// A management-only change to B must not authorize work on an unrelated A.
	work := decision.Work && g != nil && g.Status == tree.StatusActive
	if work && len(decision.Changes) > 0 {
		work = false
		for i, change := range decision.Changes {
			if change.Op != "pause" && change.Op != "cancel" && i < len(changed) && changed[i] == g.ID {
				work = true
				break
			}
		}
	}
	scope := goal.Scope{Tree: t, Selected: g, Inspect: !work}
	return scope, authorityFor(scope)
}
