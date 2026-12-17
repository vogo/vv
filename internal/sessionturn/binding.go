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
	authority Authority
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
func JoinTool(ctx context.Context, store tree.GoalStore) (Authority, func(), error) {
	b, _ := ctx.Value(bindingKey{}).(*binding)
	if b == nil || b.owner.store != store {
		return Authority{}, nil, tree.ErrConflict
	}
	return b.enter(ctx)
}

func (b *binding) enter(ctx context.Context) (Authority, func(), error) {
	if err := ctx.Err(); err != nil {
		return Authority{}, nil, err
	}
	// A child may have stripped cancellation with context.WithoutCancel.
	select {
	case <-b.done:
		return Authority{}, nil, context.Canceled
	default:
	}
	scope, ok := goal.FromContext(ctx)
	if !ok || scope != b.scope || scope.Tree == nil || authorityFor(scope) != b.authority {
		return Authority{}, nil, tree.ErrConflict
	}
	if !b.join() {
		return Authority{}, nil, tree.ErrConflict
	}
	return b.authority, b.children.Done, nil
}
