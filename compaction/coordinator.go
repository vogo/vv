package compaction

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	model "github.com/vogo/largemodel/model"
	"github.com/vogo/largemodel/schema"
	vctx "github.com/vogo/vage/context"
	"github.com/vogo/vage/memory"
	"github.com/vogo/vage/session/goal"
	"github.com/vogo/vage/session/tree"
	"github.com/vogo/vv/configs"
	"github.com/vogo/vv/sessionlogs"
)

type Coordinator struct {
	archive      Archive
	goals        tree.GoalStore
	llm          model.Caller
	model        string
	window, keep int
	policy       memory.CompactionPolicy
}

func New(a Archive, g tree.GoalStore, llm model.Caller, name string, c configs.ContextConfig) *Coordinator {
	early, delta := 0.5, 0.1
	if c.GoalCompactionRatio != nil {
		early = *c.GoalCompactionRatio
	}
	if c.MinCompactionDeltaRatio != nil {
		delta = *c.MinCompactionDeltaRatio
	}
	window := c.ModelMaxContextTokens
	if window == 0 {
		window = 128000
	}
	return &Coordinator{archive: a, goals: g, llm: llm, model: name, window: window, keep: c.ProtectedTurns, policy: memory.NewCompactionPolicy(window, c.EffectiveCompressionThreshold(), early, delta)}
}

type Report struct {
	Reason, Result                                      string
	PromptTokens, CompletionTokens                      int
	Before, After, Delta, Calls, Input, Output, Covered int
}
type view struct {
	entries []sessionlogs.Entry
	covered map[string]bool
	state   state
	snap    sessionlogs.Snapshot
}
type (
	viewKey     struct{}
	observerKey struct{}
)

// WithObserver reports only counters and decision codes for this request.
func WithObserver(ctx context.Context, observe func(Report)) context.Context {
	return context.WithValue(ctx, observerKey{}, observe)
}

func (c *Coordinator) read(ctx context.Context, id string) (*view, error) {
	entries, err := c.archive.History(ctx, id)
	if err != nil {
		return nil, err
	}
	snap, err := c.archive.ReadSnapshot(id)
	if err != nil {
		return nil, err
	}
	s, covered, err := load(snap, entries)
	if err != nil {
		slog.Warn("compaction: rebuilding invalid projection")
		s, covered, _ = load(sessionlogs.Snapshot{}, entries)
	}
	return &view{entries, covered, s, snap}, nil
}

func (v *view) measure(t *tree.SessionTree) (int, int, []sessionlogs.Entry) {
	h, d := 0, 0
	var raw []sessionlogs.Entry
	for _, e := range v.entries {
		n := tokens(e.Message)
		d += n
		if e.Key == v.state.LastSuccess {
			d = 0
		}
		if !v.covered[e.Key] {
			raw = append(raw, e)
			h += n
		}
	}
	for _, note := range v.state.Notes {
		if n := t.Nodes[note.Goal]; note.Goal == "" || n != nil && n.Revision == note.Revision && n.Status != tree.StatusDone && n.Status != tree.StatusCancelled && n.Status != tree.StatusSuperseded {
			h += factTokens(note.Facts)
		}
	}
	return h, d, raw
}

func (c *Coordinator) apply(ctx context.Context, t *tree.SessionTree, v *view, force string, inspect bool) (r Report, err error) {
	start := time.Now()
	var raw []sessionlogs.Entry
	r.Before, r.Delta, raw = v.measure(t)
	r.After = r.Before
	event := !inspect && t.LastCompactionEventVersion > v.state.Seen
	r.Reason = force
	if force == "" {
		r.Reason = c.policy.Reason(r.Before, r.Delta, event)
	}
	if r.Before > c.window*9/10 && r.Reason != "manual" {
		r.Reason = "emergency"
	}
	r.Result = "skipped"
	j := job{Coordinator: c}
	defer func() {
		r.Calls, r.Input, r.Output = j.calls, j.input, j.output
		r.PromptTokens, r.CompletionTokens = j.actualInput, j.actualOutput
		if err != nil {
			r.Result = "failed"
			r.Covered = 0
			r.After = r.Before
		}
		slog.InfoContext(ctx, "goal compaction", "reason", r.Reason, "result", r.Result, "before", r.Before, "after", r.After,
			"delta", r.Delta, "threshold", c.policy.Normal, "early", c.policy.Early, "min_delta", c.policy.Delta,
			"calls", r.Calls, "estimated_input", r.Input, "estimated_output", r.Output, "prompt_tokens", r.PromptTokens,
			"completion_tokens", r.CompletionTokens, "covered", r.Covered, "elapsed_ms", time.Since(start).Milliseconds())
		if observe, ok := ctx.Value(observerKey{}).(func(Report)); ok && observe != nil {
			observe(r)
		}
	}()
	next := v.state
	if event {
		next.Seen = t.LastCompactionEventVersion
	}
	if inspect && force == "" && r.Reason == "" {
		r.Reason = "inspect"
		return r, nil
	}
	if r.Reason == "" && !event {
		return r, nil
	}
	keep := c.keep
	if r.Reason == "emergency" {
		keep = min(1, keep)
	}
	ms := make([]schema.Message, len(raw))
	for i, e := range raw {
		ms[i] = e.Message
	}
	_, end := memory.CompactionRange(ms, keep)
	// Keep excess groups verbatim for a later job rather than scheduling an
	// unbounded number of model calls on a highly fragmented session.
	distinct := map[string]bool{}
	for i, e := range raw[:end] {
		distinct[group(e.Goal, e.Revision)] = true
		if len(distinct) > 24 {
			end = i
			break
		}
	}
	candidates := raw[:end]
	var failure error
	if r.Reason != "" && len(candidates) > 0 {
		hash := sha256.New()
		groups := map[string][]sessionlogs.Entry{}
		for _, e := range candidates {
			key := group(e.Goal, e.Revision)
			_, _ = fmt.Fprintln(hash, key, e.Key)
			groups[key] = append(groups[key], e)
		}
		fingerprint := fmt.Sprintf("%x/%d/%s", hash.Sum(nil), c.window, c.model)
		if force == "" && next.Failed == fingerprint && !event {
			return r, nil
		}
		if force != "" || next.Failed != fingerprint {
			next.Failed = fingerprint
			trial := next
			trial.Notes = maps.Clone(next.Notes)
			jobCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			defer cancel()
			for _, key := range slices.Sorted(maps.Keys(groups)) {
				entries := groups[key]
				n := trial.Notes[key]
				n.Goal = entries[0].Goal
				n.Revision = entries[0].Revision
				trial.Notes[key], failure = j.summarize(jobCtx, n, entries)
				if failure != nil {
					break
				}
			}
			if failure == nil {
				trial.LastSuccess = v.entries[len(v.entries)-1].Key
				trial.PriorEnd = ""
				if force != "manual" && len(v.entries) > 1 {
					trial.PriorEnd = v.entries[len(v.entries)-2].Key
				}
				trial.Failed = ""
				covered := maps.Clone(v.covered)
				for _, e := range candidates {
					covered[e.Key] = true
				}
				candidate := view{entries: v.entries, covered: covered, state: trial}
				after, _, _ := candidate.measure(t)
				if after < r.Before {
					next = trial
					r.After = after
					r.Result = "committed"
					r.Covered = len(candidates)
				} else {
					r.Result = "no_gain"
				}
			}
		}
	}
	if !event && r.Result == "skipped" && next.Failed == v.state.Failed && failure == nil {
		return r, nil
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
	if r.Result == "committed" {
		for _, e := range candidates {
			v.covered[e.Key] = true
		}
	}
	v.state = next
	snap.Generation++
	v.snap = snap
	return r, failure
}

func (c *Coordinator) Manual(ctx context.Context, id string) (Report, error) {
	ctx, release, err := c.goals.Lease(ctx, id)
	if err != nil {
		return Report{}, err
	}
	defer release()
	t, err := goal.Read(ctx, c.goals, id)
	if err != nil {
		return Report{}, err
	}
	v, err := c.read(ctx, id)
	if err != nil {
		return Report{}, err
	}
	return c.apply(ctx, t, v, "manual", false)
}

// Prepare runs under the dispatcher's existing goal lease, before the first
// Primary call. It never reassigns earlier turns to the new focus.
func (c *Coordinator) Prepare(ctx context.Context, req *schema.RunRequest, changes []string) (context.Context, *schema.RunRequest, error) {
	scope, ok := goal.FromContext(ctx)
	if !ok || scope.Tree == nil || req == nil || req.SessionID != scope.Tree.SessionID || len(req.Messages) == 0 {
		return ctx, nil, tree.ErrInvalidArgument
	}
	t := scope.Tree
	turn := sessionlogs.Turn{ID: rand.Text(), Changes: changes}
	if scope.Selected != nil {
		turn.Goal = scope.Selected.ID
		turn.Revision = scope.Selected.Revision
	}
	ctx = sessionlogs.WithTurn(context.WithValue(ctx, turnKey{}, turn), turn)
	cp := *req
	last := req.Messages[len(req.Messages)-1]
	cp.Messages = []schema.Message{last}
	ctx = vctx.WithGoalHistory(ctx, turn.Goal, turn.Revision, "")
	if len(req.Messages) > 1 {
		// Caller-owned prefixes cannot be safely reconciled with the durable cursor.
		var quoted []material
		for i, m := range req.Messages[:len(req.Messages)-1] {
			if m.Role() != schema.RoleSystem && m.Text() != "" {
				quoted = append(quoted, material{Source: i + 1, Role: m.Role(), Text: redact(m.Text())})
			}
		}
		data, _ := json.Marshal(map[string]any{"unattributed_history": quoted})
		return vctx.WithGoalHistory(ctx, turn.Goal, turn.Revision, string(data)), &cp, nil
	}
	v, err := c.read(ctx, t.SessionID)
	if err != nil {
		slog.Warn("compaction: transcript unavailable, using current request only")
		ctx = vctx.WithGoalHistory(ctx, turn.Goal, turn.Revision, `{"history_unavailable":true}`)
		return ctx, &cp, nil
	}
	pending, err := sessionlogs.Pending(turn, last)
	if err != nil {
		return ctx, nil, err
	}
	v.entries = append(v.entries, pending)
	if _, err = c.apply(ctx, t, v, "", scope.Inspect && len(changes) == 0); err != nil {
		if ctx.Err() != nil {
			return ctx, nil, ctx.Err()
		}
		current, readErr := goal.Read(ctx, c.goals, t.SessionID)
		if readErr != nil || current.Version != t.Version || errors.Is(err, tree.ErrConflict) {
			return ctx, nil, tree.ErrConflict
		}
		slog.Warn("compaction: original history retained")
	}
	ctx = context.WithValue(ctx, viewKey{}, v)
	ctx = vctx.WithGoalHistory(ctx, turn.Goal, turn.Revision, v.project(scope))
	var ms []schema.Message
	for _, e := range v.entries[:len(v.entries)-1] {
		if !v.covered[e.Key] && e.Goal == turn.Goal && e.Revision == turn.Revision && e.Message.Protocol() == last.Protocol() && e.ID != "legacy" {
			ms = append(ms, e.Message)
		}
	}
	cp.Messages = append(ms, last)
	return ctx, &cp, nil
}
