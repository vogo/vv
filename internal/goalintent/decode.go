// Package goalintent translates untrusted proposals to a bounded set of goal commands.
package goalintent

import (
	"bytes"
	"encoding/json"
	"io"
	"slices"
	"strings"

	"github.com/vogo/vage/session/tree"
)

type Proposal struct {
	Work    bool
	Inspect string
	Changes []intent
}

type intent struct {
	Op, ID, Title, Objective, Quote string
	Constraints, Acceptance         []string
	Select                          bool
	ReadOnly                        *bool `json:"read_only"`
}

// Decode keys before unmarshalling into structs. encoding/json alone accepts
// duplicate and case-insensitive fields, including zero-valued authority flags.
func object(data []byte) (map[string]json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return nil, tree.ErrInvalidArgument
	}
	fields := map[string]json.RawMessage{}
	for d.More() {
		tok, err := d.Token()
		k, ok := tok.(string)
		var raw json.RawMessage
		if err != nil || !ok || fields[k] != nil || d.Decode(&raw) != nil || string(raw) == "null" {
			return nil, tree.ErrInvalidArgument
		}
		fields[k] = raw
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') || d.Decode(new(any)) != io.EOF {
		return nil, tree.ErrInvalidArgument
	}
	return fields, nil
}

func allowed(fields map[string]json.RawMessage, keys string) bool {
	names := strings.Fields(keys)
	for k := range fields {
		if !slices.Contains(names, k) {
			return false
		}
	}
	return true
}

var operations = map[string]string{
	"create":   "title objective constraints acceptance select read_only",
	"select":   "id quote",
	"resume":   "id quote",
	"activate": "id quote select",
	"pause":    "id quote",
	"cancel":   "id quote",
	"refine":   "id quote objective constraints select read_only",
	"replace":  "id quote title objective select read_only",
}

func decode(data []byte) (Proposal, error) {
	var envelope struct {
		Work    bool
		Inspect string
		Changes []json.RawMessage
	}
	fields, err := object(data)
	if err != nil || !allowed(fields, "work inspect changes") || json.Unmarshal(data, &envelope) != nil || len(envelope.Changes) > tree.MaxNodes {
		return Proposal{}, tree.ErrInvalidArgument
	}
	p := Proposal{Work: envelope.Work, Inspect: envelope.Inspect}
	if p.Inspect != "" && (strings.TrimSpace(p.Inspect) == "" || p.Work || len(envelope.Changes) > 0) {
		return Proposal{}, tree.ErrInvalidArgument
	}
	for _, raw := range envelope.Changes {
		f, err := object(raw)
		var c intent
		if err != nil || json.Unmarshal(raw, &c) != nil {
			return Proposal{}, tree.ErrInvalidArgument
		}
		keys, ok := operations[c.Op]
		if !ok || !allowed(f, "op "+keys) {
			return Proposal{}, tree.ErrInvalidArgument
		}
		if c.Op != "create" && (strings.TrimSpace(c.ID) == "" || c.ID == "$new") {
			return Proposal{}, tree.ErrInvalidArgument
		}
		if (c.Op == "create" || c.Op == "replace") && strings.TrimSpace(c.Title) == "" {
			return Proposal{}, tree.ErrInvalidArgument
		}
		for _, items := range [][]string{c.Constraints, c.Acceptance} {
			for _, s := range items {
				if strings.TrimSpace(s) == "" {
					return Proposal{}, tree.ErrInvalidArgument
				}
			}
		}
		if c.Op != "create" && c.ReadOnly != nil && !*c.ReadOnly {
			return Proposal{}, tree.ErrTransition
		}
		if c.Op == "refine" && c.Objective != "" && len(c.Constraints) > 0 {
			return Proposal{}, tree.ErrInvalidArgument
		}
		if c.Op == "refine" && c.Objective == "" && len(c.Constraints) == 0 && c.ReadOnly == nil {
			return Proposal{}, tree.ErrInvalidArgument
		}
		p.Changes = append(p.Changes, c)
	}
	return p, nil
}

// Progress accepts only the tool's own fields. The caller binds owner and
// revision from the current active scope before applying this command.
func Progress(data []byte) (tree.Change, error) {
	var p struct {
		Op, ID, Reason, Title, Criterion, Ref string
		Status                                tree.NodeStatus
	}
	f, err := object(data)
	if err != nil || json.Unmarshal(data, &p) != nil {
		return tree.Change{}, tree.ErrInvalidArgument
	}
	keys := map[string]string{"progress": "reason", "evidence": "criterion ref", "add_task": "title", "task": "id status", "cursor": "id"}[p.Op]
	if keys == "" || !allowed(f, "op "+keys) {
		return tree.Change{}, tree.ErrInvalidArgument
	}
	for _, key := range strings.Fields(keys) {
		var value string
		if json.Unmarshal(f[key], &value) != nil || strings.TrimSpace(value) == "" {
			return tree.Change{}, tree.ErrInvalidArgument
		}
	}
	return tree.Change{Op: p.Op, ID: p.ID, Reason: p.Reason, Title: p.Title, Criterion: p.Criterion, Ref: p.Ref, Status: p.Status}, nil
}
