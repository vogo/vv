package goalintent

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/vogo/vage/session/tree"
)

func evidenceTree(t *testing.T) (*tree.SessionTree, []string) {
	t.Helper()
	s := tree.NewMapTreeStore()
	r, err := s.Apply(t.Context(), "s", tree.Batch{RequestID: "seed", Changes: []tree.Change{
		{Op: "create", Title: "A"},
		{Op: "create", Title: "AB"},
		{Op: "create", Title: "C"},
		{Op: "pause", ID: "$new"},
		{Op: "create", Title: "D", Pending: true},
	}})
	if err != nil {
		t.Fatal(err)
	}
	tr, err := s.GetTree(t.Context(), "s")
	if err != nil {
		t.Fatal(err)
	}
	return tr, []string{r.IDs[0], r.IDs[1], r.IDs[2], r.IDs[4]}
}

func TestEvidenceLineage(t *testing.T) {
	tr, ids := evidenceTree(t)
	a, b := ids[0], ids[1]
	p := Proposal{Changes: []intent{
		{Op: "select", ID: b, Quote: " 选择AB "},
		{Op: "refine", ID: b, Constraints: []string{"只读"}},
		{Op: "refine", ID: a, Objective: "索引"},
	}}
	d, err := Decide(tr, "先说明， 选择AB ； 当前任务追加约束只读\n"+a+"只查索引", p)
	if err != nil {
		t.Fatal(err)
	}
	want := []Evidence{
		{Operation: "select", TargetID: b, Reference: ByTitle, Clause: 2, Quote: "选择AB"},
		{Operation: "refine", TargetID: b, Reference: ByFocus, Clause: 3, Quote: "当前任务追加约束只读", ReadOnly: true},
		{Operation: "refine", TargetID: a, Reference: ByID, Clause: 4, Quote: a + "只查索引"},
	}
	if len(d.Evidence) != len(want) || len(d.Changes) != len(want) {
		t.Fatal("incomplete evidence")
	}
	for i, ev := range d.Evidence {
		if ev != want[i] || d.Changes[i].ID != ev.TargetID || d.Changes[i].Op != ev.Operation {
			t.Fatalf("step %d: %+v", i, ev)
		}
	}
	if !d.ReadOnly || d.Changes[1].ReadOnly == nil || !*d.Changes[1].ReadOnly || d.Changes[2].ReadOnly != nil || tr.Focus().ID != a || tr.Nodes[b].Goal.ReadOnly {
		t.Fatal("restriction escaped its scope")
	}
	data, err := json.Marshal(d)
	if err != nil || strings.Contains(string(data), "当前任务") {
		t.Fatal("raw evidence serialized")
	}
}

func TestMessageAndContinuationEvidence(t *testing.T) {
	d, err := Decide(&tree.SessionTree{}, "只读分析延迟", Proposal{Changes: []intent{{Op: "create", Title: "延迟"}}})
	if err != nil || len(d.Evidence) != 1 || d.Evidence[0] != (Evidence{Operation: "create", Reference: ByMessage, Quote: "只读分析延迟", ReadOnly: true}) {
		t.Fatal(d, err)
	}
	tr, ids := evidenceTree(t)
	tr.Cursor = ""
	tr.Nodes[ids[1]].Status = tree.StatusPaused
	d, err = Resolve(t.Context(), nil, tr, "继续")
	if err != nil || !d.Work || len(d.Evidence) != 1 || d.Evidence[0] != (Evidence{Operation: "select", TargetID: ids[0], Reference: ByContinuation, Quote: "继续"}) {
		t.Fatal(d, err)
	}
	if _, err = decode([]byte(`{"changes":[{"op":"pause","id":"a","evidence":{"clause":1}}]}`)); !errors.Is(err, tree.ErrInvalidArgument) {
		t.Fatal("model supplied host evidence")
	}
}

// The corpus evaluates authorization given a fixed model proposal. A decoder
// error or illegal tree transition must not count as successful clarification.
func TestIntentCorpus(t *testing.T) {
	tr, ids := evidenceTree(t)
	replace := strings.NewReplacer("$A", ids[0], "$B", ids[1], "$C", ids[2], "$D", ids[3])
	data, err := os.ReadFile("testdata/intent.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var valid, invalid, falseAccept, falseReject int
	line := 0
	for raw := range strings.Lines(string(data)) {
		line++
		var tc struct {
			Text, Want string
			Proposal   json.RawMessage
		}
		if err := json.Unmarshal([]byte(replace.Replace(raw)), &tc); err != nil {
			t.Fatalf("line %d: %v", line, err)
		}
		p, err := decode(tc.Proposal)
		if err != nil || len(p.Changes) == 0 {
			t.Fatalf("line %d: invalid fixture %v", line, err)
		}
		d, err := Decide(tr, tc.Text, p)
		var clarification *Clarification
		if err != nil && !errors.As(err, &clarification) {
			t.Fatalf("line %d: unexpected error %v", line, err)
		}
		if err != nil && (len(d.Changes) != 0 || len(d.Evidence) != 0 || d.Work) {
			t.Fatalf("line %d: partial decision", line)
		}
		switch tc.Want {
		case "allow":
			valid++
			if err != nil || len(d.Changes) != len(p.Changes) || len(d.Evidence) != len(p.Changes) {
				falseReject++
				t.Errorf("line %d: false rejection %v", line, err)
			}
		case "clarify":
			invalid++
			if err == nil {
				falseAccept++
				t.Errorf("line %d: false authorization", line)
			}
		default:
			t.Fatalf("line %d: unknown label", line)
		}
	}
	if valid == 0 || invalid == 0 {
		t.Fatal("both labels required")
	}
	t.Logf("false authorization %d/%d (%.2f%%), false rejection %d/%d (%.2f%%)", falseAccept, invalid, 100*float64(falseAccept)/float64(invalid), falseReject, valid, 100*float64(falseReject)/float64(valid))
}
