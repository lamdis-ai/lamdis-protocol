package desk

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lamdis-ai/lamdis-protocol/node/internal/agent"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/cases"
)

// Engine reads documents into records and sorts replies. Every field must
// quote its document word for word, or it is dropped.
type Engine struct {
	NewModel func(maxTokens int) agent.Model
	Spent    func(what string, u agent.Usage)
}

func factSchema(desc string) map[string]any {
	return map[string]any{"type": "object", "description": desc, "properties": map[string]any{
		"value": map[string]any{"type": "string", "description": "the value, short. Dates as YYYY-MM-DD, money as a plain number."},
		"quote": map[string]any{"type": "string", "description": "the exact words in the document that state it, copied character for character (3 to 30 words)"},
		"doc":   map[string]any{"type": "string", "description": "the id of the document the quote is from"},
	}, "required": []string{"value", "quote", "doc"}}
}

func readSpec(w Workflow) agent.ToolSpec {
	props := map[string]any{}
	for _, f := range w.Fields {
		props[f.Name] = factSchema(f.Label + ": " + f.Desc)
	}
	kinds := []string{"other"}
	var kd []string
	for _, k := range w.Docs {
		kinds = append(kinds, k.Key)
		kd = append(kd, k.Key+" = "+k.Label)
	}
	return agent.ToolSpec{Name: "submit_record", Description: "Report what the documents state for this " + w.Noun + ". Call exactly once.",
		Parameters: map[string]any{"type": "object", "required": []string{"facts", "documents"}, "properties": map[string]any{
			"facts": map[string]any{"type": "object", "description": "Only values the documents state. Leave out anything they do not.", "properties": props},
			"documents": map[string]any{"type": "array", "description": "What each document is: " + strings.Join(kd, "; "),
				"items": map[string]any{"type": "object", "required": []string{"doc", "kind"}, "properties": map[string]any{
					"doc": map[string]any{"type": "string"}, "kind": map[string]any{"type": "string", "enum": kinds}}}},
		}}}
}

// Read extracts a workflow's fields from documents (texts by document id)
// and the message they came with, and says what each document is.
func (e *Engine) Read(ctx context.Context, w Workflow, docs []Doc, texts map[string]string, note string) (map[string]Fact, map[string]string, error) {
	src := map[string]string{}
	for k, v := range texts {
		src[k] = v
	}
	var b strings.Builder
	if strings.TrimSpace(note) != "" {
		src["note"] = note
		b.WriteString("=== document note (the message the files came with) ===\n" + note + "\n\n")
	}
	for _, d := range docs {
		t := src[d.ID]
		if t == "" {
			continue
		}
		if len(t) > 30000 {
			t = t[:30000]
		}
		fmt.Fprintf(&b, "=== document %s (%s) ===\n%s\n\n", d.ID, d.Name, t)
	}
	if b.Len() == 0 {
		return map[string]Fact{}, map[string]string{}, nil
	}
	sys := "You read paperwork for a " + w.Title + " desk: " + w.About + "\n\nReport each value the documents state, with the exact words that state it and the document id. Leave out anything they do not state; never estimate or fill a gap. Then say what each document is."
	v, err := e.structured(ctx, "desk-read", 4000, sys, b.String(), readSpec(w))
	if err != nil {
		return nil, nil, err
	}
	facts := map[string]Fact{}
	raw, _ := v["facts"].(map[string]any)
	for _, f := range w.Fields {
		m, _ := raw[f.Name].(map[string]any)
		if m == nil {
			continue
		}
		val, _ := m["value"].(string)
		q, _ := m["quote"].(string)
		doc, _ := m["doc"].(string)
		if src[doc] == "" || !cases.Contains(src[doc], q) {
			continue
		}
		val, err := Normalize(f, val)
		if err != nil || val == "" {
			continue
		}
		facts[f.Name] = Fact{Value: val, Quote: q, Doc: doc, By: "read"}
	}
	kinds := map[string]string{}
	valid := map[string]bool{}
	for _, k := range w.Docs {
		valid[k.Key] = true
	}
	if list, ok := v["documents"].([]any); ok {
		for _, it := range list {
			m, _ := it.(map[string]any)
			id, _ := m["doc"].(string)
			k, _ := m["kind"].(string)
			if valid[k] {
				kinds[id] = k
			}
		}
	}
	return facts, kinds, nil
}

// Sorted is what an incoming message means.
type Sorted struct {
	Kind    string `json:"kind"`   // "new", or a Reply.Kind
	Record  string `json:"record"` // matched record id
	Summary string `json:"summary"`
}

// Classify says whether a message opens a new record or answers one, and
// which. A record whose reference number appears in the message is matched
// without the model's help.
func (e *Engine) Classify(ctx context.Context, w Workflow, from, text string, open []*Record) (Sorted, error) {
	match := Match(w, text, open)
	if match == "" {
		match = MatchSender(w, from, open)
	}
	kinds := []string{"new", "update"}
	desc := []string{"new: someone on our side starting a new " + w.Noun, "update: more information or documents for an existing " + w.Noun}
	for _, r := range w.Replies {
		kinds = append(kinds, r.Kind)
		desc = append(desc, r.Kind+": "+r.Desc)
	}
	var list strings.Builder
	for _, r := range open {
		fmt.Fprintf(&list, "- id %s: %s (%s)", r.ID, r.Title(w), r.Status)
		for _, f := range w.Fields {
			if (f.Ref || f.Type == "email") && r.Get(f.Name) != "" {
				fmt.Fprintf(&list, ", %s %s", f.Name, r.Get(f.Name))
			}
		}
		list.WriteString("\n")
	}
	if list.Len() == 0 {
		list.WriteString("(none)\n")
	}
	if len(text) > 20000 {
		text = text[:20000]
	}
	spec := agent.ToolSpec{Name: "submit_kind", Description: "Say what this message is. Call exactly once.",
		Parameters: map[string]any{"type": "object", "required": []string{"kind", "summary"}, "properties": map[string]any{
			"kind":    map[string]any{"type": "string", "enum": kinds, "description": strings.Join(desc, "; ")},
			"record":  map[string]any{"type": "string", "description": "the id of the open record it is about, or empty"},
			"summary": map[string]any{"type": "string", "description": "one sentence: what the message says"},
		}}}
	v, err := e.structured(ctx, "desk-classify", 500, "You sort the mail of a "+w.Title+" desk.", "Open records:\n"+list.String()+"\nMessage from "+from+":\n"+text, spec)
	if err != nil {
		return Sorted{}, err
	}
	var s Sorted
	raw, _ := json.Marshal(v)
	json.Unmarshal(raw, &s)
	if match != "" {
		s.Record = match
		if s.Kind == "new" {
			s.Kind = "update"
		}
	} else {
		ok := false
		for _, r := range open {
			if r.ID == s.Record {
				ok = true
			}
		}
		if !ok {
			s.Record = ""
		}
	}
	return s, nil
}

// Match finds the one open record whose reference or email appears in text.
func Match(w Workflow, text string, open []*Record) string {
	t := " " + strings.ToLower(text) + " "
	var hits []string
	for _, r := range open {
		for _, f := range w.Fields {
			if !f.Ref {
				continue
			}
			v := strings.ToLower(r.Get(f.Name))
			if len(v) >= 5 && strings.Contains(t, v) {
				hits = append(hits, r.ID)
				break
			}
		}
	}
	if len(hits) == 1 {
		return hits[0]
	}
	return ""
}

// MatchSender finds the one open record whose email field is the sender's.
func MatchSender(w Workflow, from string, open []*Record) string {
	from = strings.ToLower(strings.TrimSpace(from))
	if i := strings.LastIndex(from, "<"); i >= 0 {
		from = strings.Trim(from[i:], "<>")
	}
	if !strings.Contains(from, "@") {
		return ""
	}
	var hits []string
	for _, r := range open {
		for _, f := range w.Fields {
			if f.Type == "email" && strings.EqualFold(r.Get(f.Name), from) {
				hits = append(hits, r.ID)
				break
			}
		}
	}
	if len(hits) == 1 {
		return hits[0]
	}
	return ""
}

func (e *Engine) structured(ctx context.Context, what string, maxOut int, system, user string, spec agent.ToolSpec) (map[string]any, error) {
	if e.NewModel == nil {
		return nil, fmt.Errorf("desk: no model")
	}
	msgs := []agent.Message{{Role: "system", Content: system}, {Role: "user", Content: user}}
	var last error
	for attempt := 0; attempt < 2; attempt++ {
		m := e.NewModel(maxOut)
		if m == nil {
			return nil, fmt.Errorf("desk: no model configured")
		}
		out, u, err := m.Complete(ctx, msgs, []agent.ToolSpec{spec})
		if e.Spent != nil {
			e.Spent(what, u)
		}
		if err != nil {
			return nil, err
		}
		raw := ""
		for _, tc := range out.ToolCalls {
			if tc.Function.Name == spec.Name {
				raw = tc.Function.Arguments
			}
		}
		if raw == "" {
			if i, j := strings.Index(out.Content, "{"), strings.LastIndex(out.Content, "}"); i >= 0 && j > i {
				raw = out.Content[i : j+1]
			}
		}
		var v map[string]any
		if raw == "" {
			last = fmt.Errorf("no %s call", spec.Name)
		} else if err := json.Unmarshal([]byte(raw), &v); err != nil {
			last = fmt.Errorf("arguments were not valid JSON")
		} else {
			return v, nil
		}
		msgs = append(msgs, out, agent.Message{Role: "user", Content: "That did not work (" + last.Error() + "). Call " + spec.Name + " exactly once with valid arguments."})
	}
	return nil, last
}
