package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lamdis-ai/lamdis-protocol/node/internal/agent"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/claims"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/packs"
)

// claimsModel stands in for the model: it classifies by keywords and reads
// facts by quoting the documents it was shown, the way the real one must.
type claimsModel struct{}

var docHead = regexp.MustCompile(`=== document (\S+) \(([^)]*)\) ===`)

func (claimsModel) Complete(ctx context.Context, msgs []agent.Message, tools []agent.ToolSpec) (agent.Message, agent.Usage, error) {
	user := msgs[len(msgs)-1].Content
	call := func(name string, args any) (agent.Message, agent.Usage, error) {
		raw, _ := json.Marshal(args)
		m := agent.Message{Role: "assistant"}
		tc := agent.ToolCall{ID: "1", Type: "function"}
		tc.Function.Name = name
		tc.Function.Arguments = string(raw)
		m.ToolCalls = []agent.ToolCall{tc}
		return m, agent.Usage{Prompt: 100, Completion: 50}, nil
	}
	switch tools[0].Name {
	case "submit_message_kind":
		msg := user[strings.Index(user, "Message from"):]
		switch {
		case strings.Contains(msg, "acknowledge receipt"):
			return call("submit_message_kind", map[string]any{"kind": "acknowledgment", "carrier_claim_no": "CL-5521", "summary": "They acknowledged the claim."})
		case strings.Contains(msg, "remitted"):
			return call("submit_message_kind", map[string]any{"kind": "payment", "amount": 12480, "summary": "They paid in full."})
		}
		return call("submit_message_kind", map[string]any{"kind": "new_claim", "summary": "Damage reported."})
	case "submit_claim_facts":
		ids := map[string]string{}
		for _, m := range docHead.FindAllStringSubmatch(user, -1) {
			ids[m[2]] = m[1]
		}
		f := func(v, q, doc string) map[string]any { return map[string]any{"value": v, "quote": q, "doc": ids[doc]} }
		return call("submit_claim_facts", map[string]any{"facts": map[string]any{
			"carrier":       f("Roadrunner Freight", "Carrier: Roadrunner Freight", "bol.txt"),
			"carrier_email": f("claims@roadrunnerfx.com", "Claims: claims@roadrunnerfx.com", "bol.txt"),
			"bol":           f("BOL-77812", "Bill of Lading No. BOL-77812", "bol.txt"),
			"pro":           f("448812", "PRO 448812", "bol.txt"),
			"delivery_date": f("2026-11-20", "Delivered 11/20/2026", "pod.txt"),
			"exceptions":    f("2 pallets crushed", "Exceptions: 2 pallets crushed", "pod.txt"),
			"description":   f("Two pallets of glassware arrived crushed.", "2 pallets crushed", "pod.txt"),
			"amount":        f("12480.00", "Total due $12,480.00", "invoice.txt"),
			"claimant":      f("Acme Freight LLC", "Acme Freight LLC", "invoice.txt"),
			// A fact the documents do not state must not survive.
			"weight": f("40,000 lbs", "Weight 40,000 lbs", "bol.txt"),
		}})
	}
	return agent.Message{Role: "assistant", Content: "?"}, agent.Usage{}, nil
}

type fakeOutbox struct {
	mu   sync.Mutex
	sent []Outgoing
}

func (f *fakeOutbox) SendRaw(ctx context.Context, m Outgoing) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, m)
	return fmt.Sprintf("msg-%d", len(f.sent)), nil
}

func (f *fakeOutbox) all() []Outgoing {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Outgoing{}, f.sent...)
}

func emailWith(addr, from, subject, body string, files map[string]string) []byte {
	var b strings.Builder
	b.WriteString("X-SES-Spam-Verdict: PASS\r\nX-SES-Virus-Verdict: PASS\r\nFrom: " + from + "\r\nTo: " + addr + "\r\nSubject: " + subject +
		"\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=\"q\"\r\n\r\n--q\r\nContent-Type: text/plain\r\n\r\n" + body + "\r\n")
	for name, text := range files {
		b.WriteString("--q\r\nContent-Type: text/plain\r\nContent-Disposition: attachment; filename=\"" + name + "\"\r\n\r\n" + text + "\r\n")
	}
	b.WriteString("--q--\r\n")
	return []byte(b.String())
}

func waitClaim(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if ok() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestFreightClaimEndToEnd(t *testing.T) {
	now := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	var clock sync.Mutex
	out := &fakeOutbox{}
	h := &Host{Root: t.TempDir(), Inbound: &InboundConfig{Domain: "in.lamdis.ai", Bucket: "b", Region: "us-east-1", Prefix: "incoming/"},
		Outbox: out, NewCaseModel: func(int) agent.Model { return claimsModel{} },
		Now: func() time.Time { clock.Lock(); defer clock.Unlock(); return now }}
	h.accounts = map[string]*Account{}
	h.ctx = context.Background()
	acct, err := h.load("acct1", "")
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(acct.Dir, "email_confirmed"), []byte("ops@acmefreight.com"), 0o600)
	ctx := context.Background()
	p, _ := packs.Get("logistics")
	res, err := acct.App.installPack(ctx, p, "")
	if err != nil {
		t.Fatal(err)
	}
	ch := res.Channels["Freight claims"]
	st := claims.For(acct.Dir)
	cfg, ok := st.Config()
	if !ok || cfg.Channel != ch || !cfg.Follow {
		t.Fatalf("the logistics setup did not open a claims desk: %+v", cfg)
	}
	addr := acct.App.addressFor(ch)

	// 1. Dana forwards the damage report with the paperwork.
	bucket := &fakeBucket{objs: map[string][]byte{"incoming/a": emailWith(addr, "Dana <dana@acmefreight.com>", "Fwd: crushed pallets PRO 448812",
		"Two pallets came in crushed. Paperwork attached.", map[string]string{
			"bol.txt":     "Bill of Lading No. BOL-77812\nCarrier: Roadrunner Freight\nPRO 448812\nClaims: claims@roadrunnerfx.com",
			"pod.txt":     "Delivery receipt\nDelivered 11/20/2026\nExceptions: 2 pallets crushed",
			"invoice.txt": "Acme Freight LLC\nInvoice 5521\nGlassware, 2 pallets\nTotal due $12,480.00",
		})}}
	if err := h.drainInbound(ctx, bucket); err != nil {
		t.Fatal(err)
	}
	waitClaim(t, "a claim to open", func() bool { return len(st.List()) == 1 })
	c := st.List()[0]
	waitClaim(t, "the claim to be read", func() bool { c, _ = st.Get(c.ID); return c.Status == claims.StatusReady })
	if c.Get("pro") != "448812" || c.Amount() != 12480 || c.Get("delivery_date") != "2026-11-20" || len(c.Docs) != 3 {
		t.Fatalf("claim facts: %+v", c.Facts)
	}
	if c.Get("weight") != "" {
		t.Fatal("a fact with no source in the documents was kept")
	}
	if by, _, _ := c.FileBy(); by.Format("2006-01-02") != "2027-08-20" {
		t.Fatalf("filing deadline %v, want nine months from delivery", by)
	}

	call := func(method, path, body string) map[string]any {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		w := httptest.NewRecorder()
		acct.mux.ServeHTTP(w, r)
		var v map[string]any
		json.Unmarshal(w.Body.Bytes(), &v)
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
		return v
	}
	// 2. Someone reads it in the desk and approves it.
	d := call("GET", "/app/api/claims/"+c.ID, "")
	letter, _ := d["letter"].(string)
	for _, want := range []string{"PRO number: 448812", "$12,480.00", "49 CFR 370.5(a)", "bol.txt"} {
		if !strings.Contains(letter, want) {
			t.Fatalf("letter lacks %q:\n%s", want, letter)
		}
	}
	call("POST", "/app/api/claims/"+c.ID+"/send", "")
	sent := out.all()
	if len(sent) != 1 || sent[0].To[0] != "claims@roadrunnerfx.com" || sent[0].From != addr || sent[0].ReplyTo != addr || len(sent[0].Files) != 3 {
		t.Fatalf("claim email: %+v", sent)
	}
	if !strings.Contains(strings.Join(sent[0].CC, ","), "ops@acmefreight.com") {
		t.Fatal("the owner was not copied")
	}
	c, _ = st.Get(c.ID)
	if c.Status != claims.StatusFiled || c.FiledAt != "2026-12-01" || !c.AutoFollow {
		t.Fatalf("after sending: %+v", c)
	}

	// 3. The carrier acknowledges, from an address nobody added by hand.
	bucket.objs["incoming/b"] = emailWith(addr, "Pat <adjuster@roadrunnerfx.com>", "RE: Freight claim PRO 448812",
		"We acknowledge receipt of your claim for PRO 448812. Our claim number is CL-5521.", nil)
	h.drainInbound(ctx, bucket)
	waitClaim(t, "the acknowledgment to be filed", func() bool { c, _ = st.Get(c.ID); return c.Status == claims.StatusAcknowledged })
	if c.CarrierClaimNo != "CL-5521" || c.AckAt != "2026-12-01" {
		t.Fatalf("ack: %+v", c)
	}

	// 4. Day 125, no answer: the desk follows up on its own, once.
	clock.Lock()
	now = now.AddDate(0, 0, 125)
	clock.Unlock()
	h.followUpAccount(ctx, acct)
	h.followUpAccount(ctx, acct)
	sent = out.all()
	if len(sent) != 2 || !strings.HasPrefix(sent[1].Subject, "Claim not answered in 120 days") || !strings.Contains(sent[1].Body, "370.9") {
		t.Fatalf("follow-ups: %d, last %+v", len(sent), sent[len(sent)-1].Subject)
	}

	// 5. They pay.
	bucket.objs["incoming/c"] = emailWith(addr, "adjuster@roadrunnerfx.com", "Claim CL-5521 payment",
		"We have remitted $12,480.00 in full settlement of claim CL-5521.", nil)
	h.drainInbound(ctx, bucket)
	waitClaim(t, "the payment to be filed", func() bool { c, _ = st.Get(c.ID); return c.Status == claims.StatusPaid })
	list := call("GET", "/app/api/claims", "")
	tot := list["totals"].(map[string]any)
	if tot["recovered"].(float64) != 12480 || tot["open"].(float64) != 0 {
		t.Fatalf("totals: %+v", tot)
	}
	h.followUpAccount(ctx, acct)
	if len(out.all()) != 2 {
		t.Fatal("a paid claim was followed up")
	}
}

func TestDeadlines(t *testing.T) {
	c := &claims.Claim{Facts: map[string]claims.Fact{"delivery_date": {Value: "2026-11-20"}}, FiledAt: "2026-12-01", Status: claims.StatusFiled}
	at := time.Date(2027, 1, 5, 12, 0, 0, 0, time.UTC) // day 35, no acknowledgment
	got := map[string]claims.Deadline{}
	for _, d := range c.Deadlines(at) {
		got[d.Key] = d
	}
	if got["ack"].Date != "2026-12-31" || got["ack"].State != "late" {
		t.Fatalf("ack: %+v", got["ack"])
	}
	if got["answer"].Date != "2027-03-31" || got["answer"].State != "upcoming" {
		t.Fatalf("answer: %+v", got["answer"])
	}
	if got["file"].State != "met" {
		t.Fatalf("file: %+v", got["file"])
	}
	fu := c.Due(at, claims.Config{})
	if fu == nil || fu.Kind != "ack-overdue" {
		t.Fatalf("due: %+v", fu)
	}
	// Day 245: the 120-day letter went out on day 121, so a status request
	// is due on day 181 and again on day 241.
	c.Sent = []claims.Sent{{At: "2027-03-31T10:00:00Z", Kind: "answer-overdue"}, {At: "2027-05-30T10:00:00Z", Kind: "status-request"}}
	c.AckAt = "2026-12-10"
	if fu := c.Due(time.Date(2027, 7, 20, 0, 0, 0, 0, time.UTC), claims.Config{}); fu != nil {
		t.Fatalf("status request too early: %+v", fu)
	}
	if fu := c.Due(time.Date(2027, 7, 29, 0, 0, 0, 0, time.UTC), claims.Config{}); fu == nil || fu.Kind != "status-request" {
		t.Fatalf("status request: %+v", fu)
	}
}
