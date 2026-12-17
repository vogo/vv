package compaction

import (
	"context"
	"encoding/json"
	"maps"

	"github.com/vogo/vage/session/goal"
	"github.com/vogo/vage/session/tree"
)

// Failure and no gain retain the original coverage but remember the attempt.
// A snapshot error takes precedence because even that metadata was not saved.
func (c *Coordinator) commit(ctx context.Context, t *tree.SessionTree, v *view, p plan, result execution) (Report, error) {
	r := p.report
	if p.event == 0 && len(p.groups) == 0 {
		return r, nil
	}
	next := v.state
	if p.event != 0 {
		next.Seen = p.event
	}
	if p.fingerprint != "" {
		next.Failed = p.fingerprint
	}
	covered := v.covered
	if result.notes != nil {
		trial := next
		trial.Notes = result.notes
		proposed := maps.Clone(v.covered)
		for _, e := range p.candidates {
			proposed[e.Key] = true
		}
		candidate := view{entries: v.entries, covered: proposed, state: trial}
		after, _, _ := candidate.measure(t)
		if after < r.Before {
			next = trial
			next.LastSuccess = v.entries[len(v.entries)-1].Key
			next.PriorEnd = ""
			if r.Reason != "manual" && len(v.entries) > 1 {
				next.PriorEnd = v.entries[len(v.entries)-2].Key
			}
			next.Failed = ""
			covered = proposed
			r.After, r.Result, r.Covered = after, "committed", len(p.candidates)
		} else {
			r.Result = "no_gain"
		}
	}
	current, err := goal.Read(ctx, c.goals, t.SessionID)
	if err != nil {
		return r, err
	}
	if current.Version != t.Version {
		return r, tree.ErrConflict
	}
	next.TreeVersion = t.Version
	snap := v.snap
	snap.Data, err = json.Marshal(next)
	if err != nil {
		return r, err
	}
	if err = c.archive.CommitSnapshot(ctx, snap); err != nil {
		return r, err
	}
	snap.Generation++
	v.state, v.covered, v.snap = next, covered, snap
	return r, result.failure
}
