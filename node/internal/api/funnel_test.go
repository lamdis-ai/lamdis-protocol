package api

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func startGuest(t *testing.T, handler http.Handler) string {
	t.Helper()
	w := call(handler, "POST", "/app/api/start", "", "")
	var s struct {
		Token string `json:"token"`
	}
	json.Unmarshal(w.Body.Bytes(), &s)
	if s.Token == "" {
		t.Fatalf("start: %d %s", w.Code, w.Body.String())
	}
	return s.Token
}

func callFrom(h http.Handler, path, token, from string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", path, nil)
	r.Header.Set("Authorization", "Bearer "+token)
	if from != "" {
		r.Header.Set("X-Lamdis-From", from)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func count(f *Funnel, day, step, label string) int {
	for _, r := range f.Rows("0000") {
		if r.Day == day && r.Step == step && r.Source == label {
			return r.N
		}
	}
	return 0
}

// A visit is counted once per account per day, under the page that first
// sent the account, and a later link from somewhere else doesn't move it.
func TestFunnelCountsVisitsOncePerDayFirstTouch(t *testing.T) {
	h, _, _, handler := testHost(t)
	h.Guests = true
	now := time.Date(2026, 11, 28, 15, 0, 0, 0, time.UTC)
	h.Now = func() time.Time { return now }

	tok := startGuest(t, handler)
	for i := 0; i < 3; i++ {
		if w := callFrom(handler, "/app/api/cases", tok, "utm_source=lamdis.ai&utm_content=appeal-external-review-request-letter"); w.Code != 200 {
			t.Fatalf("cases: %d %s", w.Code, w.Body.String())
		}
	}
	const label = "lamdis.ai/appeal-external-review-request-letter"
	if n := count(h.funnel, "2026-11-28", StepVisit, label); n != 1 {
		t.Fatalf("visits today = %d, want 1: %+v", n, h.funnel.Rows("0000"))
	}

	// Next day, arriving from a different link: counted again, same source.
	now = now.AddDate(0, 0, 1)
	callFrom(handler, "/app/api/cases", tok, "utm_source=lamdis.ai&utm_content=home")
	if n := count(h.funnel, "2026-11-29", StepVisit, label); n != 1 {
		t.Fatalf("next day visits = %d, want 1 under the first source: %+v", n, h.funnel.Rows("0000"))
	}

	// Steps are counted under the account's source.
	acct, _ := h.existingAccount(guestIDFor(t, h, tok))
	h.funnelStep(acct, StepCaseStart)
	h.funnelStep(acct, StepReadDone)
	h.funnelStep(acct, StepLetterDone)
	for _, s := range []string{StepCaseStart, StepReadDone, StepLetterDone} {
		if n := count(h.funnel, "2026-11-29", s, label); n != 1 {
			t.Fatalf("%s = %d, want 1", s, n)
		}
	}

	// Somebody with no utm is counted as direct.
	tok2 := startGuest(t, handler)
	callFrom(handler, "/app/api/cases", tok2, "")
	if n := count(h.funnel, "2026-11-29", StepVisit, "(direct)"); n != 1 {
		t.Fatalf("direct visits = %d, want 1", n)
	}
}

func guestIDFor(t *testing.T, h *Host, tok string) string {
	t.Helper()
	id, ok := h.readGuest(tok)
	if !ok {
		t.Fatal("bad guest token")
	}
	return id
}

// The counters file holds days, steps, sources and numbers, and nothing
// that points at a person: no account ids, no tokens.
func TestFunnelFileHoldsNoIdentifiers(t *testing.T) {
	h, _, _, handler := testHost(t)
	h.Guests = true
	tok := startGuest(t, handler)
	callFrom(handler, "/app/api/cases", tok, "utm_source=lamdis.ai&utm_content=home")
	id := guestIDFor(t, h, tok)
	raw, err := os.ReadFile(filepath.Join(h.Root, ".funnel.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), id) || strings.Contains(string(raw), tok) {
		t.Fatalf("counters mention the account: %s", raw)
	}
	var days map[string]map[string]int
	if err := json.Unmarshal(raw, &days); err != nil {
		t.Fatalf("not plain counters: %v %s", err, raw)
	}
	// And they survive a restart.
	if n := count(newFunnel(h.Root), h.today(), StepVisit, "lamdis.ai/home"); n != 1 {
		t.Fatalf("after reload visits = %d", n)
	}
}

// Junk utm values never become keys, and a flood of distinct ones is capped.
func TestFunnelRejectsJunkSources(t *testing.T) {
	for _, bad := range []string{"<script>", "a b", strings.Repeat("x", 65), "jane@example.com"} {
		if cleanUTM(bad) != "" {
			t.Errorf("cleanUTM(%q) kept it", bad)
		}
	}
	if cleanUTM("Lamdis.ai") != "lamdis.ai" {
		t.Error("case should fold")
	}
	f := newFunnel(t.TempDir())
	for i := 0; i < maxLabelsPerDay+50; i++ {
		f.Add("2026-11-28", StepVisit, fmt.Sprintf("s/%d", i))
	}
	if n := len(f.Rows("0000")); n > maxLabelsPerDay+1 {
		t.Fatalf("%d keys in a day, want at most %d", n, maxLabelsPerDay+1)
	}
	if count(f, "2026-11-28", StepVisit, "other") == 0 {
		t.Fatal("overflow should land in other")
	}
}

// /ops/stats answers only a fresh request signed with the owner's key.
func TestOpsStatsNeedsOwnerSignature(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(nil)
	t.Setenv("LAMDIS_OPS_PUBKEY", base64.StdEncoding.EncodeToString(pub))
	h, _, _, handler := testHost(t)
	h.funnel.Add(h.today(), StepCaseStart, "lamdis.ai/home")

	get := func(hdr string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/ops/stats?days=7", nil)
		if hdr != "" {
			r.Header.Set("X-Lamdis-Ops", hdr)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	sign := func(k ed25519.PrivateKey, ts int64) string {
		return fmt.Sprintf("%d.%s", ts, base64.StdEncoding.EncodeToString(ed25519.Sign(k, OpsStatsMessage(ts))))
	}
	now := h.now().Unix()
	if w := get(""); w.Code != http.StatusNotFound {
		t.Fatalf("unsigned: %d", w.Code)
	}
	_, other, _ := ed25519.GenerateKey(nil)
	if w := get(sign(other, now)); w.Code != http.StatusNotFound {
		t.Fatalf("wrong key: %d", w.Code)
	}
	if w := get(sign(priv, now-3600)); w.Code != http.StatusNotFound {
		t.Fatalf("stale: %d", w.Code)
	}
	// A guest's bearer token is not the owner.
	h.Guests = true
	r := httptest.NewRequest("GET", "/ops/stats", nil)
	r.Header.Set("Authorization", "Bearer "+startGuest(t, handler))
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("guest: %d", w.Code)
	}

	w = get(sign(priv, now))
	if w.Code != 200 {
		t.Fatalf("signed: %d %s", w.Code, w.Body.String())
	}
	var out struct {
		Rows []StatRow `json:"rows"`
	}
	json.Unmarshal(w.Body.Bytes(), &out)
	found := false
	for _, r := range out.Rows {
		if r.Step == StepCaseStart && r.Source == "lamdis.ai/home" && r.N == 1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("rows: %s", w.Body.String())
	}
}
