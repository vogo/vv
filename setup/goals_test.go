package setup

import (
	"context"
	"testing"

	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/session/goal"
	"github.com/vogo/vage/session/tree"
	"github.com/vogo/vage/tool"
	"github.com/vogo/vv/internal/sessionturn"
)

func TestGoalReadOnly(t *testing.T) {
	ctx := t.Context()
	s := tree.NewMapTreeStore()
	ro := true
	_, err := s.Apply(ctx, "s", tree.Batch{RequestID: "create", Changes: []tree.Change{{Op: "create", Title: "analysis", ReadOnly: &ro}}})
	if err != nil {
		t.Fatal(err)
	}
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
	reg := goalRegistry{r, s}
	err = sessionturn.New(s, nil, nil).Within(ctx, &schema.RunRequest{SessionID: "s", Messages: []schema.Message{schema.NewUserMessage(schema.ProtocolOpenAIChat, "继续")}}, false, func(ctx context.Context, _ sessionturn.Prepared) error {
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
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	tr, _ := s.GetTree(ctx, "s")
	if len(tr.Focus().Children) != 1 {
		t.Fatal("lost task")
	}
}

func TestProgressRejectsUnrelatedFields(t *testing.T) {
	s := tree.NewMapTreeStore()
	_, err := s.Apply(t.Context(), "s", tree.Batch{RequestID: "seed", Changes: []tree.Change{{Op: "create", Title: "A"}}})
	if err != nil {
		t.Fatal(err)
	}
	tr, _ := s.GetTree(t.Context(), "s")
	r := tool.NewRegistry()
	if err := registerGoals(r, s); err != nil {
		t.Fatal(err)
	}
	err = sessionturn.New(s, nil, nil).Within(t.Context(), &schema.RunRequest{SessionID: "s", Messages: []schema.Message{schema.NewUserMessage(schema.ProtocolOpenAIChat, "继续")}}, false, func(ctx context.Context, _ sessionturn.Prepared) error {
		for _, arg := range []string{`{"op":"progress","reason":"x","approved":false}`, `{"op":"add_task","title":"x","revision":1}`, `{"op":"progress","reason":"x","id":"other"}`, `{"op":"cursor","id":"$new"}`, `{"op":"task","id":"x"}`} {
			if res, err := r.Execute(ctx, "goal_progress", arg); err != nil || !res.IsError {
				t.Fatal(arg, err, res)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	err = sessionturn.New(s, nil, nil).Within(t.Context(), &schema.RunRequest{SessionID: "s", Messages: []schema.Message{schema.NewUserMessage(schema.ProtocolOpenAIChat, " ")}}, false, func(ctx context.Context, p sessionturn.Prepared) error {
		if !p.Scope.Inspect {
			t.Fatal("expected inspection")
		}
		if res, err := r.Execute(ctx, "goal_progress", `{"op":"progress","reason":"x"}`); err != nil || !res.IsError {
			t.Fatal(err, res)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	current, _ := s.GetTree(t.Context(), "s")
	if current.Version != tr.Version {
		t.Fatal("unexpected commit")
	}
}

func TestManagedWritesRequireLiveTurn(t *testing.T) {
	s := tree.NewMapTreeStore()
	_, err := s.Apply(t.Context(), "s", tree.Batch{RequestID: "seed", Changes: []tree.Change{{Op: "create", Title: "A"}}})
	if err != nil {
		t.Fatal(err)
	}
	tr, _ := s.GetTree(t.Context(), "s")
	r := tool.NewRegistry()
	if err := registerGoals(r, s); err != nil {
		t.Fatal(err)
	}
	calls := 0
	if err := r.Register(schema.ToolDef{Name: "write"}, func(context.Context, string, string) (schema.ToolResult, error) {
		calls++
		return schema.ToolResult{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	reg := goalRegistry{r, s}
	check := func(ctx context.Context, deny bool) {
		t.Helper()
		for name, args := range map[string]string{"write": "{}", "goal_progress": `{"op":"progress","reason":"next"}`} {
			res, err := reg.Execute(ctx, name, args)
			if err != nil || res.IsError != deny {
				t.Errorf("%s deny=%v: %v %v", name, deny, res, err)
			}
		}
	}
	check(goal.WithScope(t.Context(), goal.Scope{Tree: tr, Selected: tr.Focus()}), true)
	var stale context.Context
	err = sessionturn.New(s, nil, nil).Within(t.Context(), &schema.RunRequest{SessionID: "s", Messages: []schema.Message{schema.NewUserMessage(schema.ProtocolOpenAIChat, "继续")}}, false, func(ctx context.Context, p sessionturn.Prepared) error {
		stale = ctx
		check(ctx, false)
		other := goalRegistry{r, tree.NewMapTreeStore()}
		if res, err := other.Execute(ctx, "write", "{}"); err != nil || !res.IsError {
			t.Fatal("write crossed stores", err)
		}
		p.Scope.Selected.Revision++
		check(ctx, true)
		p.Scope.Selected.Revision--
		check(goal.WithScope(ctx, goal.Scope{Tree: tr, Selected: tr.Focus()}), true)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	check(stale, true)
	if calls != 1 {
		t.Fatalf("write calls=%d", calls)
	}
}
