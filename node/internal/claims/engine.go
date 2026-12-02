package claims

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/lamdis-ai/lamdis-protocol/node/internal/agent"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/cases"
)

// Engine is the part that reads. It answers through fixed tool shapes and
// every fact it returns must quote the document it came from, word for word,
// or it is dropped.
type Engine struct {
	NewModel func(maxTokens int) agent.Model
	Spent    func(what string, u agent.Usage)
}

func fact(desc string) map[string]any {
	return map[string]any{"type": "object", "description": desc, "properties": map[string]any{
		"value": map[string]any{"type": "string", "description": "the fact, short. Dates as YYYY-MM-DD. Money as a plain number."},
		"quote": map[string]any{"type": "string", "description": "the exact words in the document that state it, copied character for character (3 to 30 words)"},
		"doc":   map[string]any{"type": "string", "description": "the id of the document the quote is from"},
	}, "required": []string{"value", "quote", "doc"}}
}

// Fields the reader may fill, with what each means.
var Fields = []struct {
	Name string `json:"name"`
	Desc string `json:"desc"`
}{
	{"carrier", "the motor carrier that hauled the freight (not the broker or shipper)"},
	{"carrier_email", "the carrier's claims email address, if a document gives one"},
	{"bol", "bill of lading number"},
	{"pro", "the carrier's PRO or tracking number"},
	{"ship_date", "pickup or ship date"},
	{"delivery_date", "date delivered"},
	{"origin", "origin city and state"},
	{"destination", "destination city and state"},
	{"consignee", "who received the freight"},
	{"commodity", "what the freight was"},
	{"pieces", "number of pieces, pallets or cartons"},
	{"weight", "shipment weight"},
	{"description", "what was lost, short or damaged, and how, in one or two plain sentences; quote the document that says it"},
	{"exceptions", "exceptions written on the delivery receipt, word for word"},
	{"amount", "the value of the lost or damaged goods from the commercial invoice or repair estimate, as a number"},
	{"claimant", "the company making the claim (the shipper or broker who owns or paid for the freight)"},
}

var readSpec = func() agent.ToolSpec {
	props := map[string]any{}
	for _, f := range Fields {
		props[f.Name] = fact(f.Desc)
	}
	return agent.ToolSpec{Name: "submit_claim_facts", Description: "Report the freight claim facts the documents state. Call exactly once.",
		Parameters: map[string]any{"type": "object", "properties": map[string]any{
			"facts": map[string]any{"type": "object", "description": "Only facts the documents state. Leave out anything they do not.", "properties": props},
		}, "required": []string{"facts"}}}
}()

const readPrompt = `You read freight paperwork for a loss and damage claim against a motor carrier: bills of lading, delivery receipts, invoices, photos' captions, emails.

Report each fact the documents state, with the exact words that state it and the document id. Leave out anything they do not state; never estimate or fill a gap. If two documents disagree, report the one from the more authoritative document (the delivery receipt for exceptions, the commercial invoice for value) and keep its quote.`

// Read extracts claim facts from document texts (by document id). Facts
// whose quote is not in the named document are dropped.
func (e *Engine) Read(ctx context.Context, docs []Doc, texts map[string]string, note string) (map[string]Fact, error) {
	var b strings.Builder
	if strings.TrimSpace(note) != "" {
		b.WriteString("=== document note (the message the files came with) ===\n" + note + "\n\n")
		texts = copyMap(texts)
		texts["note"] = note
	}
	for _, d := range docs {
		t := texts[d.ID]
		if t == "" {
			continue
		}
		if len(t) > 30000 {
			t = t[:30000]
		}
		fmt.Fprintf(&b, "=== document %s (%s) ===\n%s\n\n", d.ID, d.Name, t)
	}
	if b.Len() == 0 {
		return map[string]Fact{}, nil
	}
	v, err := e.structured(ctx, "claim-read", 3000, readPrompt, b.String(), readSpec)
	if err != nil {
		return nil, err
	}
	raw, _ := v["facts"].(map[string]any)
	out := map[string]Fact{}
	for _, f := range Fields {
		m, _ := raw[f.Name].(map[string]any)
		if m == nil {
			continue
		}
		val, _ := m["value"].(string)
		q, _ := m["quote"].(string)
		doc, _ := m["doc"].(string)
		val = strings.TrimSpace(val)
		if val == "" {
			continue
		}
		src := texts[doc]
		if src == "" || !cases.Contains(src, q) {
			continue // not where it says it is: not a fact
		}
		if f.Name == "amount" && ParseMoney(val) <= 0 {
			continue
		}
		if strings.HasSuffix(f.Name, "_date") {
			if t, ok := ParseDate(val); ok {
				val = ymd(t)
			} else {
				continue
			}
		}
		out[f.Name] = Fact{Value: val, Quote: q, Doc: doc, By: "read"}
	}
	return out, nil
}

// Reply is what an incoming message means for the desk.
type Reply struct {
	// Kind: new_claim, acknowledgment, request_for_information, declined,
	// settlement_offer, payment, other.
	Kind           string  `json:"kind"`
	Claim          string  `json:"claim"` // the matched claim id, or ""
	CarrierClaimNo string  `json:"carrier_claim_no"`
	Amount         float64 `json:"amount"`
	Asks           string  `json:"asks"`
	Summary        string  `json:"summary"`
}

var classifySpec = agent.ToolSpec{Name: "submit_message_kind", Description: "Say what this message is. Call exactly once.",
	Parameters: map[string]any{"type": "object", "required": []string{"kind", "summary"}, "properties": map[string]any{
		"kind": map[string]any{"type": "string", "enum": []string{"new_claim", "acknowledgment", "request_for_information", "declined", "settlement_offer", "payment", "other"},
			"description": "new_claim: someone on our side reporting loss or damage to start a claim. The rest are a carrier answering a claim already filed."},
		"claim":            map[string]any{"type": "string", "description": "the id of the open claim this message is about, from the list, or empty"},
		"carrier_claim_no": map[string]any{"type": "string", "description": "the carrier's own claim number if the message gives one"},
		"amount":           map[string]any{"type": "number", "description": "for settlement_offer or payment: the amount offered or paid"},
		"asks":             map[string]any{"type": "string", "description": "for request_for_information: exactly what they ask for"},
		"summary":          map[string]any{"type": "string", "description": "one sentence: what the message says"},
	}}}

// Classify says what an incoming message is and which claim it is about.
// A claim whose PRO, BOL or carrier claim number appears in the message is
// matched without asking the model.
func (e *Engine) Classify(ctx context.Context, from, text string, open []*Claim) (Reply, error) {
	matched := Match(text, open)
	var list strings.Builder
	for _, c := range open {
		fmt.Fprintf(&list, "- id %s: %s, carrier %s, carrier email %s, carrier claim no %s, status %s\n", c.ID, c.Ref(), orDefault(c.Get("carrier"), "?"), orDefault(c.Get("carrier_email"), "?"), orDefault(c.CarrierClaimNo, "none yet"), c.Status)
	}
	if list.Len() == 0 {
		list.WriteString("(none)\n")
	}
	if len(text) > 20000 {
		text = text[:20000]
	}
	user := "Open claims:\n" + list.String() + "\nMessage from " + from + ":\n" + text
	v, err := e.structured(ctx, "claim-classify", 600, "You sort the mail of a freight claims desk. Say what the message is and which open claim it is about.", user, classifySpec)
	if err != nil {
		return Reply{}, err
	}
	r := Reply{}
	raw, _ := json.Marshal(v)
	json.Unmarshal(raw, &r)
	if matched != "" {
		r.Claim = matched
	} else {
		ok := false
		for _, c := range open {
			if c.ID == r.Claim {
				ok = true
			}
		}
		if !ok {
			r.Claim = ""
		}
	}
	return r, nil
}

// Match finds the open claim whose PRO, BOL or carrier claim number the
// text names, when exactly one does.
func Match(text string, open []*Claim) string {
	t := " " + strings.ToUpper(text) + " "
	var hits []string
	for _, c := range open {
		for _, ref := range []string{c.Get("pro"), c.Get("bol"), c.CarrierClaimNo} {
			ref = strings.ToUpper(strings.TrimSpace(ref))
			if len(ref) >= 5 && strings.Contains(t, ref) {
				hits = append(hits, c.ID)
				break
			}
		}
	}
	sort.Strings(hits)
	if len(hits) == 1 {
		return hits[0]
	}
	return ""
}

func (e *Engine) structured(ctx context.Context, what string, maxOut int, system, user string, spec agent.ToolSpec) (map[string]any, error) {
	if e.NewModel == nil {
		return nil, fmt.Errorf("claims: no model")
	}
	msgs := []agent.Message{{Role: "system", Content: system}, {Role: "user", Content: user}}
	var last error
	for attempt := 0; attempt < 2; attempt++ {
		m := e.NewModel(maxOut)
		if m == nil {
			return nil, fmt.Errorf("claims: no model configured")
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
				break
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

func copyMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	return out
}
