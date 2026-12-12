package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lamdis-ai/lamdis-protocol/node/internal/agent"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/desk"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/packs"
)

// quoteModel answers the quote read with a fixed report, including one value
// (the deductible) that is not on the page and must be dropped.
type quoteModel struct{ premium, carrier string }

func (m quoteModel) Complete(ctx context.Context, msgs []agent.Message, tools []agent.ToolSpec) (agent.Message, agent.Usage, error) {
	args, _ := json.Marshal(map[string]any{"found": m.premium != "", "carrier": m.carrier, "premium": m.premium,
		"premium_words": "Total 12-month premium: " + m.premium, "term": "12-month", "number": "Q-88213",
		"deductible": "$5,000", "coverages": []string{"Dwelling $410,000", "Liability $500,000", "Flood $1"}})
	var tc agent.ToolCall
	tc.ID, tc.Type = "c1", "function"
	tc.Function.Name, tc.Function.Arguments = "submit_quote", string(args)
	return agent.Message{Role: "assistant", ToolCalls: []agent.ToolCall{tc}}, agent.Usage{}, nil
}

func TestSaveQuoteFromPage(t *testing.T) {
	model := quoteModel{premium: "$1,842.00", carrier: "Harbor Mutual"}
	h := &Host{Root: t.TempDir(), NewCaseModel: func(int) agent.Model { return model }, Now: func() time.Time { return time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC) }}
	h.accounts = map[string]*Account{}
	h.ctx = context.Background()
	acct, err := h.load("agency", "")
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(acct.Dir, "email_confirmed"), []byte("csr@harborins.com"), 0o600)
	p, _ := packs.Get("insurance")
	res, err := acct.App.installPack(context.Background(), p, "")
	if err != nil {
		t.Fatal(err)
	}
	st := desk.For(acct.Dir)
	d, ok := st.Desk(res.Channels["Home and auto"])
	if !ok {
		t.Fatal("home and auto desk missing")
	}
	rec, err := st.New(d, h.now())
	if err != nil {
		t.Fatal(err)
	}
	st.Update(rec.ID, h.now(), func(x *desk.Record) error {
		x.Set("client_name", desk.Fact{Value: "Dana Ruiz"})
		x.Set("contact_email", desk.Fact{Value: "dana@example.com"})
		x.Set("lines", desk.Fact{Value: "home and auto"})
		return nil
	})
	mux := http.NewServeMux()
	h.registerFill(acct, mux)
	h.registerDesks(acct, mux)
	post := func(path string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("POST", path, bytes.NewReader(raw)))
		return w
	}
	page := "Harbor Mutual Homeowners Quote\nQuote number Q-88213\nDwelling $410,000\nLiability $500,000\nTotal 12-month premium: $1,842.00\nBind now"
	w := post("/app/api/fill/quote", map[string]string{"ref": "rec:" + rec.ID, "page": "Your quote", "url": "https://agents.harbormutual.com/q/1", "text": page})
	if w.Code != 200 {
		t.Fatalf("save quote: %d %s", w.Code, w.Body)
	}
	got, _ := st.Get(rec.ID)
	if len(got.Quotes) != 1 {
		t.Fatalf("want 1 quote, got %d", len(got.Quotes))
	}
	q := got.Quotes[0]
	if q.Carrier != "Harbor Mutual" || q.Premium != "$1,842.00" || q.Number != "Q-88213" {
		t.Fatalf("quote read wrong: %+v", q)
	}
	if q.Deductible != "" {
		t.Fatal("a deductible not on the page must be dropped")
	}
	if q.Coverages != "Dwelling $410,000; Liability $500,000" {
		t.Fatalf("coverages not on the page must be dropped: %q", q.Coverages)
	}
	// Saving the same quote again replaces it.
	post("/app/api/fill/quote", map[string]string{"ref": "rec:" + rec.ID, "page": "Your quote", "url": "https://agents.harbormutual.com/q/1", "text": page})
	if got, _ = st.Get(rec.ID); len(got.Quotes) != 1 {
		t.Fatal("the same quote saved twice should be one quote")
	}
	// A premium the page does not print is no quote.
	model.premium = "$999.00"
	h.NewCaseModel = func(int) agent.Model { return model }
	if w := post("/app/api/fill/quote", map[string]string{"ref": "rec:" + rec.ID, "page": "x", "url": "https://other.com", "text": page}); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invented premium accepted: %d", w.Code)
	}
	// The proposal lists the quotes.
	sub, body := got.Draft(d.Workflow, d, d.Workflow.Drafts[1], h.now())
	if !strings.Contains(body, "1. Harbor Mutual: $1,842.00 12-month") || !strings.Contains(sub, "home and auto") {
		t.Fatalf("proposal missing the quote:\n%s\n%s", sub, body)
	}
	// Remove.
	if w := post("/app/api/record/"+rec.ID+"/quote/"+got.Quotes[0].ID+"/remove", map[string]string{}); w.Code != 200 {
		t.Fatalf("remove: %d %s", w.Code, w.Body)
	}
	if got, _ = st.Get(rec.ID); len(got.Quotes) != 0 {
		t.Fatal("quote not removed")
	}
}

func TestQuoteTableOrder(t *testing.T) {
	r := &desk.Record{Quotes: []desk.Quote{{Carrier: "B", Premium: "$2,100"}, {Carrier: "C", Premium: "call for price"}, {Carrier: "A", Premium: "$1,450.50"}}}
	got := r.QuoteTable()
	want := "1. A: $1,450.50\n2. B: $2,100\n3. C: call for price"
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
