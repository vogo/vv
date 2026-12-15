package sessionturn

import (
	"context"
	"sync"

	"github.com/vogo/vage/session/goal"
	"github.com/vogo/vage/session/tree"
)

type bindingKey struct{}

// A scope describes goals. Only a live binding grants re-entry. Closing the
// binding stops new children and joins existing ones before releasing the lease.
type binding struct {
	owner     *Manager
	done      <-chan struct{}
	scope     goal.Scope
	sessionID string
	readOnly  bool
	goalID    string
	revision  uint64
	mu        sync.Mutex
	closed    bool
	children  sync.WaitGroup
}

func (b *binding) join() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return false
	}
	b.children.Add(1)
	return true
}

func (b *binding) close() {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	b.children.Wait()
}

// JoinTool pins a live managed turn until the tool returns. Scope contains
// mutable pointers, so compare authority with values captured at turn entry.
func JoinTool(ctx context.Context, store tree.GoalStore) (goal.Scope, func(), error) {
	b, _ := ctx.Value(bindingKey{}).(*binding)
	if b == nil || b.owner.store != store {
		return goal.Scope{}, nil, tree.ErrConflict
	}
	return b.enter(ctx)
}

func (b *binding) enter(ctx context.Context) (goal.Scope, func(), error) {
	if err := ctx.Err(); err != nil {
		return goal.Scope{}, nil, err
	}
	// A child may have stripped cancellation with context.WithoutCancel.
	select {
	case <-b.done:
		return goal.Scope{}, nil, context.Canceled
	default:
	}
	scope, ok := goal.FromContext(ctx)
	if !ok || scope != b.scope || scope.Tree == nil || scope.Tree.SessionID != b.sessionID || scope.ReadOnly() != b.readOnly {
		return goal.Scope{}, nil, tree.ErrConflict
	}
	if g := scope.Selected; g != nil && (g.ID != b.goalID || g.Revision != b.revision) {
		return goal.Scope{}, nil, tree.ErrConflict
	}
	if !b.join() {
		return goal.Scope{}, nil, tree.ErrConflict
	}
	return scope, b.children.Done, nil
}
