// Package sessionturn owns the lifetime of a managed user turn.
package sessionturn

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"slices"

	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/session"
	"github.com/vogo/vage/session/goal"
	"github.com/vogo/vage/session/tree"
	"github.com/vogo/vv/internal/goalintent"
)

type HistoryPreparer interface {
	Prepare(context.Context, *schema.RunRequest, []string) (context.Context, *schema.RunRequest, error)
}

type Manager struct {
	store    tree.GoalStore
	resolver goalintent.Resolver
	history  HistoryPreparer
}

func New(store tree.GoalStore, resolver goalintent.Resolver, history HistoryPreparer) *Manager {
	return &Manager{store: store, resolver: resolver, history: history}
}

type Prepared struct {
	Request    *schema.RunRequest
	Scope      goal.Scope
	Authority  Authority
	ChangedIDs []string
}

type Execute func(context.Context, Prepared) error

// Within must run inside the stream producer, including its finalization.
func (m *Manager) Within(ctx context.Context, req *schema.RunRequest, nested bool, run Execute) error {
	if m == nil || m.store == nil {
		return run(ctx, Prepared{Request: req})
	}
	if req == nil {
		return tree.ErrInvalidArgument
	}
	parent, _ := ctx.Value(bindingKey{}).(*binding)
	_, scoped := goal.FromContext(ctx)
	if nested {
		if parent == nil || parent.owner != m || (req.SessionID != "" && req.SessionID != parent.authority.SessionID) {
			return tree.ErrConflict
		}
		auth, leave, err := parent.enter(ctx)
		if err != nil {
			return err
		}
		defer leave()
		id := auth.SessionID
		ctx, release, err := m.store.Lease(ctx, id)
		if err != nil {
			return err
		}
		defer release()
		cp := *req
		cp.SessionID = id
		return run(ctx, Prepared{Request: &cp, Scope: parent.scope, Authority: auth})
	}
	if scoped || parent != nil {
		return tree.ErrConflict
	}
	if req.SessionID == "" {
		cp := *req
		cp.SessionID = session.GenerateID()
		req = &cp
	}
	ctx, release, err := m.store.Lease(ctx, req.SessionID)
	if err != nil {
		return err
	}
	defer release()
	ctx, p, err := m.prepare(ctx, req)
	if err != nil {
		return err
	}
	b := &binding{owner: m, scope: p.Scope, authority: p.Authority, done: ctx.Done()}
	defer b.close()
	err = run(context.WithValue(ctx, bindingKey{}, b), p)
	if err != nil && len(p.ChangedIDs) > 0 {
		return fmt.Errorf("goals committed at version %d (%v), execution started: %w", p.Scope.Tree.Version, p.ChangedIDs, err)
	}
	return err
}

func (m *Manager) prepare(ctx context.Context, req *schema.RunRequest) (context.Context, Prepared, error) {
	p := Prepared{Request: req}
	id := req.SessionID
	t, err := goal.Read(ctx, m.store, id)
	if err != nil {
		return ctx, p, err
	}
	if t.RootID != "" && t.FormatVersion == 0 {
		return ctx, p, fmt.Errorf("%w: preview and upgrade legacy session first", tree.ErrManaged)
	}
	if len(req.Messages) == 0 || req.Messages[len(req.Messages)-1].Role() != schema.RoleUser {
		return ctx, p, tree.ErrInvalidArgument
	}
	key, _ := req.Metadata["request_id"].(string)
	if key == "" {
		key = rand.Text()
	}
	key = fmt.Sprintf("turn-%x", sha256.Sum256([]byte(key)))
	if _, exists := t.Receipts[key]; exists {
		return ctx, p, fmt.Errorf("%w: turn already committed; inspect goals", tree.ErrConflict)
	}
	decision, err := goalintent.Resolve(ctx, m.resolver, t, req.Messages[len(req.Messages)-1].Text())
	if err != nil {
		return ctx, p, err
	}
	var receipt tree.Receipt
	if len(decision.Changes) > 0 {
		receipt, err = m.store.Apply(ctx, id, tree.Batch{Expected: t.Version, RequestID: key, Changes: decision.Changes})
		if err != nil {
			// A backend may report an error after persisting. Never replay the batch.
			if current, readErr := goal.Read(ctx, m.store, id); readErr == nil {
				if saved, ok := current.Receipts[key]; ok {
					return ctx, p, committed(saved, err)
				}
			}
			return ctx, p, err
		}
		p.ChangedIDs = slices.Clone(receipt.IDs)
		t, err = goal.Read(ctx, m.store, id)
		if err != nil {
			return ctx, p, committed(receipt, err)
		}
		if t.Version != receipt.Version {
			return ctx, p, committed(receipt, tree.ErrConflict)
		}
	}
	p.Scope, p.Authority = authorize(t, decision, p.ChangedIDs)
	ctx = goal.WithScope(ctx, p.Scope)
	if m.history != nil {
		ctx, p.Request, err = m.history.Prepare(ctx, req, slices.Clone(p.ChangedIDs))
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil && receipt.Version != 0 {
		err = committed(receipt, err)
	}
	return ctx, p, err
}

func committed(r tree.Receipt, err error) error {
	return fmt.Errorf("goals committed at version %d (%v), execution not started: %w", r.Version, r.IDs, err)
}
