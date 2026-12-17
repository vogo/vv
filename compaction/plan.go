package compaction

import (
	"crypto/sha256"
	"fmt"

	"github.com/vogo/largemodel/schema"
	"github.com/vogo/vage/memory"
	"github.com/vogo/vage/session/tree"
	"github.com/vogo/vv/sessionlogs"
)

type planner struct {
	model        string
	window, keep int
	policy       memory.CompactionPolicy
}

type plan struct {
	report      Report
	event       uint64 // A new event must be acknowledged even without model work.
	fingerprint string
	candidates  []sessionlogs.Entry
	groups      map[string][]sessionlogs.Entry
}

func (v *view) measure(t *tree.SessionTree) (int, int, []sessionlogs.Entry) {
	h, d := 0, 0
	var raw []sessionlogs.Entry
	for _, e := range v.entries {
		n := tokens(e.Message)
		d += n
		if e.Key == v.state.LastSuccess {
			d = 0
		}
		if !v.covered[e.Key] {
			raw = append(raw, e)
			h += n
		}
	}
	for _, note := range v.state.Notes {
		if n := t.Nodes[note.Goal]; note.Goal == "" || n != nil && n.Revision == note.Revision && n.Status != tree.StatusDone && n.Status != tree.StatusCancelled && n.Status != tree.StatusSuperseded {
			h += factTokens(note.Facts)
		}
	}
	return h, d, raw
}

// plan reads a frozen view without consulting the archive, clock or model.
func (p planner) plan(t *tree.SessionTree, v *view, force string, inspect bool) plan {
	before, delta, raw := v.measure(t)
	out := plan{report: Report{Before: before, After: before, Delta: delta, Result: "skipped"}}
	if !inspect && t.LastCompactionEventVersion > v.state.Seen {
		out.event = t.LastCompactionEventVersion
	}
	reason := force
	if reason == "" {
		reason = p.policy.Reason(before, delta, out.event != 0)
	}
	if before > p.window*9/10 && reason != "manual" {
		reason = "emergency"
	}
	if reason == "" {
		if inspect {
			out.report.Reason = "inspect"
		}
		return out
	}
	out.report.Reason = reason
	keep := p.keep
	if reason == "emergency" {
		keep = min(1, keep)
	}
	ms := make([]schema.Message, len(raw))
	for i, e := range raw {
		ms[i] = e.Message
	}
	_, end := memory.CompactionRange(ms, keep)
	if end == 0 {
		return out
	}

	// Fingerprint in transcript order, independently of group execution order.
	hash := sha256.New()
	groups := map[string][]sessionlogs.Entry{}
	for i, e := range raw[:end] {
		key := group(e.Goal, e.Revision)
		if len(groups) == 24 && groups[key] == nil {
			end = i
			break
		}
		_, _ = fmt.Fprintln(hash, key, e.Key)
		groups[key] = append(groups[key], e)
	}
	fingerprint := fmt.Sprintf("%x/%d/%s", hash.Sum(nil), p.window, p.model)
	if force == "" && fingerprint == v.state.Failed {
		return out
	}
	out.fingerprint = fingerprint
	out.groups = groups
	out.candidates = raw[:end]
	return out
}
