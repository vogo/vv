package goalintent

import (
	"strings"

	"github.com/vogo/vage/session/goal"
	"github.com/vogo/vage/session/tree"
)

// Evidence is derived by the host, never decoded from a proposal. Clause is
// one-based; zero denotes a whole-message check, not a matched command.
type Evidence struct {
	Operation, TargetID string
	Reference           Reference
	Clause              int
	Quote               string `json:"-"`
	ReadOnly            bool
}

type Reference string

const (
	ByID           Reference = "id"
	ByTitle        Reference = "title"
	ByFocus        Reference = "focus"
	ByMessage      Reference = "message"
	ByContinuation Reference = "continuation"
)

type alias struct {
	text string
	ref  Reference
}

func aliases(t *tree.SessionTree, n *tree.TreeNode) []alias {
	names := []alias{{n.ID, ByID}}
	current := []string{"当前目标", "当前任务", "current goal", "current task"}
	unique := strings.TrimSpace(n.Title) != ""
	isFocus := t.Focus() == n
	for _, name := range current {
		if strings.EqualFold(name, n.Title) {
			unique = false
		}
		if isFocus {
			names = append(names, alias{name, ByFocus})
		}
	}
	for _, item := range goal.List(t).Items {
		if item.ID != n.ID && (strings.EqualFold(item.Title, n.Title) || strings.EqualFold(item.ID, n.Title)) {
			unique = false
			break
		}
	}
	if unique {
		names = append(names, alias{n.Title, ByTitle})
	}
	return names
}

type verifier struct {
	message
	original   *tree.SessionTree
	lastClause int
}

// Resolve relative references against the preview at this step. A model
// quote may narrow the search but cannot substitute for the original clause.
func (v *verifier) verify(t *tree.SessionTree, in intent) (Evidence, error) {
	if in.Op == "create" {
		if v.forbidCreate {
			return Evidence{}, clarify("create")
		}
		if len(v.original.Nodes) > 0 && v.replacement {
			return Evidence{}, clarify("replace")
		}
		if focus := t.Focus(); focus != nil && focus.Goal.ReadOnly && (in.Title == focus.Title || !strings.Contains(v.text, in.Title)) {
			return Evidence{}, clarify("create")
		}
		return Evidence{Operation: in.Op, Reference: ByMessage, Quote: v.text, ReadOnly: v.readOnly}, nil
	}
	// A preview ID is provisional. Only existing goals are addressable.
	n := t.Nodes[in.ID]
	if v.original.Nodes[in.ID] == nil || n == nil || n.Goal == nil {
		return Evidence{}, tree.ErrNotFound
	}
	if v.uncertain {
		return Evidence{}, clarify(in.Op)
	}
	if in.Op == "replace" && ((in.Objective != "" && in.Objective != in.Title) || len(in.Constraints) > 0 || len(in.Acceptance) > 0) {
		return Evidence{}, clarify(in.Op)
	}
	names := aliases(t, n)
	quote := strings.TrimSpace(in.Quote)
	var found Evidence
	for i, c := range v.clauses {
		if in.Quote != "" && quote != c.text {
			continue
		}
		for _, name := range names {
			if !matches(c.text, name.text, in) {
				continue
			}
			if found.Clause != 0 {
				return Evidence{}, clarify(in.Op)
			}
			found = Evidence{Operation: in.Op, TargetID: n.ID, Reference: name.ref, Clause: i + 1, Quote: c.text, ReadOnly: c.readOnly}
			break
		}
	}
	if found.Clause <= v.lastClause {
		return Evidence{}, clarify(in.Op)
	}
	v.lastClause = found.Clause
	return found, nil
}
