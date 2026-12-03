package api

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lamdis-ai/lamdis-protocol/node/internal/agent"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/claims"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/desk"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/docs"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/packs"
)

// A live evaluation of the Bedrock text model on real documents. It runs
// only with LAMDIS_EVAL_DIR set (it calls AWS and costs a few cents).
func TestErgoEval(t *testing.T) {
	dir := os.Getenv("LAMDIS_EVAL_DIR")
	if dir == "" {
		t.Skip("set LAMDIS_EVAL_DIR to run the live evaluation")
	}
	model := os.Getenv("LAMDIS_TEXT_MODEL")
	if model == "" {
		model = "us.amazon.ergo-1.0"
	}
	var mu sync.Mutex
	var in, out, calls int
	newModel := func(max int) agent.Model {
		b := agent.NewBedrock(model, "us-east-1")
		b.MaxTokens = max + 2000
		return b
	}
	spent := func(what string, u agent.Usage) { mu.Lock(); in += u.Prompt; out += u.Completion; calls++; mu.Unlock() }
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	score := func(name string, got map[string]string, want map[string]string) (int, int) {
		ok := 0
		for k, w := range want {
			g := got[k]
			if strings.EqualFold(strings.TrimSpace(g), w) || (w != "" && strings.Contains(strings.ToLower(g), strings.ToLower(w))) {
				ok++
			} else {
				t.Logf("  %s.%s: got %q want %q", name, k, g, w)
			}
		}
		t.Logf("%s: %d/%d", name, ok, len(want))
		return ok, len(want)
	}
	read := func(f string) string {
		b, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(f, ".pdf") {
			s, _, ok := docs.PDFText(b)
			if !ok {
				t.Fatalf("%s has no text layer", f)
			}
			return s
		}
		s, err := docs.NewTextract("us-east-1").Read(ctx, b)
		if err != nil {
			t.Fatalf("textract %s: %v", f, err)
		}
		return s
	}
	totalOK, total := 0, 0
	add := func(a, b int) { totalOK += a; total += b }

	// 1. Freight claim from three PDFs.
	ce := &claims.Engine{NewModel: newModel, Spent: spent}
	cd := []claims.Doc{{ID: "d1", Name: "bol.pdf"}, {ID: "d2", Name: "pod.pdf"}, {ID: "d3", Name: "inv.pdf"}}
	tx := map[string]string{"d1": read("bol.pdf"), "d2": read("pod.pdf"), "d3": read("inv.pdf")}
	facts, err := ce.Read(ctx, cd, tx, "Hollis received 3 of 8 pallets crushed (glass cookware) on 11/19. Please open a claim against Ironbridge.")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for k, f := range facts {
		got[k] = f.Value
	}
	add(score("freight", got, map[string]string{"carrier": "Ironbridge Freight Lines", "carrier_email": "claims@ironbridgefreight.example", "bol": "BOL-55190",
		"pro": "IFL-2209817", "ship_date": "2026-11-14", "delivery_date": "2026-11-19", "consignee": "Hollis Home Goods", "pieces": "8", "weight": "11,240",
		"amount": "9240", "claimant": "Northwind Housewares", "exceptions": "3 PALLETS CRUSHED", "origin": "Dallas", "destination": "Columbus"}))

	// 2. Insurance submission from a PDF, and from a photo of the same form.
	w := packs.Desks["insurance-intake"]
	de := &desk.Engine{NewModel: newModel, Spent: spent}
	want := map[string]string{"business_name": "Rosa's Taqueria LLC", "contact_email": "rosa.diaz.qa@lamdis.ai", "fein": "84-3920117", "revenue": "1250000.00",
		"payroll": "410000.00", "employees": "14", "effective_date": "2027-01-15", "current_carrier": "Westfield", "current_premium": "6840.00", "phone": "555-0148",
		"address": "1420 W Fulton St"}
	for _, f := range []string{"acord125.pdf", "acord-photo.png"} {
		dd := []desk.Doc{{ID: "a1", Name: f}}
		facts, kinds, err := de.Read(ctx, w, dd, map[string]string{"a1": read(f)}, "New BOP + liquor request from Rosa, application attached.")
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for k, f := range facts {
			got[k] = f.Value
		}
		got["kind"] = kinds["a1"]
		want["kind"] = "application"
		add(score("insurance "+f, got, want))
	}

	// 3. Sorting carrier replies onto the right claim.
	open := []*claims.Claim{{ID: "c1", Status: claims.StatusFiled, Facts: map[string]claims.Fact{"pro": {Value: "IFL-2209817"}, "carrier": {Value: "Ironbridge"}}},
		{ID: "c2", Status: claims.StatusFiled, Facts: map[string]claims.Fact{"pro": {Value: "RR-55120"}, "carrier": {Value: "Roadrunner"}}}}
	for _, c := range []struct{ text, kind, claim string }{
		{"We acknowledge receipt of your claim for PRO IFL-2209817. Claim number IB-77310 assigned.", "acknowledgment", "c1"},
		{"Regarding your Roadrunner shipment 55120: please send the original invoice and photos before we can proceed.", "request_for_information", "c2"},
		{"After review we must decline claim IB-77310; the consignee signed clear.", "declined", ""},
		{"Hi, our pallets from Tuesday arrived with two cartons crushed, POD attached. Can you file this?", "new_claim", ""},
	} {
		r, err := ce.Classify(ctx, "someone", c.text, open)
		if err != nil {
			t.Fatal(err)
		}
		ok := 0
		if r.Kind == c.kind && (c.claim == "" || r.Claim == c.claim) {
			ok = 1
		} else {
			t.Logf("  classify %q: got %s/%s want %s/%s", c.text[:30], r.Kind, r.Claim, c.kind, c.claim)
		}
		add(ok, 1)
	}

	// 4. Filling a carrier portal from the submission.
	h := &Host{Root: t.TempDir(), TextModel: model, AWSRegion: "us-east-1", Now: time.Now}
	h.accounts = map[string]*Account{}
	h.ctx = ctx
	acct, _ := h.load("eval", "")
	src := fillSource{Ref: "rec:x", Desk: "New business", Title: "Rosa's Taqueria LLC", Values: map[string]string{
		"business_name": "Rosa's Taqueria LLC", "fein": "84-3920117", "address": "1420 W Fulton St, Chicago, IL 60607", "phone": "(312) 555-0148",
		"contact_email": "rosa@rosastaqueria.com", "effective_date": "2027-01-15", "operations": "Full-service Mexican restaurant, 60 seats, beer and wine sales",
		"revenue": "1250000.00", "payroll": "410000.00", "employees": "14", "current_carrier": "Westfield", "current_premium": "6840.00"}, Labels: map[string]string{}}
	fields := []FormField{{ID: "ni", Label: "Named Insured"}, {ID: "dba", Label: "DBA"}, {ID: "fein", Label: "FEIN", Placeholder: "XX-XXXXXXX"},
		{ID: "street", Label: "Mailing Street"}, {ID: "city", Label: "City"}, {ID: "state", Label: "State", Options: []string{"", "IL", "IN", "WI"}}, {ID: "zip", Label: "ZIP"},
		{ID: "email", Label: "Contact email"}, {ID: "phone", Label: "Phone", Placeholder: "555-555-5555"}, {ID: "eff", Label: "Effective Date", Placeholder: "MM/DD/YYYY"},
		{ID: "cls", Label: "Business Class", Options: []string{"", "Restaurant – Full Service", "Restaurant – Limited Service", "Retail Store", "Office"}},
		{ID: "sales", Label: "Annual Gross Sales"}, {ID: "payroll", Label: "Annual Payroll"}, {ID: "emp", Label: "Number of Employees"}, {ID: "yrs", Label: "Years in Business"},
		{ID: "liq", Label: "Liquor sales % of receipts"}, {ID: "prior", Label: "Prior Carrier"}, {ID: "pp", Label: "Prior Premium"}}
	vals, err := h.fill(ctx, acct, src, fields, "Acme Mutual – New BOP quote")
	if err != nil {
		t.Fatal(err)
	}
	gotF := map[string]string{}
	for _, v := range vals {
		gotF[v.ID] = v.Value
	}
	wantF := map[string]string{"ni": "Rosa's Taqueria LLC", "fein": "84-3920117", "street": "1420 W Fulton St", "city": "Chicago", "state": "IL", "zip": "60607",
		"email": "rosa@rosastaqueria.com", "phone": "312-555-0148", "eff": "01/15/2027", "cls": "Restaurant – Full Service", "sales": "1250000", "payroll": "410000",
		"emp": "14", "prior": "Westfield", "pp": "6840"}
	a, b := score("portal fill", gotF, wantF)
	for _, blank := range []string{"dba", "yrs", "liq"} {
		if gotF[blank] != "" {
			t.Logf("  portal fill: %s should be blank, got %q", blank, gotF[blank])
			a--
		}
	}
	add(a, b)

	cost := float64(in)/1e6*1.0 + float64(out)/1e6*3.0
	t.Logf("TOTAL %d/%d correct · %d calls · %d in / %d out tokens · $%.4f", totalOK, total, calls, in, out, cost)
	fmt.Fprintf(os.Stderr, "EVAL %s %d/%d $%.4f calls=%d in=%d out=%d\n", model, totalOK, total, cost, calls, in, out)
}
