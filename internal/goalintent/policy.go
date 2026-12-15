package goalintent

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/vogo/vage/session/goal"
	"github.com/vogo/vage/session/tree"
)

type Decision struct {
	Work, ReadOnly bool
	Inspect        string
	Changes        []tree.Change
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
		return Decision{Work: true, Changes: []tree.Change{{Op: "select", ID: id}}}, nil
	}
	p, err := r.Resolve(ctx, Input{Latest: text, Directory: goal.WorkingSet(t, 8192)})
	if err != nil {
		return Decision{}, err
	}
	return Decide(t, text, p)
}

var (
	question           = regexp.MustCompile(`(?i)？|[?](?:$|[[:space:]，。；])|^(?:what|why|how|should|would|is|does)\b|^如何|怎么样|进度怎样|什么状态|是什么$|状态如何|进度如何|吗[。！]?$|^(?:请)?(?:查看|查询|看看|看下).*(?:进度|状态)`)
	conditional        = regexp.MustCompile("(?i)[\\x60\\\"“”‘’「」]|(?:^|[^a-z])'|'(?:[^a-z]|$)|如果|假如|假设|是否|并非|不能|\\b(?:if|unless)\\b")
	hypotheticalCreate = regexp.MustCompile(`(?i)^(?:请)?(?:如果|假如|假设|是否|解释|举例|示例|if\b|unless\b|explain\b)|["“‘「](?:创建|新建|新增|create\b)`)
	negativeCreate     = regexp.MustCompile(`(?i)(?:不要|别|禁止|不必|无需|不)(?:再)?(?:创建|新增|新建|添加|增加|生成)|(?:do not|don't|never) (?:create|add|start)`)
	replacement        = regexp.MustCompile(`(?i)换成|替换为|改成|\breplace\b`)
	readOnly           = regexp.MustCompile(`(?i)只读|(?:别|不要|不得|不|禁止)(?:修改|改|写入|编辑)|read[- ]only|不要删除|禁止删除|别删除|(?:do not|don't|no) (?:edit|write|modify|change)`)
)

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
	if question.MatchString(text) {
		if len(p.Changes) > 0 {
			return Decision{}, clarify(p.Changes[0].Op)
		}
		p.Work = false
	}
	out := Decision{Work: p.Work, Inspect: p.Inspect, ReadOnly: readOnly.MatchString(text)}
	if p.Inspect != "" {
		if n := t.Nodes[p.Inspect]; n == nil || n.Goal == nil {
			return Decision{}, tree.ErrNotFound
		}
	}
	clauses := splitClauses(text)
	uncertain := conditional.MatchString(text)
	last := -1
	focus := t.Focus()
	for _, in := range p.Changes {
		if in.Op == "create" {
			if negativeCreate.MatchString(text) || hypotheticalCreate.MatchString(text) {
				return Decision{}, clarify("create")
			}
			if len(t.Nodes) > 0 && replacement.MatchString(text) {
				return Decision{}, clarify("replace")
			}
			if focus != nil && focus.Goal.ReadOnly && (in.Title == focus.Title || !strings.Contains(text, in.Title)) {
				return Decision{}, clarify("create")
			}
		}
		c := tree.Change{
			Op: in.Op, ID: in.ID, Title: in.Title, Objective: in.Objective,
			Constraints: in.Constraints, Acceptance: in.Acceptance,
			Select: in.Select, ReadOnly: in.ReadOnly,
		}
		inherit := false
		if in.Op != "create" {
			n := t.Nodes[in.ID]
			if n == nil || n.Goal == nil {
				return Decision{}, tree.ErrNotFound
			}
			idx := evidence(t, n, focus, clauses, in)
			if uncertain || idx <= last {
				return Decision{}, clarify(in.Op)
			}
			last = idx
			clause := clauses[idx]
			// A status or constraint change on a different goal does not authorize
			// moving the cursor. An explicit select is a separate command.
			if in.Select && focus != nil && focus != n {
				return Decision{}, clarify("select")
			}
			if n == focus && (in.Op == "pause" || in.Op == "cancel") {
				focus = nil
			}
			if in.Op == "select" || in.Op == "resume" || in.Select || (in.Op == "activate" && focus == nil) {
				focus = n
			}
			if in.Op == "refine" && readOnly.MatchString(clause) {
				ro := true
				c.ReadOnly = &ro
			}
			inherit = in.Op == "replace" && n.Goal.ReadOnly
		}
		// A newly generated ID cannot be named by another proposal in
		// this batch. Never resolve "current" back to the old goal.
		if (in.Op == "create" && (focus == nil || in.Select)) || (in.Op == "replace" && (focus == nil || focus.ID == in.ID || in.Select)) {
			focus = nil
		}
		if inherit || out.ReadOnly && (in.Op == "create" || in.Op == "replace") {
			ro := true
			c.ReadOnly = &ro
		}
		out.Changes = append(out.Changes, c)
	}
	return out, nil
}
