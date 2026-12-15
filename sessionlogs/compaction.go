package sessionlogs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/vogo/largemodel/schema"
)

const compactionFile = "compaction.json"

// Turn identifies an occurrence, even when two turns share content addresses.
type Turn struct {
	ID       string   `json:"id"`
	Goal     string   `json:"goal,omitempty"`
	Revision uint64   `json:"revision,omitempty"`
	Changes  []string `json:"changes,omitempty"`
}
type turnKey struct{}

func WithTurn(ctx context.Context, t Turn) context.Context {
	return context.WithValue(ctx, turnKey{}, &t)
}

type Entry struct {
	Turn
	Key     string
	Message schema.Message
}

// History takes the final available iteration of each turn. Only the suffix
// beginning with the actual request belongs to this turn. Never replay injected
// prompts or copies of an earlier window.
func (s *Store) History(ctx context.Context, id string) ([]Entry, error) {
	if err := validateSessionID(id); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l, err := s.mainLog(id)
	if err != nil {
		return nil, err
	}
	snap, err := l.read()
	if err != nil || snap == nil {
		return nil, err
	}
	var order []string
	turns := map[string]record{}
	for _, r := range snap.ckpts {
		k := "legacy"
		if r.Turn != nil {
			k = r.Turn.ID
		}
		if _, ok := turns[k]; !ok {
			order = append(order, k)
		}
		turns[k] = r
	}
	var out []Entry
	for _, k := range order {
		r := turns[k]
		start := 0
		turn := Turn{ID: k}
		if r.Turn != nil {
			turn = *r.Turn
			start = len(r.Msgs) - 1
			for start >= 0 && snap.bodies[r.Msgs[start]].Role() != schema.RoleUser {
				start--
			}
			if start < 0 {
				return nil, errors.New("missing turn input")
			}
		}
		for j, msgID := range r.Msgs[start:] {
			m, ok := snap.bodies[msgID]
			if !ok {
				return nil, errors.New("missing history body")
			}
			if m.Role() == schema.RoleSystem {
				continue
			}
			out = append(out, Entry{Turn: turn, Key: fmt.Sprintf("%s/%d/%s", k, j, msgID), Message: m})
		}
	}
	return out, nil
}

type Snapshot struct {
	Generation uint64          `json:"generation"`
	Session    string          `json:"session"`
	Data       json.RawMessage `json:"data"`
}

func (s *Store) ReadSnapshot(id string) (Snapshot, error) {
	if err := validateSessionID(id); err != nil {
		return Snapshot{}, err
	}
	b, err := os.ReadFile(filepath.Join(s.sessionDir(id), compactionFile))
	if errors.Is(err, os.ErrNotExist) {
		return Snapshot{Session: id}, nil
	}
	if err != nil {
		return Snapshot{}, err
	}
	var v Snapshot
	if json.Unmarshal(b, &v) != nil || v.Session != id || v.Generation == 0 {
		return Snapshot{}, errors.New("invalid compaction snapshot")
	}
	return v, nil
}

// CommitSnapshot requires the caller's cross-process GoalStore lease.
func (s *Store) CommitSnapshot(ctx context.Context, v Snapshot) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := s.ReadSnapshot(v.Session)
	if err != nil {
		return err
	}
	if current.Generation != v.Generation {
		return errors.New("stale compaction snapshot")
	}
	v.Generation++
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	dir := s.sessionDir(v.Session)
	if err = os.MkdirAll(dir, dirPerm); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".compaction-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, compactionFile))
}

// Pending identifies the input before the first checkpoint of this turn.
func Pending(t Turn, m schema.Message) (Entry, error) {
	id, _, err := messageID(m)
	return Entry{Turn: t, Key: t.ID + "/0/" + id, Message: m}, err
}
