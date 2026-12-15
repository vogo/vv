package setup

import (
	"context"
	"testing"

	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/session/goal"
	"github.com/vogo/vage/session/tree"
	"github.com/vogo/vage/tool"
)

func TestGoalReadOnly(t *testing.T) {
	ctx := t.Context()
	s := tree.NewMapTreeStore()
	ro := true
	_, err := s.Apply(ctx, "s", tree.Batch{RequestID: "create", Changes: []tree.Change{{Op: "create", Title: "analysis", ReadOnly: &ro}}})
	if err != nil {
		t.Fatal(err)
	}
	tr, _ := s.GetTree(ctx, "s")
	ctx = goal.WithScope(ctx, goal.Scope{Tree: tr, Selected: tr.Focus()})
	r := tool.NewRegistry()
	if err = registerGoals(r, s); err != nil {
		t.Fatal(err)
	}
	if err = r.Register(schema.ToolDef{Name: "write"}, func(context.Context, string, string) (schema.ToolResult, error) {
		t.Fatal("unexpected write")
		return schema.ToolResult{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	reg := goalRegistry{r}
	for _, name := range []string{"write", "bash", "plan_task", "delegate_to_coder"} {
		res, err := reg.Execute(ctx, name, "{}")
		if err != nil || !res.IsError {
			t.Fatal(name, res, err)
		}
	}
	res, err := reg.Execute(ctx, "goal_progress", `{"op":"add_task","title":"inspect logs"}`)
	if err != nil || res.IsError {
		t.Fatal(res, err)
	}
	tr, _ = s.GetTree(ctx, "s")
	if len(tr.Focus().Children) != 1 {
		t.Fatal("lost task")
	}
}
