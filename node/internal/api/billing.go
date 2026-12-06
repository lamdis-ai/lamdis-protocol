package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lamdis-ai/lamdis-protocol/node/internal/claims"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/desk"
)

// Billing: flat monthly plans with cases included, on Stripe Checkout and
// the Stripe customer portal. A case is a record opened on any desk or a
// freight claim. The app creates its own products and prices (found again
// by lookup key), and reads subscription state back from Stripe, so there
// is no webhook to keep in step.

// Plan is one price.
type Plan struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Cents  int    `json:"cents"`
	Cases  int    `json:"cases"`
	People int    `json:"people"`
}

// Plans are what lamdis.ai/pricing/ lists.
var Plans = []Plan{
	{ID: "free", Name: "Free", Cases: 25, People: 1},
	{ID: "pro", Name: "Pro", Cents: 1900, Cases: 500, People: 1},
	{ID: "team", Name: "Team", Cents: 4900, Cases: 2000, People: 5},
	{ID: "business", Name: "Business", Cents: 19900, Cases: 10000, People: 25},
}

func planByID(id string) Plan {
	for _, p := range Plans {
		if p.ID == id {
			return p
		}
	}
	return Plans[0]
}

type billingState struct {
	Plan         string `json:"plan"`
	Status       string `json:"status"`
	Customer     string `json:"customer,omitempty"`
	Subscription string `json:"subscription,omitempty"`
	PeriodEnd    int64  `json:"period_end,omitempty"`
	Checked      string `json:"checked,omitempty"`
}

func billingFile(dir string) string { return filepath.Join(dir, "billing.json") }

func loadBilling(dir string) billingState {
	b := billingState{Plan: "free"}
	if raw, err := os.ReadFile(billingFile(dir)); err == nil {
		json.Unmarshal(raw, &b)
	}
	if b.Plan == "" {
		b.Plan = "free"
	}
	return b
}

func saveBilling(dir string, b billingState) error {
	raw, _ := json.MarshalIndent(b, "", " ")
	tmp := billingFile(dir) + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, billingFile(dir))
}

// activePlan is the plan an account may use now.
func activePlan(dir string) Plan {
	b := loadBilling(dir)
	switch b.Status {
	case "active", "trialing", "past_due":
		return planByID(b.Plan)
	}
	return Plans[0]
}

// casesThisMonth counts records and claims opened since the first of the
// month (UTC).
func casesThisMonth(dir string, now time.Time) int {
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	n := 0
	for _, r := range desk.For(dir).List("") {
		if r.Opened >= start {
			n++
		}
	}
	for _, c := range claims.For(dir).List() {
		if c.Created >= start {
			n++
		}
	}
	return n
}

// roomForCase says whether an account may open another case this month.
func (h *Host) roomForCase(acct *Account) (bool, string) {
	if h.StripeKey == "" {
		return true, "" // billing is not switched on: pilots run free
	}
	p := activePlan(acct.Dir)
	used := casesThisMonth(acct.Dir, h.now())
	if used < p.Cases {
		return true, ""
	}
	return false, fmt.Sprintf("This workspace has used its %d cases for this month on the %s plan. Upgrade in Desks → Plan to keep opening new ones; everything already open keeps working.", p.Cases, p.Name)
}

// --- Stripe -------------------------------------------------------------------

func (h *Host) stripe(ctx context.Context, method, path string, form url.Values) (map[string]any, error) {
	var body io.Reader
	u := "https://api.stripe.com" + path
	if h.StripeBase != "" {
		u = h.StripeBase + path
	}
	if method == http.MethodGet && form != nil {
		u += "?" + form.Encode()
	} else if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(h.StripeKey, "")
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var v map[string]any
	json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&v)
	if resp.StatusCode/100 != 2 {
		msg := fmt.Sprint(resp.StatusCode)
		if e, ok := v["error"].(map[string]any); ok {
			msg = fmt.Sprint(e["message"])
		}
		return nil, fmt.Errorf("stripe: %s", msg)
	}
	return v, nil
}

var priceCache sync.Map

// priceFor finds the plan's monthly price by lookup key, making the product
// and price the first time.
func (h *Host) priceFor(ctx context.Context, p Plan) (string, error) {
	key := "lamdis_" + p.ID + "_monthly"
	if v, ok := priceCache.Load(key); ok {
		return v.(string), nil
	}
	res, err := h.stripe(ctx, http.MethodGet, "/v1/prices", url.Values{"lookup_keys[]": {key}, "active": {"true"}})
	if err != nil {
		return "", err
	}
	if data, _ := res["data"].([]any); len(data) > 0 {
		id := fmt.Sprint(data[0].(map[string]any)["id"])
		priceCache.Store(key, id)
		return id, nil
	}
	prod, err := h.stripe(ctx, http.MethodPost, "/v1/products", url.Values{"name": {"Lamdis " + p.Name},
		"description": {fmt.Sprintf("%d cases a month, up to %d people", p.Cases, p.People)}, "statement_descriptor": {"LAMDIS"}})
	if err != nil {
		return "", err
	}
	price, err := h.stripe(ctx, http.MethodPost, "/v1/prices", url.Values{"product": {fmt.Sprint(prod["id"])}, "currency": {"usd"},
		"unit_amount": {fmt.Sprint(p.Cents)}, "recurring[interval]": {"month"}, "lookup_key": {key}, "nickname": {"Lamdis " + p.Name + " monthly"}})
	if err != nil {
		return "", err
	}
	id := fmt.Sprint(price["id"])
	priceCache.Store(key, id)
	return id, nil
}

// syncSubscription reads a subscription back from Stripe.
func (h *Host) syncSubscription(ctx context.Context, acct *Account, b billingState) (billingState, error) {
	if b.Subscription == "" {
		return b, nil
	}
	sub, err := h.stripe(ctx, http.MethodGet, "/v1/subscriptions/"+url.PathEscape(b.Subscription), nil)
	if err != nil {
		return b, err
	}
	b.Status = fmt.Sprint(sub["status"])
	if items, ok := sub["items"].(map[string]any); ok {
		if data, _ := items["data"].([]any); len(data) > 0 {
			it := data[0].(map[string]any)
			if pr, ok := it["price"].(map[string]any); ok {
				lk := fmt.Sprint(pr["lookup_key"])
				for _, p := range Plans {
					if lk == "lamdis_"+p.ID+"_monthly" {
						b.Plan = p.ID
					}
				}
			}
			if pe, ok := it["current_period_end"].(float64); ok {
				b.PeriodEnd = int64(pe)
			}
		}
	}
	if pe, ok := sub["current_period_end"].(float64); ok {
		b.PeriodEnd = int64(pe)
	}
	b.Checked = h.now().UTC().Format(time.RFC3339)
	return b, saveBilling(acct.Dir, b)
}

func (h *Host) registerBilling(acct *Account, mux *http.ServeMux) {
	fail := func(w http.ResponseWriter, code int, msg string) {
		writeStatusJSON(w, code, map[string]any{"error": msg})
	}
	email := func() string {
		if acct.App.OwnerEmail != nil {
			return acct.App.OwnerEmail()
		}
		return ""
	}
	base := func() string {
		if h.PublicBase != "" {
			return strings.TrimRight(h.PublicBase, "/")
		}
		return "https://app.lamdis.ai"
	}
	mux.HandleFunc("GET /app/api/billing", func(w http.ResponseWriter, r *http.Request) {
		b := loadBilling(acct.Dir)
		p := activePlan(acct.Dir)
		writeJSON(w, map[string]any{"enabled": h.StripeKey != "", "plan": p, "status": b.Status, "period_end": b.PeriodEnd,
			"used": casesThisMonth(acct.Dir, h.now()), "plans": Plans, "has_customer": b.Customer != "", "signed_in": strings.Contains(email(), "@")})
	})
	mux.HandleFunc("POST /app/api/billing/checkout", func(w http.ResponseWriter, r *http.Request) {
		if !isAdmin(r) {
			fail(w, http.StatusForbidden, "Only an admin can change this.")
			return
		}
		if h.StripeKey == "" {
			fail(w, http.StatusServiceUnavailable, "Billing is not switched on yet. Pilots are free in the meantime.")
			return
		}
		var in struct {
			Plan string `json:"plan"`
		}
		json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in)
		p := planByID(in.Plan)
		if p.Cents == 0 {
			fail(w, http.StatusBadRequest, "Pick a paid plan.")
			return
		}
		if !strings.Contains(email(), "@") {
			fail(w, http.StatusBadRequest, "Save your workspace with your email first (Keep this, at the bottom left), so your plan stays with you.")
			return
		}
		price, err := h.priceFor(r.Context(), p)
		if err != nil {
			fail(w, http.StatusBadGateway, err.Error())
			return
		}
		form := url.Values{"mode": {"subscription"}, "line_items[0][price]": {price}, "line_items[0][quantity]": {"1"},
			"client_reference_id": {acct.ID}, "allow_promotion_codes": {"true"},
			"success_url": {base() + "/app/workspace?billing={CHECKOUT_SESSION_ID}"}, "cancel_url": {base() + "/app/workspace?view=desks"},
			"subscription_data[metadata][account]": {acct.ID}}
		if b := loadBilling(acct.Dir); b.Customer != "" {
			form.Set("customer", b.Customer)
		} else {
			form.Set("customer_email", email())
		}
		s, err := h.stripe(r.Context(), http.MethodPost, "/v1/checkout/sessions", form)
		if err != nil {
			fail(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSON(w, map[string]any{"url": s["url"]})
	})
	mux.HandleFunc("POST /app/api/billing/confirm", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Session string `json:"session"`
		}
		json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in)
		if h.StripeKey == "" || !strings.HasPrefix(in.Session, "cs_") {
			fail(w, http.StatusBadRequest, "No checkout to confirm.")
			return
		}
		s, err := h.stripe(r.Context(), http.MethodGet, "/v1/checkout/sessions/"+url.PathEscape(in.Session), nil)
		if err != nil {
			fail(w, http.StatusBadGateway, err.Error())
			return
		}
		if fmt.Sprint(s["client_reference_id"]) != acct.ID {
			fail(w, http.StatusForbidden, "That checkout belongs to another workspace.")
			return
		}
		if fmt.Sprint(s["status"]) != "complete" {
			fail(w, http.StatusConflict, "That checkout was not completed.")
			return
		}
		b := loadBilling(acct.Dir)
		b.Customer, b.Subscription = fmt.Sprint(s["customer"]), fmt.Sprint(s["subscription"])
		b, err = h.syncSubscription(r.Context(), acct, b)
		if err != nil {
			fail(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSON(w, map[string]any{"plan": activePlan(acct.Dir), "status": b.Status})
	})
	mux.HandleFunc("POST /app/api/billing/portal", func(w http.ResponseWriter, r *http.Request) {
		if !isAdmin(r) {
			fail(w, http.StatusForbidden, "Only an admin can change this.")
			return
		}
		b := loadBilling(acct.Dir)
		if h.StripeKey == "" || b.Customer == "" {
			fail(w, http.StatusBadRequest, "There is no subscription to manage yet.")
			return
		}
		s, err := h.stripe(r.Context(), http.MethodPost, "/v1/billing_portal/sessions", url.Values{"customer": {b.Customer}, "return_url": {base() + "/app/workspace?view=desks"}})
		if err != nil {
			fail(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSON(w, map[string]any{"url": s["url"]})
	})
}

// refreshBilling re-reads subscriptions once a day, so a cancellation or a
// failed card is noticed without a webhook.
func (h *Host) refreshBilling(ctx context.Context, acct *Account) {
	if h.StripeKey == "" {
		return
	}
	b := loadBilling(acct.Dir)
	if b.Subscription == "" {
		return
	}
	if t, err := time.Parse(time.RFC3339, b.Checked); err == nil && h.now().Sub(t) < 20*time.Hour {
		return
	}
	if _, err := h.syncSubscription(ctx, acct, b); err != nil {
		h.logf("billing: %s: %v", acct.ID, err)
	}
}
