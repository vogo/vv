package setup

import (
	"context"
	"io"
	"strings"
	"testing"

	model "github.com/vogo/largemodel/model"
	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/session/tree"
	"github.com/vogo/vv/agents"
	"github.com/vogo/vv/configs"
	"github.com/vogo/vv/sessionlogs"
)

func TestManagedHistorySyncStream(t *testing.T) {
	ctx := t.Context()
	const p = schema.ProtocolOpenAIChat
	g := tree.NewMapTreeStore()
	apply := func(request string, expected uint64, c tree.Change) string {
		r, err := g.Apply(ctx, "s", tree.Batch{Expected: expected, RequestID: request, Changes: []tree.Change{c}})
		if err != nil {
			t.Fatal(err)
		}
		return r.ID
	}
	a := apply("a", 0, tree.Change{Op: "create", Title: "A"})
	dir := t.TempDir()
	cfg := &configs.Config{LLM: configs.LLMConfig{Model: "test-model"}, Agents: configs.AgentsConfig{MaxIterations: 3}, Memory: configs.MemoryConfig{MaxConcurrency: 2}, Tools: configs.ToolsConfig{BashTimeout: 10}}
	cfg.SessionTree.Goals.Enabled = true
	cfg.Context.ModelMaxContextTokens = 128000
	runs, summaries := 0, 0
	llm := &model.CallerFunc{Proto: p}
	llm.Chat = func(_ context.Context, r *model.Request) (*model.Response, error) {
		if len(r.Messages) == 2 && len(r.Tools) == 0 && strings.Contains(r.Messages[0].Text(), "incremental handoff") {
			summaries++
			if !strings.Contains(r.Messages[1].Text(), "A-original") {
				t.Fatal("lost A outcome")
			}
			return &model.Response{Message: schema.NewTextMessage(p, schema.RoleAssistant, `[{"kind":"outcome","text":"A-only-summary","sources":[2]}]`)}, nil
		}
		runs++
		if runs == 2 {
			var all string
			for _, m := range r.Messages {
				all += m.Text()
			}
			if !strings.Contains(all, "A-only-summary") || strings.Contains(all, "B-original") || strings.Contains(all, "A-original") {
				t.Fatal("wrong restored view", len(all))
			}
		}
		return &model.Response{Message: schema.NewTextMessage(p, schema.RoleAssistant, "A-original"+strings.Repeat("x", 500)), FinishReason: model.FinishReasonStop}, nil
	}
	llm.ChatStream = func(_ context.Context, r *model.Request) (*model.Stream, error) {
		for _, m := range r.Messages {
			if strings.Contains(m.Text(), "A-only-summary") || strings.Contains(m.Text(), "A-original") {
				t.Fatal("A leaked to B")
			}
		}
		done := false
		return model.NewStream(func() (*model.Chunk, error) {
			if done {
				return nil, io.EOF
			}
			done = true
			return &model.Chunk{TextDelta: "B-original", FinishReason: model.FinishReasonStop}, nil
		}, func() error { return nil }), nil
	}
	open := func() *Result {
		store, err := sessionlogs.New(dir, sessionlogs.WithPrimaryAgentID(agents.PrimaryAgentID))
		if err != nil {
			t.Fatal(err)
		}
		r, err := New(cfg, llm, nil, nil, &Options{TreeStore: g, IterationStore: store})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	d := open().Dispatcher
	req := &schema.RunRequest{SessionID: "s", Messages: []schema.Message{schema.NewUserMessage(p, "继续")}}
	if _, err := d.Run(ctx, req); err != nil {
		t.Fatal(err)
	}
	report, err := d.GoalCompactor().Manual(ctx, "s")
	if err != nil || report.Result != "committed" {
		t.Fatal(report, err)
	}
	apply("b", 1, tree.Change{Op: "create", Title: "B", Select: true})
	stream, err := d.RunStream(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	for {
		_, err = stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	_ = stream.Close()
	apply("return", 2, tree.Change{Op: "select", ID: a})
	if _, err = open().Dispatcher.Run(ctx, req); err != nil {
		t.Fatal(err)
	}
	if runs != 2 || summaries != 1 {
		t.Fatal(runs, summaries)
	}
}
