package goalintent

import (
	"regexp"
	"slices"
	"strings"
)

var (
	question           = regexp.MustCompile(`(?i)？|[?](?:$|[[:space:]，。；])|^(?:what|why|how|should|would|is|does)\b|^如何|怎么样|进度怎样|什么状态|是什么$|状态如何|进度如何|吗[。！]?$|^(?:请)?(?:查看|查询|看看|看下).*(?:进度|状态)`)
	conditional        = regexp.MustCompile("(?i)[\\x60\\\"“”‘’「」]|(?:^|[^a-z])'|'(?:[^a-z]|$)|如果|假如|假设|是否|并非|不能|\\b(?:if|unless)\\b")
	hypotheticalCreate = regexp.MustCompile(`(?i)^(?:请)?(?:如果|假如|假设|是否|解释|举例|示例|if\b|unless\b|explain\b)|["“‘「](?:创建|新建|新增|create\b)`)
	negativeCreate     = regexp.MustCompile(`(?i)(?:不要|别|禁止|不必|无需|不)(?:再)?(?:创建|新增|新建|添加|增加|生成)|(?:do not|don't|never) (?:create|add|start)`)
	replacement        = regexp.MustCompile(`(?i)换成|替换为|改成|\breplace\b`)
	readOnly           = regexp.MustCompile(`(?i)只读|(?:别|不要|不得|不|禁止)(?:修改|改|写入|编辑)|read[- ]only|不要删除|禁止删除|别删除|(?:do not|don't|no) (?:edit|write|modify|change)`)
)

// Message-wide cautions deliberately apply across clauses. Local read-only
// wording is also retained so a refinement cannot affect a different goal.
type message struct {
	text                          string
	question, uncertain, readOnly bool
	forbidCreate, replacement     bool
	clauses                       []clause
}

type clause struct {
	text     string
	readOnly bool
}

func analyze(text string, changes bool) message {
	m := message{text: text, question: question.MatchString(text), readOnly: readOnly.MatchString(text)}
	if !changes || m.question {
		return m
	}
	m.uncertain = conditional.MatchString(text)
	m.forbidCreate = negativeCreate.MatchString(text) || hypotheticalCreate.MatchString(text)
	m.replacement = replacement.MatchString(text)
	for _, part := range strings.FieldsFunc(text, func(r rune) bool { return strings.ContainsRune("，,。；;！!\n", r) }) {
		if q := strings.TrimSpace(part); q != "" {
			m.clauses = append(m.clauses, clause{text: q, readOnly: m.readOnly && readOnly.MatchString(q)})
		}
	}
	return m
}

// Simple commands must consume the entire target and clause. Only edits
// with a payload need a dedicated matcher.
var commands = map[string]struct{ prefix, suffix []string }{
	"pause":    {prefix: []string{"暂停", "搁置", "pause "}, suffix: []string{"先放着", "放一放", "暂停"}},
	"cancel":   {prefix: []string{"取消", "撤回", "cancel "}, suffix: []string{"不用查了", "取消"}},
	"resume":   {prefix: []string{"恢复", "继续", "resume ", "continue "}},
	"activate": {prefix: []string{"激活", "activate "}},
	"select":   {prefix: []string{"切换到", "选择", "继续", "select ", "switch to ", "continue "}},
}

func matches(clause, target string, in intent) bool {
	s := strings.TrimSuffix(strings.TrimSpace(strings.TrimPrefix(clause, "请")), ".")
	if rule, ok := commands[in.Op]; ok {
		rest, starts := strings.CutPrefix(s, target)
		return starts && slices.Contains(rule.suffix, strings.TrimSpace(rest)) || exactValue(s, target, rule.prefix...)
	}
	if in.Op == "replace" && strings.HasPrefix(strings.ToLower(s), "replace ") {
		rest, ok := strings.CutPrefix(s[len("replace "):], target)
		return ok && exactValue(strings.TrimSpace(rest), in.Title, "with ")
	}
	s = strings.TrimPrefix(strings.TrimPrefix(s, "将"), "把")
	rest, ok := strings.CutPrefix(s, target)
	if !ok {
		return false
	}
	rest = strings.TrimSpace(rest)
	switch in.Op {
	case "replace":
		return exactValue(rest, in.Title, "换成", "替换为", "改成")
	case "refine":
		if in.Objective != "" {
			return exactValue(rest, in.Objective, "的范围缩小到", "范围缩小到", "只查", "只做", "限定为", "narrow to ")
		}
		if len(in.Constraints) > 0 {
			return exactValue(rest, strings.Join(in.Constraints, "、"), "增加约束", "追加约束", "add constraint ")
		}
		return rest == "只读" || rest == "设为只读" || rest == "read-only"
	default:
		return false
	}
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
