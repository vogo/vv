package goalintent

import (
	"strings"

	"github.com/vogo/vage/session/goal"
	"github.com/vogo/vage/session/tree"
)

func splitClauses(text string) []string {
	return strings.FieldsFunc(text, func(r rune) bool { return strings.ContainsRune("，,。；;！!\n", r) })
}

// Return a unique full-clause position. Comparing positions preserves user
// order and distinguishes names like A and AB without substring counting.
func evidence(t *tree.SessionTree, n, focus *tree.TreeNode, clauses []string, in intent) int {
	aliases := []string{n.ID}
	unique := n.Title != "当前任务" && n.Title != "当前目标" && !strings.EqualFold(n.Title, "current goal") && !strings.EqualFold(n.Title, "current task")
	for _, item := range goal.List(t).Items {
		if item.ID != n.ID && (strings.EqualFold(item.Title, n.Title) || strings.EqualFold(item.ID, n.Title)) {
			unique = false
		}
	}
	if unique && strings.TrimSpace(n.Title) != "" {
		aliases = append(aliases, n.Title)
	}
	if focus == n {
		aliases = append(aliases, "当前目标", "当前任务", "current goal", "current task")
	}
	match := -1
	for i, raw := range clauses {
		clause := strings.TrimSpace(raw)
		if in.Quote != "" && strings.TrimSpace(in.Quote) != clause {
			continue
		}
		for _, alias := range aliases {
			if matches(clause, alias, in) {
				if match >= 0 {
					return -1
				}
				match = i
				break
			}
		}
	}
	return match
}

func matches(clause, target string, in intent) bool {
	s := strings.TrimSpace(strings.TrimPrefix(clause, "请"))
	s = strings.TrimSuffix(s, ".")
	// Keep the target literal, including punctuation, and bound both sides.
	rest, startsWithTarget := strings.CutPrefix(s, target)
	if startsWithTarget {
		tail := strings.TrimSpace(rest)
		if in.Op == "pause" && (tail == "先放着" || tail == "放一放" || tail == "暂停") {
			return true
		}
		if in.Op == "cancel" && (tail == "不用查了" || tail == "取消") {
			return true
		}
	}
	var verbs []string
	switch in.Op {
	case "pause":
		verbs = []string{"暂停", "搁置", "pause "}
	case "cancel":
		verbs = []string{"取消", "撤回", "cancel "}
	case "resume":
		verbs = []string{"恢复", "继续", "resume ", "continue "}
	case "activate":
		verbs = []string{"激活", "activate "}
	case "select":
		verbs = []string{"切换到", "选择", "继续", "select ", "switch to ", "continue "}
	case "refine", "replace":
		if in.Op == "replace" {
			if (in.Objective != "" && in.Objective != in.Title) || len(in.Constraints) > 0 || len(in.Acceptance) > 0 {
				return false
			}
			if strings.HasPrefix(strings.ToLower(s), "replace ") {
				rest, ok := strings.CutPrefix(s[len("replace "):], target)
				return ok && exactValue(strings.TrimSpace(rest), in.Title, "with ")
			}
		}
		s = strings.TrimPrefix(strings.TrimPrefix(s, "将"), "把")
		rest, ok := strings.CutPrefix(s, target)
		if !ok {
			return false
		}
		rest = strings.TrimSpace(rest)
		if in.Op == "replace" {
			return exactValue(rest, in.Title, "换成", "替换为", "改成")
		}
		if in.Objective != "" {
			return exactValue(rest, in.Objective, "的范围缩小到", "范围缩小到", "只查", "只做", "限定为", "narrow to ")
		}
		if len(in.Constraints) == 0 {
			return rest == "只读" || rest == "设为只读" || rest == "read-only"
		}
		return exactValue(rest, strings.Join(in.Constraints, "、"), "增加约束", "追加约束", "add constraint ")
	}
	return exactValue(s, target, verbs...)
}

func exactValue(s, value string, verbs ...string) bool {
	if strings.TrimSpace(value) == "" {
		return false
	}
	for _, verb := range verbs {
		if len(s) >= len(verb) && strings.EqualFold(s[:len(verb)], verb) && strings.TrimSpace(s[len(verb):]) == value {
			return true
		}
	}
	return false
}
