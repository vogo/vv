package cli

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/vogo/vage/session/goal"
	"github.com/vogo/vage/session/tree"
)

func Goals(ctx context.Context, store tree.SessionTreeStore, id, command string, w io.Writer) error {
	s, ok := store.(tree.GoalStore)
	if !ok || id == "" || id == "new" || id == "list" {
		return fmt.Errorf("goals require a session ID and atomic tree store")
	}
	t, err := goal.Read(ctx, s, id)
	if err != nil {
		return err
	}
	out := json.NewEncoder(w)
	out.SetIndent("", "  ")
	op, arg, _ := strings.Cut(strings.TrimSpace(command), " ")
	arg = strings.TrimSpace(arg)
	c := tree.Change{Op: op, ID: arg}
	b := tree.Batch{Expected: t.Version, RequestID: rand.Text()}
	switch op {
	case "list":
		return out.Encode(goal.List(t))
	case "show":
		n := t.Nodes[arg]
		if n == nil || n.Type != tree.NodeGoal {
			return tree.ErrNotFound
		}
		return out.Encode(n)
	case "add":
		c = tree.Change{Op: "create", Title: arg, Select: true}
	case "apply":
		b = tree.Batch{}
		dec := json.NewDecoder(strings.NewReader(arg))
		dec.DisallowUnknownFields()
		if dec.Decode(&b) != nil || dec.Decode(&struct{}{}) != io.EOF {
			return tree.ErrInvalidArgument
		}
	case "complete":
		c.Approved = true
	case "pause", "cancel", "resume", "activate", "select", "upgrade":
	default:
		return fmt.Errorf("use list, show ID, add TITLE, select/activate/pause/resume/cancel/complete ID, upgrade or apply JSON")
	}
	if op != "apply" {
		b.Changes = []tree.Change{c}
	}
	r, err := s.Apply(ctx, id, b)
	if err != nil {
		return err
	}
	return out.Encode(r)
}
