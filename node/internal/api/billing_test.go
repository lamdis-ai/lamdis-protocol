package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lamdis-ai/lamdis-protocol/node/internal/desk"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/packs"
)

func TestBilling(t *testing.T) {
	var prices []map[string]any
	var lastSession map[string]string
	stripe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, _, _ := r.BasicAuth(); u != "sk_test_x" {
			w.WriteHeader(401)
			return
		}
		r.ParseForm()
		switch {
		case r.Method == "GET" && r.URL.Path == "/v1/prices":
			var hit []any
			for _, p := range prices {
				if p["lookup_key"] == r.Form.Get("lookup_keys[]") {
					hit = append(hit, p)
				}
			}
			json.NewEncoder(w).Encode(map[string]any{"data": hit})
		case r.URL.Path == "/v1/products":
			json.NewEncoder(w).Encode(map[string]any{"id": "prod_1"})
		case r.Method == "POST" && r.URL.Path == "/v1/prices":
			p := map[string]any{"id": "price_" + r.Form.Get("lookup_key"), "lookup_key": r.Form.Get("lookup_key"), "unit_amount": r.Form.Get("unit_amount")}
			prices = append(prices, p)
			json.NewEncoder(w).Encode(p)
		case r.Method == "POST" && r.URL.Path == "/v1/checkout/sessions":
			lastSession = map[string]string{"price": r.Form.Get("line_items[0][price]"), "ref": r.Form.Get("client_reference_id"), "email": r.Form.Get("customer_email")}
			json.NewEncoder(w).Encode(map[string]any{"url": "https://checkout.stripe.com/c/x"})
		case r.URL.Path == "/v1/checkout/sessions/cs_1":
			json.NewEncoder(w).Encode(map[string]any{"client_reference_id": "biz", "status": "complete", "customer": "cus_1", "subscription": "sub_1"})
		case r.URL.Path == "/v1/subscriptions/sub_1":
			json.NewEncoder(w).Encode(map[string]any{"status": "active", "items": map[string]any{"data": []any{map[string]any{"price": map[string]any{"lookup_key": "lamdis_team_monthly"}, "current_period_end": 1798761600}}}})
		default:
			w.WriteHeader(404)
		}
	}))
	defer stripe.Close()
	h := &Host{Root: t.TempDir(), StripeKey: "sk_test_x", StripeBase: stripe.URL, Now: func() time.Time { return time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC) }}
	h.accounts = map[string]*Account{}
	h.ctx = context.Background()
	acct, _ := h.load("biz", "")
	p, _ := packs.Get("mortgage")
	res, _ := acct.App.installPack(context.Background(), p, "")
	ch := res.Channels["Loan files"]
	call := func(path, body string) (int, map[string]any) {
		method := "GET"
		if body != "" {
			method = "POST"
		}
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		w := httptest.NewRecorder()
		acct.mux.ServeHTTP(w, r)
		var v map[string]any
		json.Unmarshal(w.Body.Bytes(), &v)
		return w.Code, v
	}
	// Five free cases, then a stop.
	for i := 0; i < 5; i++ {
		if c, v := call("/app/api/desk/"+ch+"/new", "{}"); c != 200 {
			t.Fatalf("case %d: %d %v", i+1, c, v)
		}
	}
	if c, v := call("/app/api/desk/"+ch+"/new", "{}"); c != http.StatusPaymentRequired || !strings.Contains(v["error"].(string), "5 cases") {
		t.Fatalf("sixth case: %d %v", c, v)
	}
	// Guests must save their workspace before paying.
	if c, _ := call("/app/api/billing/checkout", `{"plan":"team"}`); c != 400 {
		t.Fatalf("guest checkout: %d", c)
	}
	os.WriteFile(filepath.Join(acct.Dir, "email_confirmed"), []byte("ops@lender.com"), 0o600)
	if c, v := call("/app/api/billing/checkout", `{"plan":"team"}`); c != 200 || v["url"] == nil {
		t.Fatalf("checkout: %d %v", c, v)
	}
	if lastSession["price"] != "price_lamdis_team_monthly" || lastSession["ref"] != "biz" || lastSession["email"] != "ops@lender.com" {
		t.Fatalf("session: %v", lastSession)
	}
	call("/app/api/billing/checkout", `{"plan":"team"}`)
	if len(prices) != 1 {
		t.Fatal("the price was created twice")
	}
	if c, v := call("/app/api/billing/confirm", `{"session":"cs_1"}`); c != 200 || v["status"] != "active" {
		t.Fatalf("confirm: %d %v", c, v)
	}
	if pl := activePlan(acct.Dir); pl.ID != "team" {
		t.Fatalf("plan %v", pl)
	}
	if c, _ := call("/app/api/desk/"+ch+"/new", "{}"); c != 200 {
		t.Fatal("a paid plan still blocked")
	}
	_ = desk.For
}
