package dispatches

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	model "github.com/vogo/largemodel/model"
	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/session/goal"
	"github.com/vogo/vage/session/tree"
	"github.com/vogo/vv/internal/sessionturn"
)

func TestGoalTurns(t *testing.T) {
	store := tree.NewMapTreeStore()
	var reply string
	const proto = schema.ProtocolOpenAIChat
	caller := &model.CallerFunc{Proto: proto, Chat: func(_ context.Context, r *model.Request) (*model.Response, error) {
		if len(r.Tools) != 0 || len(r.Messages) != 2 {
			t.Fatal("resolver must have no tools or history")
		}
		return &model.Response{Message: schema.NewTextMessage(proto, schema.RoleAssistant, reply)}, nil
	}}
	d := New(nil, nil, nil, WithGoals(store), WithLLM(caller, "test"), WithWriteTreeEnabled(true))
	turn := func(input, result string, fn func(context.Context, goal.Scope)) {
		t.Helper()
		reply = result
		err := d.turns.Within(t.Context(), &schema.RunRequest{SessionID: "s", Messages: []schema.Message{schema.NewUserMessage(proto, input)}}, false, func(ctx context.Context, p sessionturn.Prepared) error {
			fn(ctx, p.Scope)
			return nil
		})
		if err != nil {
			t.Fatal(input, err)
		}
	}
	var a, b string
	turn("查延迟，只读", `{"work":true,"changes":[{"op":"create","title":"延迟","read_only":true,"constraints":["只读"]}]}`, func(_ context.Context, s goal.Scope) {
		a = s.Selected.ID
		if !s.ReadOnly() {
			t.Fatal("write allowed")
		}
	})
	turn("P95 是什么", `{}`, func(_ context.Context, s goal.Scope) {
		if s.Tree.Version != 1 || s.Selected.ID != a || !s.Inspect {
			t.Fatal(s)
		}
	})
	turn("再写说明", `{"work":true,"changes":[{"op":"create","title":"说明","select":true}]}`, func(ctx context.Context, s goal.Scope) {
		b = s.Selected.ID
		if !strings.Contains(goal.WorkingSet(s.Tree, 1024), a) {
			t.Fatal("other goal lost")
		}
		plan := &Plan{Goal: "new plan", Steps: []PlanStep{{ID: "x", Description: "write"}}}
		var bound *schema.RunRequest
		err := d.turns.Within(ctx, &schema.RunRequest{}, true, func(ctx context.Context, p sessionturn.Prepared) error {
			var err error
			bound, err = d.bindPlan(ctx, plan, p)
			return err
		})
		if err != nil || bound.SessionID != "s" {
			t.Fatal(bound, err)
		}
		tr, _ := store.GetTree(ctx, "s")
		if tr.Focus().ID != b || len(tr.Nodes[b].Children) != 1 || len(tr.Nodes[a].Children) != 0 {
			t.Fatal(tr)
		}
	})
	turn("看下延迟进度", fmt.Sprintf(`{"inspect":%q}`, a), func(_ context.Context, s goal.Scope) {
		if s.Selected.ID != a || s.Tree.Focus().ID != b || !s.ReadOnly() {
			t.Fatal(s)
		}
	})
	turn("说明先放着，延迟只查数据库", fmt.Sprintf(`{"work":true,"changes":[{"op":"pause","id":%q},{"op":"refine","id":%q,"objective":"数据库","select":true}]}`, b, a), func(_ context.Context, s goal.Scope) {
		if s.Selected.Revision != 2 || !s.ReadOnly() || s.Tree.Nodes[b].Status != tree.StatusPaused {
			t.Fatal(s)
		}
	})
	turn("延迟不用查了，继续说明", fmt.Sprintf(`{"work":true,"changes":[{"op":"cancel","id":%q},{"op":"resume","id":%q}]}`, a, b), func(_ context.Context, s goal.Scope) {
		if s.Selected.ID != b || s.Tree.Nodes[a].Status != tree.StatusCancelled {
			t.Fatal(s)
		}
	})
	reply = fmt.Sprintf(`{"changes":[{"op":"cancel","id":%q}]}`, b)
	if _, err := d.Run(t.Context(), &schema.RunRequest{SessionID: "s", Messages: []schema.Message{schema.NewUserMessage(proto, "hi")}}); !errors.Is(err, tree.ErrTransition) {
		t.Fatal(err)
	}
}

func TestGoalRequestIsolatesOneShotCalls(t *testing.T) {
	d := New(nil, nil, nil, WithGoals(tree.NewMapTreeStore()))
	original := &schema.RunRequest{Messages: []schema.Message{schema.NewUserMessage(schema.ProtocolOpenAIChat, "继续")}}
	ids := map[string]bool{}
	for range 2 {
		err := d.turns.Within(t.Context(), original, false, func(ctx context.Context, p sessionturn.Prepared) error {
			id := p.Request.SessionID
			if id == "" || ids[id] || original.SessionID != "" {
				t.Fatal("expected independent request")
			}
			ids[id] = true
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestPlanRejectsUnboundAndCrossSession(t *testing.T) {
	store := tree.NewMapTreeStore()
	_, err := store.Apply(t.Context(), "s", tree.Batch{RequestID: "seed", Changes: []tree.Change{{Op: "create", Title: "A"}}})
	if err != nil {
		t.Fatal(err)
	}
	d := New(nil, nil, nil, WithGoals(store), WithWriteTreeEnabled(true))
	plan := &Plan{Goal: "plan", Steps: []PlanStep{{ID: "x", Description: "work"}}}
	tr, _ := store.GetTree(t.Context(), "s")
	check := func(ctx context.Context, id string) {
		t.Helper()
		if _, err := d.RunPlan(ctx, plan, &schema.RunRequest{SessionID: id}); !errors.Is(err, tree.ErrConflict) {
			t.Errorf("plan should fail before dispatch: %v", err)
		}
	}
	check(goal.WithScope(t.Context(), goal.Scope{Tree: tr, Selected: tr.Focus()}), "s")
	err = d.turns.Within(t.Context(), &schema.RunRequest{SessionID: "s", Messages: []schema.Message{schema.NewUserMessage(schema.ProtocolOpenAIChat, "继续")}}, false, func(ctx context.Context, p sessionturn.Prepared) error {
		check(ctx, "other")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	after, _ := store.GetTree(t.Context(), "s")
	if after.Version != tr.Version {
		t.Fatal("plan committed outside binding")
	}
}
