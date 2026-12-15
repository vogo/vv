// Package compaction builds disposable, versioned projections over the primary transcript.
package compaction

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/checkpoint"
	"github.com/vogo/vv/sessionlogs"
)

type Archive interface {
	History(context.Context, string) ([]sessionlogs.Entry, error)
	ReadSnapshot(string) (sessionlogs.Snapshot, error)
	CommitSnapshot(context.Context, sessionlogs.Snapshot) error
}

// LocalArchive provides the same semantics to a managed, in-process agent
// without creating a transcript directory.
type LocalArchive struct {
	*checkpoint.MapIterationStore
	primary   string
	mu        sync.Mutex
	entries   map[string][]sessionlogs.Entry
	snapshots map[string]sessionlogs.Snapshot
}

func NewLocalArchive(primary string) *LocalArchive {
	return &LocalArchive{primary: primary, MapIterationStore: checkpoint.NewMapIterationStore(), entries: map[string][]sessionlogs.Entry{}, snapshots: map[string]sessionlogs.Snapshot{}}
}

func (a *LocalArchive) History(_ context.Context, id string) ([]sessionlogs.Entry, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.entries[id]), nil
}

func (a *LocalArchive) ReadSnapshot(id string) (sessionlogs.Snapshot, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	v := a.snapshots[id]
	v.Session = id
	v.Data = slices.Clone(v.Data)
	return v, nil
}

func (a *LocalArchive) CommitSnapshot(ctx context.Context, v sessionlogs.Snapshot) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.snapshots[v.Session].Generation != v.Generation {
		return errors.New("snapshot conflict")
	}
	v.Generation++
	v.Data = slices.Clone(v.Data)
	a.snapshots[v.Session] = v
	return nil
}

func (a *LocalArchive) Delete(ctx context.Context, id string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.entries, id)
	delete(a.snapshots, id)
	return a.MapIterationStore.Delete(ctx, id)
}

type turnKey struct{}

func (a *LocalArchive) Save(ctx context.Context, cp *checkpoint.Checkpoint) error {
	t, ok := ctx.Value(turnKey{}).(sessionlogs.Turn)
	_, subagent := sessionlogs.RunFromContext(ctx)
	if !ok || subagent || (cp != nil && cp.AgentID != "" && cp.AgentID != a.primary) {
		return a.MapIterationStore.Save(ctx, cp)
	}
	if cp == nil {
		return checkpoint.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	i := len(cp.Messages) - 1
	for i >= 0 && cp.Messages[i].Role() != schema.RoleUser {
		i--
	}
	if i < 0 {
		return errors.New("no user input")
	}
	entries := a.entries[cp.SessionID]
	for len(entries) > 0 && entries[len(entries)-1].ID == t.ID {
		entries = entries[:len(entries)-1]
	}
	for j, m := range cp.Messages[i:] {
		e, err := sessionlogs.Pending(t, m)
		if err != nil {
			return err
		}
		if j > 0 {
			e.Key = fmt.Sprintf("%s/%d", e.Key, j)
		}
		entries = append(entries, e)
	}
	if err := a.MapIterationStore.Save(ctx, cp); err != nil {
		return err
	}
	a.entries[cp.SessionID] = entries
	return nil
}

type state struct {
	Format                        int
	TreeVersion, Seen             uint64
	LastSuccess, PriorEnd, Failed string
	Notes                         map[string]note
}
type note struct {
	Goal     string
	Revision uint64
	Sources  []string
	Facts    []fact
}
type fact struct {
	Kind    string `json:"kind"`
	Text    string `json:"text"`
	Sources []int  `json:"sources"`
}

func group(id string, rev uint64) string { return fmt.Sprintf("%s@%d", id, rev) }

func load(v sessionlogs.Snapshot, entries []sessionlogs.Entry) (state, map[string]bool, error) {
	s := state{Format: 1, Notes: map[string]note{}}
	if len(v.Data) > 0 && (json.Unmarshal(v.Data, &s) != nil || s.Format != 1 || s.Notes == nil) {
		return state{}, nil, errors.New("invalid projection")
	}
	keys := make(map[string]string, len(entries))
	for _, e := range entries {
		keys[e.Key] = group(e.Goal, e.Revision)
	}
	if _, ok := keys[s.LastSuccess]; !ok {
		s.LastSuccess = s.PriorEnd
	}
	covered := map[string]bool{}
	for g, n := range s.Notes {
		if g != group(n.Goal, n.Revision) || !validFacts(n.Facts, len(n.Sources)) {
			return state{}, nil, errors.New("invalid summary")
		}
		for _, key := range n.Sources {
			if keys[key] != g || covered[key] {
				return state{}, nil, errors.New("history unavailable")
			}
			covered[key] = true
		}
	}
	return s, covered, nil
}
