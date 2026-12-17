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

// TurnFromContext shares the same attribution across archive backends.
func TurnFromContext(ctx context.Context) (Turn, bool) {
	t, _ := ctx.Value(turnKey{}).(*Turn)
	if t == nil {
		return Turn{}, false
	}
	return *t, true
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
		turn := Turn{ID: k}
		if r.Turn != nil {
			turn = *r.Turn
		}
		entries, err := extractEntries(turn, len(r.Msgs), r.Turn == nil, func(i int) (schema.Message, string, bool) {
			id := r.Msgs[i]
			m, ok := snap.bodies[id]
			return m, id, ok
		})
		if err != nil {
			return nil, err
		}
		out = append(out, entries...)
	}
	return out, nil
}

// ExtractTurnEntries retains only the current input and its non-system suffix.
func ExtractTurnEntries(turn Turn, messages []schema.Message) ([]Entry, error) {
	return extractEntries(turn, len(messages), false, func(i int) (schema.Message, string, bool) { return messages[i], "", true })
}

// Walk backwards only through the current suffix. File-backed checkpoints may
// reference a long prefix and already carry the IDs used by saved snapshots.
func extractEntries(turn Turn, count int, legacy bool, at func(int) (schema.Message, string, bool)) ([]Entry, error) {
	start := 0
	if !legacy {
		start = count - 1
		for ; start >= 0; start-- {
			m, _, ok := at(start)
			if !ok {
				return nil, errors.New("missing history body")
			}
			if m.Role() == schema.RoleUser {
				break
			}
		}
		if start < 0 {
			return nil, errors.New("missing turn input")
		}
	}
	out := make([]Entry, 0, count-start)
	for i := start; i < count; i++ {
		m, id, ok := at(i)
		if !ok {
			return nil, errors.New("missing history body")
		}
		if m.Role() == schema.RoleSystem {
			continue
		}
		if id == "" {
			var err error
			id, _, err = messageID(m)
			if err != nil {
				return nil, err
			}
		}
		out = append(out, entryAt(turn, i-start, id, m))
	}
	return out, nil
}

func entryAt(t Turn, index int, id string, m schema.Message) Entry {
	return Entry{Turn: t, Key: fmt.Sprintf("%s/%d/%s", t.ID, index, id), Message: m}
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
	return entryAt(t, 0, id, m), err
}
