package setup

import (
	"context"
	"crypto/rand"
	"encoding/json"

	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/session/goal"
	"github.com/vogo/vage/session/tree"
	"github.com/vogo/vage/tool"
	"github.com/vogo/vv/compaction"
	"github.com/vogo/vv/internal/goalintent"
	"github.com/vogo/vv/internal/sessionturn"
)

// The default for a missing or inspect-only binding is deliberately narrow.
type goalRegistry struct {
	tool.ToolRegistry
	store tree.GoalStore
}

func (g goalRegistry) Execute(ctx context.Context, name, args string) (schema.ToolResult, error) {
	ctx, effect := tool.BindEffect(ctx, g.ToolRegistry, name)
	if effect != tool.EffectRead {
		auth, leave, err := sessionturn.JoinTool(ctx, g.store)
		if err != nil {
			return schema.ErrorResult("", "missing live goal turn"), nil
		}
		defer leave()
		if !auth.Allows(effect) {
			return schema.ErrorResult("", "no writable active goal for this turn"), nil
		}
	}
	return g.ToolRegistry.Execute(ctx, name, args)
}

func registerGoals(reg tool.ToolRegistry, s tree.GoalStore) error {
	if err := compaction.RegisterLookup(reg); err != nil {
		return err
	}
	list := schema.ToolDef{
		Name: "goal_list", Source: schema.ToolSourceLocal,
		Description: "List persistent session goals. Inspecting does not switch focus.",
		Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
	}
	if err := tool.RegisterWithEffect(reg, list, func(ctx context.Context, _, _ string) (schema.ToolResult, error) {
		scope, ok := goal.FromContext(ctx)
		if !ok {
			return schema.ErrorResult("", "missing goal scope"), nil
		}
		data, err := json.Marshal(goal.List(scope.Tree))
		return schema.TextResult("", string(data)), err
	}, tool.EffectRead); err != nil {
		return err
	}
	fields := map[string]any{
		"op": map[string]any{"type": "string", "enum": []string{"progress", "evidence", "task", "cursor", "add_task"}},
	}
	for _, key := range []string{"id", "title", "reason", "criterion", "ref", "status"} {
		fields[key] = map[string]string{"type": "string"}
	}
	progress := schema.ToolDef{
		Name: "goal_progress", Source: schema.ToolSourceLocal,
		Description: "Create a subtask (add_task with title), record next action (reason), evidence (criterion and ref), task status (id and status), or cursor (id) for the selected goal only. Cannot change goal scope or complete it.",
		Parameters:  map[string]any{"type": "object", "required": []string{"op"}, "properties": fields, "additionalProperties": false},
	}
	return tool.RegisterWithEffect(reg, progress, func(ctx context.Context, _, args string) (schema.ToolResult, error) {
		auth, leave, err := sessionturn.JoinTool(ctx, s)
		if err != nil {
			return schema.ErrorResult("", "missing live goal turn"), nil
		}
		defer leave()
		if !auth.CanRecordProgress() {
			return schema.ErrorResult("", "missing active goal"), nil
		}
		c, err := goalintent.Progress([]byte(args))
		if err != nil {
			return schema.ErrorResult("", "bad arguments"), nil
		}
		switch c.Op {
		case "progress", "evidence", "add_task":
			c.ID = auth.GoalID
		case "task", "cursor":
			if c.ID == "" {
				return schema.ErrorResult("", "wrong goal"), nil
			}
		default:
			return schema.ErrorResult("", "unsupported progress operation"), nil
		}
		c.Revision = auth.Revision
		id := auth.SessionID
		t, err := goal.Read(ctx, s, id)
		if err != nil {
			return schema.ErrorResult("", "cannot read goal"), nil
		}
		if t.Owner(c.ID) == nil || t.Owner(c.ID).ID != auth.GoalID {
			return schema.ErrorResult("", "wrong goal"), nil
		}
		receipt, err := s.Apply(ctx, id, tree.Batch{Expected: t.Version, RequestID: rand.Text(), Changes: []tree.Change{c}})
		if err != nil {
			return schema.ErrorResult("", err.Error()), nil
		}
		return schema.TextResult("", "recorded "+receipt.ID), nil
	}, tool.EffectProgress)
}

func (g goalRegistry) BindEffect(ctx context.Context, name string) (context.Context, tool.Effect) {
	return tool.BindEffect(ctx, g.ToolRegistry, name)
}

func (g goalRegistry) RegisterWithEffect(def schema.ToolDef, h tool.ToolHandler, effect tool.Effect) error {
	return tool.RegisterWithEffect(g.ToolRegistry, def, h, effect)
}
