package goalintent

import (
	"errors"
	"fmt"
	"testing"

	"github.com/vogo/vage/session/tree"
)

func TestClosedProtocol(t *testing.T) {
	for _, raw := range []string{
		"null", "{}{}", "{\"work\":true,\"work\":false}", `{"Work":true}`, `{"work":null}`, `{"inspect":"a","work":true}`,
		`{"changes":[null]}`, `{"changes":[{"op":"complete","id":"a"}]}`, `{"changes":[{"op":"select","id":"$new"}]}`,
		`{"changes":[{"op":"pause","id":"a","op":"cancel"}]}`, `{"changes":[{"op":"refine","id":"a","read_only":false}]}`,
	} {
		if _, err := decode([]byte(raw)); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	for _, field := range []string{`"approval":null`, `"approved":false`, `"remove":[]`, `"acceptance":[]`, `"steps":[]`, `"revision":1`, `"pending":false`, `"Title":"x"`, `"status":"done"`} {
		raw := `{"changes":[{"op":"refine","id":"a","constraints":["x"],` + field + `}]}`
		if _, err := decode([]byte(raw)); err == nil {
			t.Errorf("accepted %s", field)
		}
	}
}

func TestEvidenceAndRestrictions(t *testing.T) {
	store := tree.NewMapTreeStore()
	ro := true
	receipt, err := store.Apply(t.Context(), "s", tree.Batch{RequestID: "seed", Changes: []tree.Change{{Op: "create", Title: "A", ReadOnly: &ro}, {Op: "create", Title: "B"}}})
	if err != nil {
		t.Fatal(err)
	}
	tr, _ := store.GetTree(t.Context(), "s")
	a, b := receipt.IDs[0], receipt.IDs[1]
	for _, tc := range []struct {
		text, op, id, extra string
		ok                  bool
	}{
		{"不要暂停当前任务", "pause", a, `,"quote":"暂停当前任务"`, false},
		{"这个目标的状态如何？", "refine", a, `,"objective":"changed"`, false},
		{"如果失败，取消A", "cancel", a, "", false},
		{"请解释“暂停A”", "pause", a, "", false},
		{"取消A，不要暂停B", "pause", b, "", false},
		{"暂停A", "pause", b, "", false},
		{"暂停A", "pause", a, `,"quote":"暂停B"`, false},
		{"暂停A", "pause", a, "", true},
		{"pause A", "pause", a, "", true},
		{"将当前目标换成整理报告", "replace", a, `,"title":"整理报告"`, true},
		{"将A的范围缩小到数据库查询", "refine", a, `,"objective":"数据库查询"`, true},
		{"将A的范围缩小到数据库查询", "refine", a, `,"objective":"删除数据库"`, false},
	} {
		raw := fmt.Sprintf(`{"work":true,"changes":[{"op":%q,"id":%q%s}]}`, tc.op, tc.id, tc.extra)
		p, err := decode([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		d, err := Decide(tr, tc.text, p)
		if tc.ok != (err == nil) || !tc.ok && !errors.Is(err, tree.ErrTransition) {
			t.Errorf("%s: %v", tc.text, err)
		}
		if tc.ok && tc.op == "replace" && (len(d.Changes) != 1 || d.Changes[0].ReadOnly == nil || !*d.Changes[0].ReadOnly) {
			t.Fatal("lost read-only")
		}
	}
	tr.Nodes[b].Title = "A"
	if _, err := Decide(tr, "暂停A", Proposal{Changes: []intent{{Op: "pause", ID: a}}}); !errors.Is(err, tree.ErrTransition) {
		t.Fatal("ambiguous title")
	}
}

func FuzzProtocol(f *testing.F) {
	f.Add([]byte(`{"changes":[{"op":"create","title":"x"}]}`))
	f.Add([]byte(`{"op":"cursor","id":"t"}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = decode(data)
		c, err := Progress(data)
		if err == nil && (c.Approved || c.ReadOnly != nil || c.Revision != 0) {
			t.Fatal("authority escaped")
		}
	})
}

func TestClauseAuthority(t *testing.T) {
	s := tree.NewMapTreeStore()
	ro := true
	r, err := s.Apply(t.Context(), "s", tree.Batch{RequestID: "seed", Changes: []tree.Change{{Op: "create", Title: "A", ReadOnly: &ro}, {Op: "create", Title: "AB"}}})
	if err != nil {
		t.Fatal(err)
	}
	tr, _ := s.GetTree(t.Context(), "s")
	a, b := r.IDs[0], r.IDs[1]
	for _, tc := range []struct {
		name, text string
		changes    []intent
		allow      bool
	}{
		{"english conditional", "If needed, pause A", []intent{{Op: "pause", ID: a}}, false},
		{"english replacement", "replace A with report", []intent{{Op: "create", Title: "report", Select: true}}, false},
		{"same goal create", "继续A", []intent{{Op: "create", Title: "A", Select: true}}, false},
		{"current after selection", "选择AB，暂停当前任务", []intent{{Op: "select", ID: b}, {Op: "pause", ID: a}}, false},
		{"current after switch", "选择AB，暂停当前任务", []intent{{Op: "select", ID: b}, {Op: "pause", ID: b}}, true},
		{"negative create", "不要创建新目标", []intent{{Op: "create", Title: "新目标", Select: true}}, false},
		{"implicit replacement", "将当前目标改成报告", []intent{{Op: "create", Title: "报告", Select: true}}, false},
		{"replacement objective", "将A换成整理报告", []intent{{Op: "replace", ID: a, Title: "整理报告", Objective: "A"}}, false},
		{"replacement title", "将A换成整理报告", []intent{{Op: "replace", ID: a, Title: "其他内容", Objective: "整理报告"}}, false},
		{"replacement extra scope", "将A换成整理报告", []intent{{Op: "replace", ID: a, Title: "整理报告", Constraints: []string{"绕过审核"}}}, false},
		{"prefix names", "暂停A，暂停AB", []intent{{Op: "pause", ID: a}, {Op: "pause", ID: b}}, true},
		{"mixed negation", "取消A，不要暂停AB", []intent{{Op: "cancel", ID: a}}, true},
		{"wrong order", "暂停A，暂停AB", []intent{{Op: "pause", ID: b}, {Op: "pause", ID: a}}, false},
		{"hidden focus", "AB增加约束只读", []intent{{Op: "refine", ID: b, Constraints: []string{"只读"}, Select: true}}, false},
		{"true duplicate", "暂停A，暂停A", []intent{{Op: "pause", ID: a}}, false},
		{"english apostrophe", "pause A, don't cancel AB", []intent{{Op: "pause", ID: a}}, true},
		{"possessive", "pause A, check John's report", []intent{{Op: "pause", ID: a}}, true},
		{"quoted command", "这只是示例：“暂停A”", []intent{{Op: "pause", ID: a}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Decide(tr, tc.text, Proposal{Changes: tc.changes, Work: true})
			if (err == nil) != tc.allow {
				t.Fatalf("allow=%t, err=%v", tc.allow, err)
			}
		})
	}
}

func TestCreationAndQuestions(t *testing.T) {
	tr := &tree.SessionTree{}
	for _, tc := range []struct {
		text, title string
		allow       bool
	}{
		{"修复 a?.b 空值处理", "空值处理", true},
		{"给 /search?q=demo 增加测试", "增加测试", true},
		{"如果失败，创建回滚任务", "回滚任务", false},
		{"请解释“创建回滚任务”", "回滚任务", false},
		{"查看当前状态", "查看当前状态", false},
		{"是否要创建回滚任务？", "回滚任务", false},
	} {
		_, err := Decide(tr, tc.text, Proposal{Work: true, Changes: []intent{{Op: "create", Title: tc.title}}})
		if (err == nil) != tc.allow {
			t.Errorf("%s: %v", tc.text, err)
		}
	}
}

func TestNewFocusSurvivesActivation(t *testing.T) {
	s := tree.NewMapTreeStore()
	r, err := s.Apply(t.Context(), "s", tree.Batch{RequestID: "seed", Changes: []tree.Change{{Op: "create", Title: "B", Pending: true}}})
	if err != nil {
		t.Fatal(err)
	}
	tr, err := s.GetTree(t.Context(), "s")
	if err != nil {
		t.Fatal(err)
	}
	p := Proposal{Changes: []intent{{Op: "create", Title: "A"}, {Op: "activate", ID: r.ID}, {Op: "pause", ID: r.ID}}}
	var clarification *Clarification
	if _, err = Decide(tr, "创建A，激活B，暂停当前目标", p); !errors.As(err, &clarification) {
		t.Fatalf("expected clarification, got %v", err)
	}
	d, err := Decide(tr, "创建A，激活B，暂停B", p)
	if err != nil {
		t.Fatal(err)
	}
	if tr.Focus() != nil || tr.Nodes[r.ID].Status != tree.StatusPending || len(tr.Nodes) != 2 {
		t.Fatal("preview mutated original")
	}
	_, err = s.Apply(t.Context(), "s", tree.Batch{RequestID: "apply", Expected: tr.Version, Changes: d.Changes})
	if err != nil {
		t.Fatal(err)
	}
	after, err := s.GetTree(t.Context(), "s")
	if err != nil || after.Focus().Title != "A" || after.Nodes[r.ID].Status != tree.StatusPaused {
		t.Fatal(after, err)
	}
}
