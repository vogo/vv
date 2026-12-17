package sessionturn

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	model "github.com/vogo/largemodel/model"
	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/session/goal"
	"github.com/vogo/vage/session/tree"
	"github.com/vogo/vv/internal/goalintent"
)

type historyProbe struct {
	calls   int
	changed []string
	err     error
}

func (h *historyProbe) Prepare(ctx context.Context, r *schema.RunRequest, ids []string) (context.Context, *schema.RunRequest, error) {
	h.calls++
	h.changed = ids
	return ctx, r, h.err
}

func request(text string) *schema.RunRequest {
	return &schema.RunRequest{SessionID: "s", Messages: []schema.Message{schema.NewUserMessage(schema.ProtocolOpenAIChat, text)}}
}

func TestLeaseOwnership(t *testing.T) {
	file, err := tree.NewFileTreeStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, store := range []tree.GoalStore{tree.NewMapTreeStore(), file} {
		ctx := t.Context()
		h := new(historyProbe)
		m := New(store, nil, h)
		req := request("继续")
		var stale context.Context
		reject := func(context.Context, Prepared) error { t.Fatal("unexpected callback"); return nil }
		conflict := func(err error) {
			t.Helper()
			if !errors.Is(err, tree.ErrConflict) {
				t.Fatal(err)
			}
		}
		conflict(m.Within(ctx, req, true, reject))
		err := m.Within(ctx, req, false, func(parent context.Context, p Prepared) error {
			stale = parent
			conflict(m.Within(parent, req, false, reject))
			conflict(m.Within(parent, &schema.RunRequest{SessionID: "other"}, true, reject))
			conflict(New(store, nil, h).Within(parent, req, true, reject))
			conflict(m.Within(goal.WithScope(ctx, p.Scope), req, false, reject))
			child := &schema.RunRequest{}
			err := m.Within(parent, child, true, func(_ context.Context, c Prepared) error {
				if c.Request.SessionID != "s" || child.SessionID != "" || c.Scope != p.Scope {
					t.Fatal("lost binding")
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if err = m.Within(ctx, req, false, reject); !errors.Is(err, tree.ErrBusy) {
				t.Fatal(err)
			}
			_, release, err := store.Lease(ctx, "other")
			if err != nil {
				t.Fatal(err)
			}
			release()
			return nil
		})
		if err != nil || h.calls != 1 {
			t.Fatal(err, h.calls)
		}
		conflict(m.Within(stale, req, true, reject))
		_, release, err := store.Lease(ctx, "s")
		if err != nil {
			t.Fatal(err)
		}
		release()
	}
}

func TestCommitAndFailureBoundaries(t *testing.T) {
	ctx := t.Context()
	s := tree.NewMapTreeStore()
	ro := true
	seed, err := s.Apply(ctx, "s", tree.Batch{RequestID: "seed", Changes: []tree.Change{{Op: "create", Title: "原始", ReadOnly: &ro}}})
	if err != nil {
		t.Fatal(err)
	}
	var reply string
	calls := 0
	caller := &model.CallerFunc{Proto: schema.ProtocolOpenAIChat, Chat: func(context.Context, *model.Request) (*model.Response, error) {
		calls++
		return &model.Response{Message: schema.NewTextMessage(schema.ProtocolOpenAIChat, schema.RoleAssistant, reply)}, nil
	}}
	h := new(historyProbe)
	m := New(s, goalintent.ModelResolver{Caller: caller}, h)
	reject := func(context.Context, Prepared) error { t.Fatal("unexpected execution"); return nil }
	for text, proposal := range map[string]string{
		"不要暂停当前任务":   `{"op":"pause","id":%q}`,
		"这个目标的状态如何？": `{"op":"refine","id":%q,"objective":"changed"}`,
		"暂停原始，取消其他":  `{"op":"pause","id":%[1]q},{"op":"cancel","id":%[1]q}`,
	} {
		reply = fmt.Sprintf(`{"work":true,"changes":[`+proposal+`]}`, seed.ID)
		if err = m.Within(ctx, request(text), false, reject); !errors.Is(err, tree.ErrTransition) {
			t.Fatal(err)
		}
	}
	tr, _ := s.GetTree(ctx, "s")
	if tr.Version != 1 || tr.Focus().ID != seed.ID || h.calls != 0 {
		t.Fatal("invalid proposal reached history or store")
	}
	reply = fmt.Sprintf(`{"work":true,"changes":[{"op":"replace","id":%q,"title":"整理报告"}]}`, seed.ID)
	req := request("将当前目标换成整理报告")
	req.Metadata = map[string]any{"request_id": "retry"}
	h.err = errors.New("history failure")
	err = m.Within(ctx, req, false, reject)
	if !errors.Is(err, h.err) || !strings.Contains(err.Error(), "committed at version 2") {
		t.Fatal(err)
	}
	tr, _ = s.GetTree(ctx, "s")
	if tr.Version != 2 || !tr.Focus().Goal.ReadOnly || len(h.changed) != 1 || h.changed[0] != tr.Focus().ID {
		t.Fatal("incorrect committed scope")
	}
	if err = m.Within(ctx, req, false, reject); !errors.Is(err, tree.ErrConflict) || h.calls != 1 || calls != 4 {
		t.Fatal(err, calls, h.calls)
	}
}

func TestEphemeralReadOnly(t *testing.T) {
	store := tree.NewMapTreeStore()
	_, err := store.Apply(t.Context(), "s", tree.Batch{RequestID: "a", Changes: []tree.Change{{Op: "create", Title: "A"}}})
	if err != nil {
		t.Fatal(err)
	}
	m := New(store, workResolver{}, nil)
	for i, text := range []string{"只读分析，不要修改代码", "继续"} {
		err = m.Within(t.Context(), request(text), false, func(ctx context.Context, p Prepared) error {
			scope, _ := goal.FromContext(ctx)
			if scope.Inspect || scope.ReadOnly() != (i == 0) || scope.Tree.Focus().Goal.ReadOnly {
				t.Fatal("wrong permission")
			}
			auth, leave, err := JoinTool(ctx, store)
			if err != nil {
				t.Fatal(err)
			}
			defer leave()
			if auth != p.Authority || auth.CanWrite() != (i == 1) || !auth.CanRecordProgress() || auth.GoalID != scope.Selected.ID {
				t.Fatal(auth)
			}
			if err := m.Within(ctx, request(text), true, func(_ context.Context, child Prepared) error {
				if child.Authority != auth {
					t.Fatal("nested authority changed")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

type workResolver struct{}

func (workResolver) Resolve(context.Context, goalintent.Input) (goalintent.Proposal, error) {
	return goalintent.Proposal{Work: true}, nil
}

type uncertainStore struct {
	tree.GoalStore
	calls int
}

func (s *uncertainStore) Apply(ctx context.Context, id string, b tree.Batch) (tree.Receipt, error) {
	s.calls++
	_, err := s.GoalStore.Apply(ctx, id, b)
	if err != nil {
		return tree.Receipt{}, err
	}
	return tree.Receipt{}, context.DeadlineExceeded
}

func TestUncertainApplyDoesNotReplay(t *testing.T) {
	store := &uncertainStore{GoalStore: tree.NewMapTreeStore()}
	caller := &model.CallerFunc{Proto: schema.ProtocolOpenAIChat, Chat: func(context.Context, *model.Request) (*model.Response, error) {
		return &model.Response{Message: schema.NewTextMessage(schema.ProtocolOpenAIChat, schema.RoleAssistant, `{"changes":[{"op":"create","title":"A"}]}`)}, nil
	}}
	m := New(store, goalintent.ModelResolver{Caller: caller}, nil)
	err := m.Within(t.Context(), request("创建A"), false, func(context.Context, Prepared) error { t.Fatal("unexpected execution"); return nil })
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "committed at version 1") || store.calls != 1 {
		t.Fatal(err, store.calls)
	}
}

func TestJoinChildBeforeUnlock(t *testing.T) {
	store := tree.NewMapTreeStore()
	m := New(store, nil, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started, finish, closing := make(chan struct{}), make(chan struct{}), make(chan struct{})
	childErr, parentErr := make(chan error, 1), make(chan error, 1)
	go func() {
		parentErr <- m.Within(ctx, request("继续"), false, func(parent context.Context, _ Prepared) error {
			go func() {
				childErr <- m.Within(parent, request("nested"), true, func(context.Context, Prepared) error {
					close(started)
					select {
					case <-finish:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				})
			}()
			select {
			case <-started:
				close(closing)
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	select {
	case <-closing:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, _, err := store.Lease(ctx, "s"); !errors.Is(err, tree.ErrBusy) {
		t.Fatal(err)
	}
	close(finish)
	for _, done := range []chan error{childErr, parentErr} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	_, release, err := store.Lease(ctx, "s")
	if err != nil {
		t.Fatal(err)
	}
	release()
}

func TestManagementCannotAdvanceUnrelatedFocus(t *testing.T) {
	store := tree.NewMapTreeStore()
	seed, err := store.Apply(t.Context(), "s", tree.Batch{RequestID: "seed", Changes: []tree.Change{{Op: "create", Title: "A"}, {Op: "create", Title: "B"}}})
	if err != nil {
		t.Fatal(err)
	}
	caller := &model.CallerFunc{Proto: schema.ProtocolOpenAIChat, Chat: func(context.Context, *model.Request) (*model.Response, error) {
		reply := fmt.Sprintf(`{"work":true,"changes":[{"op":"pause","id":%q,"quote":"暂停B"}]}`, seed.IDs[1])
		return &model.Response{Message: schema.NewTextMessage(schema.ProtocolOpenAIChat, schema.RoleAssistant, reply)}, nil
	}}
	m := New(store, goalintent.ModelResolver{Caller: caller}, nil)
	err = m.Within(t.Context(), request("暂停B"), false, func(ctx context.Context, p Prepared) error {
		if !p.Scope.Inspect || !p.Scope.ReadOnly() || p.Scope.Selected.ID != seed.IDs[0] || p.Scope.Tree.Nodes[seed.IDs[1]].Status != tree.StatusPaused {
			t.Fatal("unexpected work scope")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestDetachedContextCannotReenterCancelledTurn(t *testing.T) {
	store := tree.NewMapTreeStore()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m := New(store, nil, nil)
	err := m.Within(ctx, request("继续"), false, func(ctx context.Context, _ Prepared) error {
		detached := context.WithoutCancel(ctx)
		cancel()
		if _, leave, err := JoinTool(detached, store); err == nil {
			leave()
			t.Error("cancelled parent allowed tool")
		}
		if err := m.Within(detached, request("nested"), true, func(context.Context, Prepared) error { return nil }); err == nil {
			t.Error("cancelled parent allowed child")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestAuthorityModes(t *testing.T) {
	for _, tc := range []struct {
		mode            Mode
		write, progress bool
	}{
		{Inspect, false, false}, {ReadOnlyWork, false, true}, {Work, true, true}, {Mode(255), false, false},
	} {
		a := Authority{Mode: tc.mode}
		if a.CanWrite() != tc.write || a.CanDelegate() != tc.write || a.CanCreatePlan() != tc.write || a.CanRecordProgress() != tc.progress {
			t.Fatal(tc.mode)
		}
	}
}

func TestRejectedEvidenceDoesNotCommitPrefix(t *testing.T) {
	s := tree.NewMapTreeStore()
	r, err := s.Apply(t.Context(), "s", tree.Batch{RequestID: "seed", Changes: []tree.Change{{Op: "create", Title: "A"}, {Op: "create", Title: "B"}}})
	if err != nil {
		t.Fatal(err)
	}
	caller := &model.CallerFunc{Proto: schema.ProtocolOpenAIChat, Chat: func(context.Context, *model.Request) (*model.Response, error) {
		proposal := fmt.Sprintf(`{"work":true,"changes":[{"op":"select","id":%q},{"op":"pause","id":%q,"quote":"暂停当前目标"}]}`, r.IDs[1], r.IDs[0])
		return &model.Response{Message: schema.NewTextMessage(schema.ProtocolOpenAIChat, schema.RoleAssistant, proposal)}, nil
	}}
	m := New(s, goalintent.ModelResolver{Caller: caller}, nil)
	err = m.Within(t.Context(), request("选择B，暂停当前目标"), false, func(context.Context, Prepared) error { t.Fatal("unauthorized execution"); return nil })
	var clarification *goalintent.Clarification
	if !errors.As(err, &clarification) || clarification.Operation != "pause" {
		t.Fatal(err)
	}
	tr, err := s.GetTree(t.Context(), "s")
	if err != nil || tr.Version != r.Version || tr.Focus().ID != r.IDs[0] || len(tr.Receipts) != 1 {
		t.Fatal("partial commit", tr, err)
	}
}
