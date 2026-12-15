package dispatches

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/session/tree"
)

func TestManagedEntryParity(t *testing.T) {
	for _, stream := range []bool{false, true} {
		store := tree.NewMapTreeStore()
		primary := &stubAgent{id: "primary"}
		d := New(nil, nil, nil, WithGoals(store), WithPrimaryAssistant(primary))
		req := &schema.RunRequest{SessionID: "s", Messages: []schema.Message{schema.NewUserMessage(schema.ProtocolOpenAIChat, "继续")}}
		run := func() error {
			if !stream {
				_, err := d.Run(t.Context(), req)
				return err
			}
			s, err := d.RunStream(t.Context(), req)
			if err != nil {
				t.Fatalf("unexpected constructor error %v", err)
			}
			return s.ForEach(func(schema.Event) error { return nil })
		}
		_, release, err := store.Lease(context.Background(), "s")
		if err != nil {
			t.Fatal(err)
		}
		if err = run(); !errors.Is(err, tree.ErrBusy) || primary.runs != 0 {
			t.Fatal(stream, err)
		}
		release()
		primary.err = errors.New("failed")
		if err = run(); !errors.Is(err, primary.err) {
			t.Fatal(stream, err)
		}
		primary.err = nil
		if err = run(); err != nil || primary.runs != 2 {
			t.Fatal(stream, err, primary.runs)
		}
	}
}

type waitingPrimary struct {
	*stubAgent
	started, canceled, finish chan struct{}
	emit                      bool
}

func (p *waitingPrimary) RunStream(ctx context.Context, r *schema.RunRequest) (*schema.RunStream, error) {
	return schema.NewRunStream(ctx, 1, func(ctx context.Context, send func(schema.Event) error) error {
		close(p.started)
		if p.emit {
			for ctx.Err() == nil {
				if err := send(schema.Event{}); err != nil {
					break
				}
			}
		}
		<-ctx.Done()
		close(p.canceled)
		<-p.finish
		return ctx.Err()
	}), nil
}

type leaseProbe struct {
	tree.GoalStore
	released chan struct{}
}

func (p *leaseProbe) Lease(ctx context.Context, id string) (context.Context, func(), error) {
	ctx, release, err := p.GoalStore.Lease(ctx, id)
	if err != nil {
		return ctx, nil, err
	}
	return ctx, func() { release(); close(p.released) }, nil
}

func TestManagedStreamCloseWaitsForProducer(t *testing.T) {
	for _, emit := range []bool{false, true} {
		store := &leaseProbe{tree.NewMapTreeStore(), make(chan struct{})}
		p := &waitingPrimary{&stubAgent{id: "primary"}, make(chan struct{}), make(chan struct{}), make(chan struct{}), emit}
		d := New(nil, nil, nil, WithGoals(store), WithPrimaryAssistant(p))
		r := &schema.RunRequest{SessionID: "s", Messages: []schema.Message{schema.NewUserMessage(schema.ProtocolOpenAIChat, "继续")}}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		wait := func(ch chan struct{}) {
			t.Helper()
			select {
			case <-ch:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		s, err := d.RunStream(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		wait(p.started)
		if emit {
			if _, err = s.Recv(); err != nil {
				t.Fatal(err)
			}
		}
		if err = s.Close(); err != nil {
			t.Fatal(err)
		}
		wait(p.canceled)
		_, _, busy := store.GoalStore.Lease(ctx, "s")
		close(p.finish)
		wait(store.released)
		if !errors.Is(busy, tree.ErrBusy) {
			t.Fatal("lease released before producer finished", busy)
		}
		_, release, err := store.GoalStore.Lease(ctx, "s")
		if err != nil {
			t.Fatal(err)
		}
		release()
		cancel()
	}
}
