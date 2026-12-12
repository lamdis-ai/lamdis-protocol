package api

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lamdis-ai/lamdis-protocol/node/internal/agent"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/desk"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/packs"
)

// deskModel reads an ACORD application and loss runs the way the real
// model must: quoting the documents it was shown.
type deskModel struct{}

func (deskModel) Complete(ctx context.Context, msgs []agent.Message, tools []agent.ToolSpec) (agent.Message, agent.Usage, error) {
	user := msgs[len(msgs)-1].Content
	call := func(name string, args any) (agent.Message, agent.Usage, error) {
		raw, _ := json.Marshal(args)
		tc := agent.ToolCall{ID: "1", Type: "function"}
		tc.Function.Name, tc.Function.Arguments = name, string(raw)
		return agent.Message{Role: "assistant", ToolCalls: []agent.ToolCall{tc}}, agent.Usage{}, nil
	}
	ids := map[string]string{}
	for _, m := range docHead.FindAllStringSubmatch(user, -1) {
		ids[m[2]] = m[1]
	}
	switch tools[0].Name {
	case "submit_kind":
		msg := user[strings.Index(user, "Message from"):]
		if strings.Contains(msg, "loss runs attached") {
			return call("submit_kind", map[string]any{"kind": "client_sent", "summary": "The client sent loss runs."})
		}
		return call("submit_kind", map[string]any{"kind": "new", "summary": "New BOP request for Rosa's Taqueria."})
	case "submit_record":
		f := func(v, q, doc string) map[string]any { return map[string]any{"value": v, "quote": q, "doc": ids[doc]} }
		facts := map[string]any{}
		docs := []any{}
		if id, ok := ids["acord125.txt"]; ok {
			facts = map[string]any{
				"business_name":  f("Rosa's Taqueria LLC", "Applicant: Rosa's Taqueria LLC", "acord125.txt"),
				"contact_name":   f("Rosa Diaz", "Contact: Rosa Diaz", "acord125.txt"),
				"contact_email":  f("rosa@rosastaqueria.com", "Email: rosa@rosastaqueria.com", "acord125.txt"),
				"operations":     f("Full-service restaurant, 60 seats, beer and wine", "Full-service restaurant, 60 seats, beer and wine", "acord125.txt"),
				"lines":          f("BOP, liquor liability", "Lines requested: BOP, liquor liability", "acord125.txt"),
				"effective_date": f("2027-01-15", "Proposed effective date: 01/15/2027", "acord125.txt"),
				"revenue":        f("1250000", "Annual sales: $1,250,000", "acord125.txt"),
				"fein":           f("88-1234567", "FEIN 99-0000000", "acord125.txt"), // a quote that is not in the document
			}
			docs = append(docs, map[string]any{"doc": id, "kind": "application"})
		}
		if id, ok := ids["lossruns.txt"]; ok {
			facts["losses"] = f("One slip-and-fall, $8,200 paid, 2024", "2024 slip and fall, paid $8,200", "lossruns.txt")
			docs = append(docs, map[string]any{"doc": id, "kind": "loss_runs"})
		}
		return call("submit_record", map[string]any{"facts": facts, "documents": docs})
	}
	return agent.Message{Role: "assistant"}, agent.Usage{}, nil
}

func TestInsuranceIntakeDesk(t *testing.T) {
	now := time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC)
	var clock sync.Mutex
	out := &fakeOutbox{}
	h := &Host{Root: t.TempDir(), Inbound: &InboundConfig{Domain: "in.lamdis.ai", Bucket: "b", Region: "us-east-1", Prefix: "incoming/"},
		Outbox: out, NewCaseModel: func(int) agent.Model { return deskModel{} },
		Now: func() time.Time { clock.Lock(); defer clock.Unlock(); return now }}
	h.accounts = map[string]*Account{}
	h.ctx = context.Background()
	acct, err := h.load("agency", "")
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(acct.Dir, "email_confirmed"), []byte("csr@harborins.com"), 0o600)
	ctx := context.Background()
	p, _ := packs.Get("insurance")
	res, err := acct.App.installPack(ctx, p, "")
	if err != nil {
		t.Fatal(err)
	}
	ch := res.Channels["New business"]
	if res.Start != res.Channels["Home and auto"] {
		t.Fatal("setup should land on the home and auto desk")
	}
	st := desk.For(acct.Dir)
	if _, ok := st.Desk(res.Channels["Renewals"]); !ok {
		t.Fatal("renewals desk missing")
	}
	addr := acct.App.addressFor(ch)
	bucket := &fakeBucket{objs: map[string][]byte{"incoming/1": emailWith(addr, "Rosa <rosa@rosastaqueria.com>", "Quote for my restaurant",
		"Hi, we need a BOP and liquor liability by mid January. Application attached.", map[string]string{
			"acord125.txt": "ACORD 125\nApplicant: Rosa's Taqueria LLC\nContact: Rosa Diaz\nEmail: rosa@rosastaqueria.com\nFull-service restaurant, 60 seats, beer and wine\nAnnual sales: $1,250,000\nLines requested: BOP, liquor liability\nProposed effective date: 01/15/2027",
		})}}
	// The client is not on the allowed list yet: forwarded by the CSR instead.
	bucket.objs["incoming/1"] = emailWith(addr, "CSR <csr@harborins.com>", "Fwd: Quote for my restaurant",
		"Hi, we need a BOP and liquor liability by mid January. Application attached.", map[string]string{
			"acord125.txt": "ACORD 125\nApplicant: Rosa's Taqueria LLC\nContact: Rosa Diaz\nEmail: rosa@rosastaqueria.com\nFull-service restaurant, 60 seats, beer and wine\nAnnual sales: $1,250,000\nLines requested: BOP, liquor liability\nProposed effective date: 01/15/2027",
		})
	h.drainInbound(ctx, bucket)
	waitClaim(t, "a submission to open", func() bool { return len(st.List(ch)) == 1 })
	rec := st.List(ch)[0]
	waitClaim(t, "the application to be read", func() bool { rec, _ = st.Get(rec.ID); return rec.Get("business_name") != "" })
	d, _ := st.Desk(ch)
	if rec.Get("fein") != "" {
		t.Fatal("a value whose quote is not in the document was kept")
	}
	if rec.Get("revenue") != "1250000.00" || rec.Get("effective_date") != "2027-01-15" {
		t.Fatalf("facts: %+v", rec.Facts)
	}
	if m := rec.MissingDocs(d.Workflow); len(m) != 1 || !strings.Contains(m[0], "Loss runs") {
		t.Fatalf("missing docs: %v", m)
	}
	if n := rec.Next(d.Workflow, now); n == nil || n.Date != "2027-01-01" {
		t.Fatalf("quote-by deadline: %+v", n)
	}
	call := func(method, path, body string) map[string]any {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		w := httptest.NewRecorder()
		acct.mux.ServeHTTP(w, r)
		var v map[string]any
		json.Unmarshal(w.Body.Bytes(), &v)
		if w.Code != 200 {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
		return v
	}
	call("POST", "/app/api/desk/"+ch+"/settings", `{"company":"Harbor Insurance","sender":"Jamie, Harbor Insurance"}`)
	v := call("GET", "/app/api/record/"+rec.ID, "")
	drafts := v["drafts"].([]any)
	body := drafts[0].(map[string]any)["body"].(string)
	if !strings.Contains(body, "Loss runs") || !strings.Contains(body, "January 15, 2027") || !strings.Contains(body, "Jamie, Harbor Insurance") {
		t.Fatalf("request draft:\n%s", body)
	}
	call("POST", "/app/api/record/"+rec.ID+"/send/request_info", "")
	sent := out.all()
	if len(sent) != 1 || sent[0].To[0] != "rosa@rosastaqueria.com" || sent[0].From != addr {
		t.Fatalf("sent: %+v", sent)
	}
	rec, _ = st.Get(rec.ID)
	if rec.Status != "collecting" {
		t.Fatalf("status %s", rec.Status)
	}
	// Three days, nothing back: the reminder goes out on its own, once.
	clock.Lock()
	now = now.AddDate(0, 0, 3)
	clock.Unlock()
	h.deskFollowUps(ctx, acct)
	h.deskFollowUps(ctx, acct)
	if n := len(out.all()); n != 2 {
		t.Fatalf("follow-ups: %d emails", n)
	}
	// The client replies with loss runs (now an allowed sender): the file completes.
	bucket.objs["incoming/2"] = emailWith(addr, "rosa@rosastaqueria.com", "RE: What we need to quote Rosa's Taqueria LLC",
		"Here you go, loss runs attached.", map[string]string{"lossruns.txt": "Loss run report\n2024 slip and fall, paid $8,200"})
	h.drainInbound(ctx, bucket)
	waitClaim(t, "the loss runs to land", func() bool { rec, _ = st.Get(rec.ID); return rec.Get("losses") != "" })
	if len(rec.MissingDocs(d.Workflow)) != 0 || len(st.List(ch)) != 1 {
		t.Fatalf("after loss runs: missing %v, records %d", rec.MissingDocs(d.Workflow), len(st.List(ch)))
	}
	clock.Lock()
	now = now.AddDate(0, 0, 3)
	clock.Unlock()
	h.deskFollowUps(ctx, acct)
	if n := len(out.all()); n != 2 {
		t.Fatal("a complete file was chased")
	}
}

func TestDeskDeadlines(t *testing.T) {
	m := packs.Desks["mortgage-conditions"]
	r := &desk.Record{Status: "application", Facts: map[string]desk.Fact{
		"application_date": {Value: "2026-11-25"}, // Wednesday before Thanksgiving
		"closing_date":     {Value: "2026-12-28"}, // Monday after Christmas
	}}
	got := map[string]desk.Due{}
	for _, d := range r.Deadlines(m, time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)) {
		got[d.Key] = d
	}
	// Thu 26 is Thanksgiving; Fri 27, Mon 30, Tue Dec 1.
	if got["le"].Date != "2026-12-01" {
		t.Fatalf("LE %+v", got["le"])
	}
	// Back three Reg Z "specific" business days from Mon Dec 28: Sat 26, Thu 24 (Fri 25 holiday, Sun 27 not), Wed 23.
	if got["cd"].Date != "2026-12-23" {
		t.Fatalf("CD %+v", got["cd"])
	}
	p := packs.Desks["pm-deposits"]
	for st, want := range map[string]string{"CA": "2026-12-22", "NY": "2026-12-15", "TX": "2026-12-31"} {
		r := &desk.Record{Status: "open", Facts: map[string]desk.Fact{"move_out_date": {Value: "2026-12-01"}, "state": {Value: st}}}
		ds := r.Deadlines(p, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
		if len(ds) != 1 || ds[0].Date != want {
			t.Fatalf("%s: %+v", st, ds)
		}
	}
	r2 := &desk.Record{Status: "open", Facts: map[string]desk.Fact{"move_out_date": {Value: "2026-12-01"}, "state": {Value: "OH"}}}
	if len(r2.Deadlines(p, time.Now())) != 0 {
		t.Fatal("a state with no rule on file must not get an invented deadline")
	}
	e := packs.Desks["energy-renewals"]
	r3 := &desk.Record{Status: "upcoming", Facts: map[string]desk.Fact{"contract_end": {Value: "2027-06-30"}, "notice_days": {Value: "60"}}}
	for _, d := range r3.Deadlines(e, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		if d.Key == "notice" && d.Date != "2027-05-01" {
			t.Fatalf("notice: %+v", d)
		}
	}
}
