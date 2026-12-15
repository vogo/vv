package dispatches

import (
	"context"
	"crypto/rand"

	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/session/goal"
	"github.com/vogo/vage/session/tree"
)

func WithGoals(s tree.GoalStore) Option { return func(d *Dispatcher) { d.goals = s } }

func (d *Dispatcher) bindPlan(ctx context.Context, plan *Plan, req *schema.RunRequest) (*schema.RunRequest, error) {
	scope, ok := goal.FromContext(ctx)
	if !ok || req == nil || scope.ReadOnly() || plan == nil || len(plan.Steps) == 0 {
		return nil, tree.ErrTransition
	}
	cp := *req
	cp.SessionID = scope.Tree.SessionID
	if !d.writeTree {
		return &cp, nil
	}
	g := scope.Selected
	change := tree.Change{Op: "plan", ID: g.ID, Revision: g.Revision, Title: truncateBytes(planTitle(plan), maxTreeTitleBytes)}
	for _, s := range plan.Steps {
		change.Steps = append(change.Steps, tree.Step{ID: s.ID, Title: truncateBytes(stepTitle(s), maxTreeTitleBytes), Summary: truncateBytes(s.Description, maxTreeSummaryBytes), Agent: s.Agent})
	}
	key, _ := req.Metadata["request_id"].(string)
	if key == "" {
		key = rand.Text()
	}
	current, err := goal.Read(ctx, d.goals, cp.SessionID)
	if err != nil {
		return nil, err
	}
	_, err = d.goals.Apply(ctx, cp.SessionID, tree.Batch{Expected: current.Version, RequestID: "plan-" + key, Changes: []tree.Change{change}})
	return &cp, err
}
