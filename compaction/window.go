package compaction

import (
	"context"
	"sync/atomic"

	model "github.com/vogo/largemodel/model"
	"github.com/vogo/largemodel/schema"
	vctx "github.com/vogo/vage/context"
	"github.com/vogo/vage/memory"
)

// WithWindow enforces the assembled input budget at the last model boundary.
// A rejected call may be retried here, never by replaying an agent or tools.
func WithWindow(llm model.Caller, window int) model.Caller {
	w := WindowCaller{Caller: llm, Window: window}
	c := model.DelegateCaller(llm)
	c.Chat = w.Call
	c.ChatStream = w.CallStream
	return c
}

type WindowCaller struct {
	model.Caller
	Window int
}

func (w WindowCaller) fit(r *model.Request, emergency bool) (*model.Request, error) {
	budget := w.Window
	if budget <= 0 {
		budget = 128000
	}
	reserve := min(budget/10, 4096)
	if r.MaxTokens != nil && *r.MaxTokens > 0 {
		reserve = *r.MaxTokens
	}
	budget -= reserve + memory.EstimateToolDefs(r.Tools, memory.DefaultTokenEstimator)
	ms := r.Messages
	size := memory.EstimateMessages(tokens, ms)
	if !emergency && size <= budget {
		return r, nil
	}
	latest := -1
	for i := range ms {
		if ms[i].Role() == schema.RoleUser {
			latest = i
		}
	}
	// Optional source markers are set by the builder, never inferred from text.
	trimmed := make([]schema.Message, 0, len(ms))
	for _, m := range ms {
		if m.Role() == schema.RoleSystem && m.Metadata["optional_goal_context"] == true {
			size -= tokens(m)
			continue
		}
		trimmed = append(trimmed, m)
	}
	if latest >= 0 && (size > budget || emergency) {
		trimmed = trimmed[:0]
		for i, m := range ms {
			if m.Role() == schema.RoleSystem {
				if m.Metadata["optional_goal_context"] != true {
					trimmed = append(trimmed, m)
				}
			} else if i >= latest {
				trimmed = append(trimmed, m)
			}
		}
	}
	if memory.EstimateMessages(tokens, trimmed) > budget {
		return nil, vctx.ErrFixedContentExceedsBudget
	}
	if len(trimmed) == len(ms) {
		return r, nil
	}
	cp := *r
	cp.Messages = trimmed
	return &cp, nil
}

func callWithinWindow[T any](ctx context.Context, w WindowCaller, r *model.Request, call func(context.Context, *model.Request) (*T, error)) (*T, error) {
	req, err := w.fit(r, false)
	if err != nil {
		return nil, err
	}
	resp, err := call(ctx, req)
	if !model.IsContextOverflowError(err) || ctx.Err() != nil {
		return resp, err
	}
	smaller, e := w.fit(req, true)
	if e != nil {
		return nil, e
	}
	if smaller == req {
		return resp, err
	}
	return call(ctx, smaller)
}

func (w WindowCaller) Call(ctx context.Context, r *model.Request) (*model.Response, error) {
	return callWithinWindow(ctx, w, r, w.Caller.Call)
}

func (w WindowCaller) CallStream(ctx context.Context, r *model.Request) (*model.Stream, error) {
	// Some providers reject the input on the first read rather than at
	// stream construction. Retry only before any chunk is visible.
	req, err := w.fit(r, false)
	if err != nil {
		return nil, err
	}
	stream, err := w.Caller.CallStream(ctx, req)
	if err != nil {
		if !model.IsContextOverflowError(err) || ctx.Err() != nil {
			return nil, err
		}
		smaller, e := w.fit(req, true)
		if e != nil {
			return nil, e
		}
		if smaller == req {
			return nil, err
		}
		return w.Caller.CallStream(ctx, smaller)
	}
	if stream == nil {
		return nil, model.ErrStreamClosed
	}
	smaller, e := w.fit(req, true)
	if e != nil || smaller == req {
		return stream, nil
	}
	var current atomic.Pointer[model.Stream]
	current.Store(stream)
	var closed atomic.Bool
	first := true
	return model.NewStream(func() (*model.Chunk, error) {
		chunk, recvErr := current.Load().Recv()
		retry := first && chunk == nil && model.IsContextOverflowError(recvErr) && ctx.Err() == nil
		first = false
		if !retry {
			return chunk, recvErr
		}
		_ = stream.Close()
		replacement, openErr := w.Caller.CallStream(ctx, smaller)
		if openErr != nil {
			return nil, openErr
		}
		if replacement == nil {
			return nil, recvErr
		}
		current.Store(replacement)
		if closed.Load() {
			_ = replacement.Close()
			return nil, model.ErrStreamClosed
		}
		return replacement.Recv()
	}, func() error { closed.Store(true); return current.Load().Close() }), nil
}
