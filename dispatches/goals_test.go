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
	d := Dispatcher{goals: store, llm: caller, writeTree: true}
	turn := func(input, result string, fn func(context.Context, goal.Scope)) {
		t.Helper()
		reply = result
		ctx, done, err := d.goalTurn(t.Context(), &schema.RunRequest{SessionID: "s", Messages: []schema.Message{schema.NewUserMessage(proto, input)}})
		if err != nil {
			t.Fatal(input, err)
		}
		defer done()
		s, ok := goal.FromContext(ctx)
		if !ok {
			t.Fatal("missing scope")
		}
		fn(ctx, s)
	}
	var a, b string
	turn("查延迟，只读", `{"work":true,"changes":[{"op":"create","title":"latency","read_only":true,"constraints":["只读"]}]}`, func(_ context.Context, s goal.Scope) {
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
	turn("再写说明", `{"work":true,"changes":[{"op":"create","title":"notes","select":true}]}`, func(ctx context.Context, s goal.Scope) {
		b = s.Selected.ID
		if !strings.Contains(goal.WorkingSet(s.Tree, 1024), a) {
			t.Fatal("other goal lost")
		}
		plan := &Plan{Goal: "new plan", Steps: []PlanStep{{ID: "x", Description: "write"}}}
		bound, err := d.bindPlan(ctx, plan, &schema.RunRequest{})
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
	turn("说明先放着，只查数据库", fmt.Sprintf(`{"work":true,"changes":[{"op":"pause","id":%q},{"op":"refine","id":%q,"objective":"DB","select":true}]}`, b, a), func(_ context.Context, s goal.Scope) {
		if s.Selected.Revision != 2 || !s.ReadOnly() || s.Tree.Nodes[b].Status != tree.StatusPaused {
			t.Fatal(s)
		}
	})
	turn("性能不用查了，继续说明", fmt.Sprintf(`{"work":true,"changes":[{"op":"cancel","id":%q},{"op":"resume","id":%q}]}`, a, b), func(_ context.Context, s goal.Scope) {
		if s.Selected.ID != b || s.Tree.Nodes[a].Status != tree.StatusCancelled {
			t.Fatal(s)
		}
	})
	reply = fmt.Sprintf(`{"changes":[{"op":"cancel","id":%q}]}`, b)
	if _, _, err := d.goalTurn(t.Context(), &schema.RunRequest{SessionID: "s", Messages: []schema.Message{schema.NewUserMessage(proto, "hi")}}); !errors.Is(err, tree.ErrTransition) {
		t.Fatal(err)
	}
}

func TestGoalRequestIsolatesOneShotCalls(t *testing.T) {
	d := Dispatcher{goals: tree.NewMapTreeStore()}
	original := &schema.RunRequest{}
	a, b := d.goalRequest(original), d.goalRequest(original)
	if a.SessionID == "" || a.SessionID == b.SessionID || original.SessionID != "" {
		t.Fatal("expected separate generated session IDs without changing input")
	}
	if d.goalRequest(a) != a {
		t.Fatal("explicit session ID should be reused")
	}
}
