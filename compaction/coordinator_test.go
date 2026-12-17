package compaction

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	model "github.com/vogo/largemodel/model"
	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/checkpoint"
	vctx "github.com/vogo/vage/context"
	"github.com/vogo/vage/session/goal"
	"github.com/vogo/vage/session/tree"
	"github.com/vogo/vage/tool"
	"github.com/vogo/vv/configs"
	"github.com/vogo/vv/sessionlogs"
)

const proto = schema.ProtocolOpenAIChat

func user(s string) schema.Message      { return schema.NewUserMessage(proto, s) }
func assistant(s string) schema.Message { return schema.NewTextMessage(proto, schema.RoleAssistant, s) }

func change(t *testing.T, s tree.GoalStore, changes ...tree.Change) *tree.SessionTree {
	t.Helper()
	tr, err := goal.Read(t.Context(), s, "s")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Apply(t.Context(), "s", tree.Batch{Expected: tr.Version, RequestID: fmt.Sprint(tr.Version), Changes: changes})
	if err != nil {
		t.Fatal(err)
	}
	tr, err = goal.Read(t.Context(), s, "s")
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func TestTurnArchiveRecovery(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	open := func() *sessionlogs.Store {
		s, err := sessionlogs.New(dir)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	goals := tree.NewMapTreeStore()
	tr := change(t, goals, tree.Change{Op: "create", Title: "A"})
	a := tr.Focus().ID
	calls := 0
	caller := &model.CallerFunc{Proto: proto, Chat: func(_ context.Context, r *model.Request) (*model.Response, error) {
		calls++
		if len(r.Tools) > 0 || !strings.Contains(r.Messages[1].Text(), "golden") {
			t.Fatal("wrong group")
		}
		return &model.Response{Message: assistant(`[{"kind":"outcome","text":"pgvector","sources":[2]}]`)}, nil
	}}
	cfg := configs.ContextConfig{ModelMaxContextTokens: 4096, ProtectedTurns: 1}
	coord := New(s, goals, caller, "m", cfg)
	run := func(input, output string) string {
		scope := goal.Scope{Tree: tr, Selected: tr.Focus()}
		c, req, err := coord.Prepare(goal.WithScope(ctx, scope), &schema.RunRequest{SessionID: "s", Messages: []schema.Message{user(input)}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		v := c.Value(viewKey{}).(*view)
		if req.Messages[len(req.Messages)-1].Text() != input {
			t.Fatal("lost latest")
		}
		if err = s.Save(c, &checkpoint.Checkpoint{SessionID: "s", Final: true, Messages: append(req.Messages, assistant(output))}); err != nil {
			t.Fatal(err)
		}
		return v.project(scope)
	}
	run("A", strings.Repeat("x", 6400)+"golden")
	run("again", "fine")
	if calls != 0 {
		t.Fatal(calls)
	}
	tr = change(t, goals, tree.Change{Op: "complete", ID: a, Approved: true}, tree.Change{Op: "create", Title: "B", Objective: "use goal://" + a + "/1", Select: true})
	if text := run("B", "B result"); !strings.Contains(text, "pgvector") || !strings.Contains(text, "approved_by_user") {
		t.Fatal(text)
	}
	if calls != 1 {
		t.Fatal(calls)
	}
	s = open()
	coord = New(s, goals, caller, "m", cfg)
	v, err := coord.read(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	_, delta, raw := v.measure(tr)
	if len(v.entries) != 6 || len(raw) != 4 || delta != tokens(assistant("B result")) || v.state.Seen != tr.Version {
		t.Fatalf("entries=%d raw=%d D=%d state=%+v", len(v.entries), len(raw), delta, v.state)
	}
	reg := tool.NewRegistry()
	if err = RegisterLookup(reg); err != nil {
		t.Fatal(err)
	}
	scope := goal.Scope{Tree: tr, Selected: tr.Focus(), Inspect: true}
	qctx := context.WithValue(goal.WithScope(ctx, scope), viewKey{}, v)
	res, err := reg.Execute(qctx, "goal_get", fmt.Sprintf(`{"id":%q}`, a))
	if err != nil || !strings.Contains(res.Text(), "pgvector") || tr.Focus().ID == a {
		t.Fatal(res, err)
	}
	b := tr.Focus().ID
	tr = change(t, goals, tree.Change{Op: "refine", ID: b, Objective: "new"})
	text := run("continue", "answer")
	if text != "" || calls != 1 {
		t.Fatal(text, calls)
	}
	if err = s.Delete(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	snap, err := s.ReadSnapshot("s")
	if err != nil || snap.Generation != 0 {
		t.Fatal(snap, err)
	}
}

func TestFailuresAndManual(t *testing.T) {
	ctx := t.Context()
	a := NewLocalArchive("primary")
	g := tree.NewMapTreeStore()
	tr := change(t, g, tree.Change{Op: "create", Title: "A"})
	calls := 0
	llm := &model.CallerFunc{Proto: proto, Chat: func(_ context.Context, r *model.Request) (*model.Response, error) {
		calls++
		switch calls {
		case 1:
			return nil, errors.New("service unavailable")
		case 2:
			return &model.Response{Message: assistant(`[{"kind":"outcome","text":"bad","sources":[999]}]`)}, nil
		}
		return &model.Response{Message: assistant(`[{"kind":"outcome","text":"ok","sources":[2]}]`)}, nil
	}}
	c := New(a, g, llm, "m", configs.ContextConfig{ModelMaxContextTokens: 4096})
	turn := sessionlogs.Turn{ID: "1", Goal: tr.Focus().ID, Revision: 1}
	if err := a.Save(sessionlogs.WithTurn(ctx, turn), &checkpoint.Checkpoint{SessionID: "s", Messages: []schema.Message{user("go"), assistant(strings.Repeat("a", 900))}}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := c.Manual(ctx, "s"); err == nil {
			t.Fatal("invalid result")
		}
		v, err := c.read(ctx, "s")
		if err != nil || v.state.LastSuccess != "" || len(v.covered) > 0 {
			t.Fatal(v, err)
		}
	}
	if r, err := c.Manual(ctx, "s"); err != nil || r.Result != "committed" {
		t.Fatal(r, err)
	}
	if r, err := c.Manual(ctx, "s"); err != nil || r.Calls != 0 || r.Result != "skipped" {
		t.Fatal(r, err)
	}
}

func TestWindowRetry(t *testing.T) {
	calls := 0
	llm := &model.CallerFunc{Proto: proto, Chat: func(_ context.Context, r *model.Request) (*model.Response, error) {
		calls++
		if calls == 1 {
			return nil, &model.APIError{StatusCode: 413}
		}
		if len(r.Messages) != 2 || r.Messages[1].Text() != "latest" {
			t.Fatal("invalid retry")
		}
		return &model.Response{}, nil
	}}
	w := WindowCaller{Caller: llm, Window: 4096}
	req := &model.Request{Messages: []schema.Message{schema.NewSystemMessage(proto, "contract"), user("old"), assistant("reply"), user("latest")}}
	if _, err := w.Call(t.Context(), req); err != nil || calls != 2 || len(req.Messages) != 4 {
		t.Fatal(calls, err)
	}
	w.Window = 4
	if _, err := w.Call(t.Context(), req); !errors.Is(err, vctx.ErrFixedContentExceedsBudget) || calls != 2 {
		t.Fatal(err)
	}
}

func TestRapidSwitchAndVersionedRecovery(t *testing.T) {
	ctx := t.Context()
	a := NewLocalArchive("primary")
	g := tree.NewMapTreeStore()
	tr := change(t, g, tree.Change{Op: "create", Title: "A"}, tree.Change{Op: "create", Title: "B"})
	ids := tr.Nodes[tr.RootID].Children
	calls := 0
	llm := &model.CallerFunc{Proto: proto, Chat: func(_ context.Context, r *model.Request) (*model.Response, error) {
		calls++
		if tokens(r.Messages[0])+tokens(r.Messages[1]) > 4096*8/10 {
			t.Fatal("budget")
		}
		return &model.Response{Message: assistant(`[{"kind":"failed_trial","text":"avoid retry","sources":[1]}]`)}, nil
	}}
	c := New(a, g, llm, "test", configs.ContextConfig{ModelMaxContextTokens: 4096})
	for i := range 100 {
		tr = change(t, g, tree.Change{Op: "select", ID: ids[(i+1)%2]})
		v, err := c.read(ctx, "s")
		if err != nil {
			t.Fatal(err)
		}
		if r, e := c.apply(ctx, tr, v, "", false); e != nil || r.Calls != 0 || v.state.Seen != tr.Version {
			t.Fatal(r, e)
		}
	}
	store := func(id, text string) {
		turn := sessionlogs.Turn{ID: id, Goal: ids[0], Revision: 1}
		if err := a.Save(sessionlogs.WithTurn(ctx, turn), &checkpoint.Checkpoint{SessionID: "s", Messages: []schema.Message{user("go"), assistant(text)}}); err != nil {
			t.Fatal(err)
		}
	}
	store("1", strings.Repeat("x", 6400))
	v, _ := c.read(ctx, "s")
	if r, e := c.apply(ctx, tr, v, "", false); e != nil || r.Calls != 0 {
		t.Fatal("stale event triggered", r, e)
	}
	tr = change(t, g, tree.Change{Op: "select", ID: ids[1]})
	if r, e := c.apply(ctx, tr, v, "", false); e != nil || r.Calls != 1 || r.Reason != "goal_event" {
		t.Fatal(r, e)
	}
	store("2", strings.Repeat("x", 24000))
	if r, e := c.Manual(ctx, "s"); e != nil || r.Calls < 2 {
		t.Fatal(r, e)
	}
	store("3", strings.Repeat("x", 500))
	if r, e := c.Manual(ctx, "s"); e != nil || r.Calls != 1 {
		t.Fatal(r, e)
	}
	tr = change(t, g, tree.Change{Op: "select", ID: ids[0]})
	v, err := c.read(ctx, "s")
	if err != nil || len(v.covered) != 6 || !strings.Contains(v.project(goal.Scope{Tree: tr, Selected: tr.Focus()}), "avoid retry") {
		t.Fatal(v, err)
	}
	tr = change(t, g, tree.Change{Op: "refine", ID: ids[0], Objective: "revision two"})
	if v.project(goal.Scope{Tree: tr, Selected: tr.Focus()}) != "" {
		t.Fatal("old revision")
	}
}

func TestRetryFirstReadOnly(t *testing.T) {
	for _, partial := range []bool{true, false} {
		calls := 0
		llm := &model.CallerFunc{Proto: proto, ChatStream: func(_ context.Context, r *model.Request) (*model.Stream, error) {
			calls++
			first := true
			return model.NewStream(func() (*model.Chunk, error) {
				if first && (partial || calls > 1) {
					first = false
					return &model.Chunk{TextDelta: "a"}, nil
				}
				return nil, &model.APIError{StatusCode: 413}
			}, func() error { return nil }), nil
		}}
		w := WindowCaller{Caller: llm, Window: 1000}
		stream, err := w.CallStream(t.Context(), &model.Request{Messages: []schema.Message{user("old"), assistant("result"), user("new")}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = stream.Recv(); err != nil {
			t.Fatal(err)
		}
		if _, err = stream.Recv(); !model.IsContextOverflowError(err) {
			t.Fatal(err)
		}
		if partial && calls != 1 || !partial && calls != 2 {
			t.Fatal(calls)
		}
		_ = stream.Close()
	}
}

func TestRevisionConflictAndNoGain(t *testing.T) {
	ctx := t.Context()
	a := NewLocalArchive("primary")
	g := tree.NewMapTreeStore()
	tr := change(t, g, tree.Change{Op: "create", Title: "A"})
	turn := sessionlogs.Turn{ID: "1", Goal: tr.Focus().ID, Revision: 1}
	if err := a.Save(sessionlogs.WithTurn(ctx, turn), &checkpoint.Checkpoint{SessionID: "s", Messages: []schema.Message{user("q"), assistant("a")}}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	llm := &model.CallerFunc{Proto: proto, Chat: func(_ context.Context, r *model.Request) (*model.Response, error) {
		calls++
		if calls == 2 {
			change(t, g, tree.Change{Op: "refine", ID: turn.Goal, Objective: "revised"})
		}
		return &model.Response{Message: assistant(`[{"kind":"outcome","text":"long summary","sources":[2]}]`)}, nil
	}}
	c := New(a, g, llm, "test", configs.ContextConfig{ModelMaxContextTokens: 4096})
	c.policy.Normal = 1
	v, _ := c.read(ctx, "s")
	if r, e := c.apply(ctx, tr, v, "", false); e != nil || r.Result != "no_gain" {
		t.Fatal(r, e)
	}
	if r, e := c.apply(ctx, tr, v, "", false); e != nil || r.Calls != 0 {
		t.Fatal(r, e)
	}
	if _, e := c.apply(ctx, tr, v, "manual", false); !errors.Is(e, tree.ErrConflict) {
		t.Fatal(e)
	}
	if v.state.LastSuccess != "" || len(v.covered) > 0 {
		t.Fatal(v)
	}
}

func TestFileSnapshotCAS(t *testing.T) {
	a, err := sessionlogs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	v, err := a.ReadSnapshot("s")
	if err != nil {
		t.Fatal(err)
	}
	v.Data = []byte(`{"Format":1,"Notes":{}}`)
	if err = a.CommitSnapshot(t.Context(), v); err != nil {
		t.Fatal(err)
	}
	if err = a.CommitSnapshot(t.Context(), v); err == nil {
		t.Fatal("stale generation committed")
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	v.Generation++
	if err = a.CommitSnapshot(cancelled, v); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	latest, err := a.ReadSnapshot("s")
	if err != nil || latest.Generation != 1 {
		t.Fatal(latest, err)
	}
}

func TestLongSessionResumeAfterThreeCompactions(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	open := func() (*sessionlogs.Store, *tree.FileTreeStore) {
		s, err := sessionlogs.New(root)
		if err != nil {
			t.Fatal(err)
		}
		g, err := tree.NewFileTreeStore(root)
		if err != nil {
			t.Fatal(err)
		}
		return s, g
	}
	s, g := open()
	tr := change(t, g, tree.Change{Op: "create", Title: "A", Acceptance: []string{"report"}})
	a := tr.Focus().ID
	seq := 0
	save := func(text string) {
		seq++
		n := tr.Focus()
		turn := sessionlogs.Turn{ID: fmt.Sprintf("t%d", seq), Goal: n.ID, Revision: n.Revision}
		cp := &checkpoint.Checkpoint{SessionID: "s", Final: true, Messages: []schema.Message{user("continue"), assistant(text + strings.Repeat(".", 480))}}
		if err := s.Save(sessionlogs.WithTurn(ctx, turn), cp); err != nil {
			t.Fatal(err)
		}
	}
	save("A chose pgvector")
	tr = change(t, g, tree.Change{Op: "evidence", ID: a, Revision: 1, Criterion: "report", Ref: "report.md"}, tree.Change{Op: "complete", ID: a}, tree.Change{Op: "create", Title: "B", Objective: "build on goal://" + a + "/1", Select: true})
	b := tr.Focus().ID
	save("B tried index one and failed")
	tr = change(t, g, tree.Change{Op: "progress", ID: b, Reason: "compare search ranking"}, tree.Change{Op: "pause", ID: b}, tree.Change{Op: "create", Title: "C", Select: true})
	llm := &model.CallerFunc{Proto: proto, Chat: func(_ context.Context, r *model.Request) (*model.Response, error) {
		text := r.Messages[1].Text()
		got := ""
		switch {
		case strings.Contains(text, "A chose pgvector"):
			got = `[{"kind":"outcome","text":"pgvector","sources":[2]}]`
		case strings.Contains(text, "B tried index one"):
			got = `[{"kind":"failed_trial","text":"index one failed","sources":[2]}]`
		case strings.Contains(text, "unrelated C"):
			got = `[{"kind":"progress","text":"unrelated C","sources":[2]}]`
		default:
			t.Fatal("unexpected input")
		}
		return &model.Response{Message: assistant(got)}, nil
	}}
	cfg := configs.ContextConfig{ModelMaxContextTokens: 128000, ProtectedTurns: 2}
	c := New(s, g, llm, "test", cfg)
	for i := 1; i <= 100; i++ {
		save("unrelated C")
		if i == 33 || i == 66 || i == 100 {
			r, err := c.Manual(ctx, "s")
			if err != nil || r.Result != "committed" {
				t.Fatal(i, r, err)
			}
		}
	}
	s, g = open()
	tr = change(t, g, tree.Change{Op: "resume", ID: b})
	c = New(s, g, llm, "test", cfg)
	scoped := goal.WithScope(ctx, goal.Scope{Tree: tr, Selected: tr.Focus()})
	scoped, req, err := c.Prepare(scoped, &schema.RunRequest{SessionID: "s", Messages: []schema.Message{user("继续")}}, nil)
	if err != nil || len(req.Messages) != 1 {
		t.Fatal(err)
	}
	result, err := vctx.NewDefaultBuilder(vctx.WithSources(vctx.GoalSource{}, vctx.GoalSummarySource{})).Build(scoped, vctx.BuildInput{SessionID: "s", Protocol: proto})
	if err != nil {
		t.Fatal(err)
	}
	text := ""
	for _, m := range result.Messages {
		text += m.Text()
	}
	for _, want := range []string{"pgvector", "report.md", "index one failed", "compare search ranking"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %s", want)
		}
	}
	if strings.Contains(text, "unrelated C") || strings.Contains(text, "approved_by_user") {
		t.Fatal("unrelated result or invented approval")
	}
}

func TestArchiveTurnContract(t *testing.T) {
	file, err := sessionlogs.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	turn := sessionlogs.Turn{ID: "turn", Goal: "goal", Revision: 2}
	ctx := sessionlogs.WithTurn(t.Context(), turn)
	input := user("request")
	pending, err := sessionlogs.Pending(turn, input)
	if err != nil {
		t.Fatal(err)
	}
	var key string
	for _, a := range []interface {
		Archive
		Save(context.Context, *checkpoint.Checkpoint) error
	}{file, NewLocalArchive("primary")} {
		for _, answer := range []string{"draft", "final"} {
			cp := &checkpoint.Checkpoint{SessionID: "s", Final: answer == "final", Messages: []schema.Message{user("previous"), assistant("old"), input, schema.NewSystemMessage(proto, "hidden"), assistant(answer)}}
			if err := a.Save(ctx, cp); err != nil {
				t.Fatal(err)
			}
		}
		entries, err := a.History(ctx, "s")
		if err != nil || len(entries) != 2 || entries[0].Key != pending.Key || entries[1].Message.Text() != "final" || entries[1].Revision != 2 || !strings.HasPrefix(entries[1].Key, "turn/2/") {
			t.Fatalf("%T: %+v %v", a, entries, err)
		}
		if key != "" && key != entries[1].Key {
			t.Fatal("different message keys")
		}
		key = entries[1].Key
	}
}
