package compaction

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	model "github.com/vogo/largemodel/model"
	"github.com/vogo/vage/memory"
	"github.com/vogo/vage/session/tree"
	"github.com/vogo/vv/configs"
	"github.com/vogo/vv/sessionlogs"
)

func stageView(n int) *view {
	v := &view{snap: sessionlogs.Snapshot{Session: "s"}, covered: map[string]bool{}, state: state{Format: 1, Notes: map[string]note{}}}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("g%02d", i)
		turn := sessionlogs.Turn{ID: id, Goal: id, Revision: 1}
		v.entries = append(
			v.entries,
			sessionlogs.Entry{Turn: turn, Key: id + "/0", Message: user(id)},
			sessionlogs.Entry{Turn: turn, Key: id + "/1", Message: assistant(strings.Repeat("x", 500))},
		)
	}
	return v
}

func TestPlannerBoundaries(t *testing.T) {
	tr := &tree.SessionTree{LastCompactionEventVersion: 3}
	v := stageView(26)
	p := planner{window: 128000, policy: memory.CompactionPolicy{Normal: 1}}
	first := p.plan(tr, v, "", false)
	if len(first.groups) != 24 || len(first.candidates) != 48 || first.event != 3 || first.report.Reason != "normal" || first.fingerprint == "" {
		t.Fatal("wrong candidate range")
	}
	v.state.Failed = first.fingerprint
	if retry := p.plan(tr, v, "", false); retry.event != 3 || len(retry.groups) != 0 {
		t.Fatal("duplicate failure must only consume event")
	}
	if manual := p.plan(tr, v, "manual", false); manual.fingerprint != first.fingerprint || len(manual.groups) != 24 {
		t.Fatal("manual retry blocked")
	}
	if v.state.Seen != 0 || len(v.covered) != 0 || len(v.entries) != 52 {
		t.Fatal("planner changed its input")
	}
	p.keep = 2
	p.window = 100
	v = stageView(3)
	if emergency := p.plan(tr, v, "", true); emergency.event != 0 || emergency.report.Reason != "emergency" || len(emergency.candidates) != 4 {
		t.Fatal("emergency must protect one turn and leave inspect events pending")
	}
	if manual := p.plan(tr, v, "manual", false); manual.report.Reason != "manual" || len(manual.candidates) != 2 {
		t.Fatal("manual must respect configured protection")
	}
}

func TestExecutionDiscardsPartialGroups(t *testing.T) {
	v := stageView(2)
	// Transcript order differs from deterministic model call order.
	v.entries[0], v.entries[2] = v.entries[2], v.entries[0]
	v.entries[1], v.entries[3] = v.entries[3], v.entries[1]
	p := planner{window: 4096}.plan(&tree.SessionTree{}, v, "manual", false)
	failure := errors.New("second group unavailable")
	calls := 0
	j := job{window: 4096, llm: &model.CallerFunc{Proto: proto, Chat: func(ctx context.Context, r *model.Request) (*model.Response, error) {
		if _, ok := ctx.Deadline(); !ok || !strings.Contains(r.Messages[1].Text(), fmt.Sprintf("g%02d", calls)) {
			t.Fatal("missing deadline or wrong order")
		}
		calls++
		if calls == 2 {
			return nil, failure
		}
		return &model.Response{Message: assistant(`[{"kind":"outcome","text":"ok","sources":[2]}]`)}, nil
	}}}
	result := j.execute(t.Context(), p, v.state.Notes)
	if !errors.Is(result.failure, failure) || result.notes != nil || len(v.state.Notes) != 0 || j.calls != 2 || j.output == 0 {
		t.Fatal(result, j.calls)
	}
}

func TestCommitEventWithoutRetry(t *testing.T) {
	s := tree.NewMapTreeStore()
	tr := change(t, s, tree.Change{Op: "create", Title: "A"})
	tr = change(t, s, tree.Change{Op: "pause", ID: tr.Focus().ID})
	v := stageView(1)
	c := New(NewLocalArchive("primary"), s, nil, "m", configs.ContextConfig{ModelMaxContextTokens: 4096})
	c.policy.Normal = 1
	v.state.Failed = c.plan(tr, v, "", false).fingerprint
	for _, inspect := range []bool{true, false, false} {
		r, err := c.apply(t.Context(), tr, v, "", inspect)
		if err != nil || r.Result != "skipped" || r.Calls != 0 {
			t.Fatal(r, err)
		}
		if inspect && v.snap.Generation != 0 {
			t.Fatal("inspect consumed event")
		}
	}
	if v.snap.Generation != 1 || v.state.Seen != tr.Version || v.state.Failed == "" || len(v.covered) != 0 {
		t.Fatal(v.state, v.snap.Generation)
	}
}

func TestCommitConflictPreservesViewAndReportsUsage(t *testing.T) {
	s := tree.NewMapTreeStore()
	tr := change(t, s, tree.Change{Op: "create", Title: "A"})
	a := NewLocalArchive("primary")
	v := stageView(1)
	for i := range v.entries {
		v.entries[i].Goal = tr.Focus().ID
	}
	if err := a.CommitSnapshot(t.Context(), v.snap); err != nil {
		t.Fatal(err)
	}
	llm := &model.CallerFunc{Proto: proto, Chat: func(context.Context, *model.Request) (*model.Response, error) {
		return &model.Response{Message: assistant(`[{"kind":"outcome","text":"ok","sources":[1]}]`)}, nil
	}}
	c := New(a, s, llm, "m", configs.ContextConfig{ModelMaxContextTokens: 4096})
	var reports []Report
	ctx := WithObserver(t.Context(), func(r Report) { reports = append(reports, r) })
	r, err := c.apply(ctx, tr, v, "manual", false)
	if err == nil || r.Result != "failed" || r.After != r.Before || r.Covered != 0 || r.Calls != 1 || r.Input == 0 || len(reports) != 1 || reports[0] != r {
		t.Fatal(r, err, reports)
	}
	if len(v.covered) != 0 || len(v.state.Notes) != 0 || v.state.LastSuccess != "" || v.state.Failed != "" || v.snap.Generation != 0 {
		t.Fatal("published before snapshot CAS")
	}
}
