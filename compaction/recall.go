package compaction

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/session/goal"
	"github.com/vogo/vage/session/tree"
	"github.com/vogo/vage/tool"
)

type projection struct {
	ID             string       `json:"id"`
	Revision       uint64       `json:"revision"`
	Facts          []fact       `json:"facts,omitempty"`
	Evidence       []string     `json:"evidence,omitempty"`
	ApprovedByUser bool         `json:"approved_by_user,omitempty"`
	Related        []projection `json:"related,omitempty"`
	Missing        bool         `json:"unavailable,omitempty"`
}

func (v *view) describe(t *tree.SessionTree, n *tree.TreeNode, rev uint64) projection {
	facts := v.state.Notes[group(n.ID, rev)].Facts
	p := projection{ID: n.ID, Revision: rev, Facts: facts}
	for _, id := range n.Evidence {
		if e := t.Nodes[id]; e != nil && e.Parent == n.ID && e.Revision == rev && e.ContentRef != "" {
			p.Evidence = append(p.Evidence, redact(e.ContentRef))
		}
	}
	p.ApprovedByUser = n.Status == tree.StatusDone && n.Revision == rev && n.Goal.ApprovalSource != ""
	return p
}

// References are explicit and pinned. Never infer dependencies from titles.
var dependency = regexp.MustCompile(`goal://([A-Za-z0-9_-]+)/([0-9]+)\b`)

func (v *view) project(scope goal.Scope) string {
	n := scope.Selected
	if n == nil {
		if fs := v.state.Notes[group("", 0)].Facts; len(fs) > 0 {
			data, _ := json.Marshal(map[string]any{"unattributed_history": fs})
			return string(data)
		}
		return ""
	}
	p := v.describe(scope.Tree, n, n.Revision)
	seen := map[string]bool{n.ID: true}
	for _, m := range dependency.FindAllStringSubmatch(n.Goal.Objective+" "+strings.Join(p.Evidence, " "), 16) {
		if seen[m[1]] {
			continue
		}
		seen[m[1]] = true
		rev, err := strconv.ParseUint(m[2], 10, 64)
		other := scope.Tree.Nodes[m[1]]
		if err != nil || other == nil || other.Goal == nil || other.Revision != rev || other.Status != tree.StatusDone {
			p.Related = append(p.Related, projection{ID: m[1], Revision: rev, Missing: true})
			continue
		}
		dep := v.describe(scope.Tree, other, rev)
		dep.Facts = nil
		for _, f := range v.state.Notes[group(other.ID, rev)].Facts {
			if f.Kind == "outcome" || f.Kind == "decision" {
				dep.Facts = append(dep.Facts, f)
			}
		}
		if len(dep.Facts) == 0 {
			for _, e := range slices.Backward(v.entries) {
				if e.Goal == other.ID && e.Revision == rev && e.Message.Role() == schema.RoleAssistant && e.Message.Text() != "" {
					dep.Facts = []fact{{Kind: "assistant_claim", Text: excerpt(e.Message.Text(), 1024)}}
					break
				}
			}
		}
		dep.Missing = len(dep.Facts)+len(dep.Evidence) == 0
		p.Related = append(p.Related, dep)
	}
	if len(p.Facts)+len(p.Evidence)+len(p.Related) == 0 && !p.ApprovedByUser {
		return ""
	}
	data, _ := json.Marshal(p)
	return string(data)
}

func excerpt(s string, limit int) string {
	r := []rune(redact(s))
	if len(r) > limit {
		return string(r[:limit]) + "…"
	}
	return s
}

// RegisterLookup exposes only the frozen, session-local view on the Primary.
func RegisterLookup(reg tool.ToolRegistry) error {
	def := schema.ToolDef{Name: "goal_get", Source: schema.ToolSourceLocal, Description: "Read quoted goal history, evidence refs and assistant claims. Use goal_list for IDs. Does not select, authorize or approve. Source numbers refer to the ordered covered message list.", Parameters: map[string]any{"type": "object", "required": []string{"id"}, "properties": map[string]any{
		"id": map[string]string{"type": "string"}, "revision": map[string]string{"type": "integer"}, "offset": map[string]string{"type": "integer"},
	}}}
	return tool.RegisterWithEffect(reg, def, func(ctx context.Context, _, args string) (schema.ToolResult, error) {
		var q struct {
			ID       string
			Revision uint64
			Offset   int
		}
		scope, ok := goal.FromContext(ctx)
		if !ok || scope.Tree == nil || json.Unmarshal([]byte(args), &q) != nil || q.Offset < 0 {
			return schema.ErrorResult("", "invalid goal query"), nil
		}
		n := scope.Tree.Nodes[q.ID]
		if n == nil || n.Goal == nil || q.Revision > n.Revision {
			return schema.ErrorResult("", "unknown goal or revision"), nil
		}
		if q.Revision == 0 {
			q.Revision = n.Revision
		}
		v, _ := ctx.Value(viewKey{}).(*view)
		if v == nil || v.snap.Session != scope.Tree.SessionID {
			v = &view{}
		}
		p := v.describe(scope.Tree, n, q.Revision)
		type item struct {
			Source int
			Role   schema.Role
			Text   string
		}
		var page []item
		index := 0
		for _, e := range v.entries {
			if e.Goal != n.ID || e.Revision != q.Revision {
				continue
			}
			index++
			if index <= q.Offset {
				continue
			}
			if len(page) == 6 {
				break
			}
			page = append(page, item{index, e.Message.Role(), excerpt(e.Message.Text(), 768)})
		}
		p.Missing = index == 0 && len(p.Facts)+len(p.Evidence) == 0
		result := map[string]any{"history": p, "title": n.Title, "current_status": n.Status, "current_revision": n.Revision, "messages": page}
		if index > q.Offset+len(page) {
			result["next_offset"] = q.Offset + len(page)
		}
		b, err := json.Marshal(result)
		if err != nil {
			return schema.ToolResult{}, fmt.Errorf("goal history: %w", err)
		}
		return schema.TextResult("", string(b)), nil
	}, tool.EffectRead)
}
