package dispatches

import (
	"context"
	"crypto/rand"

	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/session/goal"
	"github.com/vogo/vage/session/tree"
	"github.com/vogo/vv/internal/sessionturn"
)

func WithGoals(s tree.GoalStore) Option { return func(d *Dispatcher) { d.goals = s } }

func (d *Dispatcher) bindPlan(ctx context.Context, plan *Plan, p sessionturn.Prepared) (*schema.RunRequest, error) {
	req, auth := p.Request, p.Authority
	if req == nil || !auth.CanCreatePlan() || plan == nil || len(plan.Steps) == 0 {
		return nil, tree.ErrTransition
	}
	cp := *req
	cp.SessionID = auth.SessionID
	if !d.writeTree {
		return &cp, nil
	}

	change := tree.Change{Op: "plan", ID: auth.GoalID, Revision: auth.Revision, Title: truncateBytes(planTitle(plan), maxTreeTitleBytes)}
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
