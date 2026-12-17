package goalintent

import (
	"context"
	"fmt"
	"strings"

	"github.com/vogo/vage/session/goal"
	"github.com/vogo/vage/session/tree"
)

type Decision struct {
	Work, ReadOnly bool
	Inspect        string
	Changes        []tree.Change
	Evidence       []Evidence `json:"-"`
}

// Resolve keeps unambiguous continuations deterministic and sends no transcript
// or tools to the resolver.
func Resolve(ctx context.Context, r Resolver, t *tree.SessionTree, latest string) (Decision, error) {
	text := strings.TrimSpace(latest)
	if text == "" {
		return Decision{}, nil
	}
	if text == "继续" || strings.EqualFold(text, "continue") {
		if t.Focus() != nil {
			return Decision{Work: true}, nil
		}
		var id string
		for _, item := range goal.List(t).Items {
			if item.Status != tree.StatusActive {
				continue
			}
			if id != "" {
				return Decision{}, nil
			}
			id = item.ID
		}
		if id == "" {
			return Decision{}, nil
		}
		return Decision{
			Work:     true,
			Changes:  []tree.Change{{Op: "select", ID: id}},
			Evidence: []Evidence{{Operation: "select", TargetID: id, Reference: ByContinuation, Quote: text}},
		}, nil
	}
	p, err := r.Resolve(ctx, Input{Latest: text, Directory: goal.WorkingSet(t, 8192)})
	if err != nil {
		return Decision{}, err
	}
	return Decide(t, text, p)
}

// Clarification distinguishes uncertain intent from a rejected domain transition.
type Clarification struct{ Operation string }

func (c *Clarification) Error() string {
	return fmt.Sprintf("请明确说明 %s 操作及目标 ID，或使用目标管理命令", c.Operation)
}
func (c *Clarification) Unwrap() error { return tree.ErrTransition }

func clarify(op string) error { return &Clarification{Operation: op} }

func Decide(t *tree.SessionTree, text string, p Proposal) (Decision, error) {
	if p.Inspect != "" && (p.Work || len(p.Changes) > 0) {
		return Decision{}, tree.ErrInvalidArgument
	}
	m := analyze(text, len(p.Changes) > 0)
	if m.question && len(p.Changes) > 0 {
		return Decision{}, clarify(p.Changes[0].Op)
	}
	out := Decision{Work: p.Work && !m.question, Inspect: p.Inspect, ReadOnly: m.readOnly}
	if p.Inspect != "" {
		if n := t.Nodes[p.Inspect]; n == nil || n.Goal == nil {
			return Decision{}, tree.ErrNotFound
		}
	}
	if len(p.Changes) == 0 {
		return out, nil
	}
	preview, err := tree.PreviewGoals(t)
	if err != nil {
		return Decision{}, err
	}
	check := verifier{message: m, original: t}
	for _, in := range p.Changes {
		current := preview.View()
		ev, err := check.verify(current, in)
		if err != nil {
			return Decision{}, err
		}
		change, err := authorize(current, in, ev, out.ReadOnly)
		if err != nil {
			return Decision{}, err
		}
		if _, err = preview.Step(change); err != nil {
			return Decision{}, err
		}
		out.Changes = append(out.Changes, change)
		out.Evidence = append(out.Evidence, ev)
	}
	return out, nil
}

// authorize applies domain restrictions without parsing user text.
func authorize(t *tree.SessionTree, in intent, ev Evidence, readOnlyTurn bool) (tree.Change, error) {
	c := tree.Change{
		Op: ev.Operation, ID: ev.TargetID, Title: in.Title, Objective: in.Objective,
		Constraints: in.Constraints, Acceptance: in.Acceptance, Select: in.Select, ReadOnly: in.ReadOnly,
	}
	if focus := t.Focus(); c.Op != "create" && c.Select && focus != nil && focus.ID != c.ID {
		return tree.Change{}, clarify("select")
	}
	restrict := false
	switch c.Op {
	case "create", "refine":
		restrict = ev.ReadOnly
	case "replace":
		restrict = readOnlyTurn || t.Nodes[c.ID].Goal.ReadOnly
	}
	if restrict {
		ro := true
		c.ReadOnly = &ro
	}
	return c, nil
}
