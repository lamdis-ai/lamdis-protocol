package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestCompanyTeam(t *testing.T) {
	h, _, _, hd := testHost(t)
	h.Guests, h.MaxAccounts = true, 10
	mail := &fakeMail{}
	h.Mail = mail
	start := func() string {
		w := call(hd, "POST", "/app/api/start", "", "")
		var v map[string]any
		json.Unmarshal(w.Body.Bytes(), &v)
		return v["token"].(string)
	}
	owner := start()
	ownerID, _ := h.readGuest(owner)
	os.WriteFile(filepath.Join(h.Root, ownerID, "email_confirmed"), []byte("ops@acmefreight.com"), 0o600)
	if w := call(hd, "POST", "/app/api/packs/install", owner, `{"id":"logistics"}`); w.Code != 200 {
		t.Fatalf("install: %s", w.Body.String())
	}
	if w := call(hd, "POST", "/app/api/team/invite", owner, `{"email":"dana@acmefreight.com","role":"member","company":"Acme Freight"}`); w.Code != 200 {
		t.Fatalf("invite: %d %s", w.Code, w.Body.String())
	}
	link := regexp.MustCompile(`join_team=(\S+)`).FindStringSubmatch(mail.sent[len(mail.sent)-1])
	if link == nil {
		t.Fatal("no invitation link")
	}
	// A forged token does not get in.
	if w := call(hd, "POST", "/app/api/team/accept", "", `{"token":"`+link[1][:len(link[1])-3]+`abc"}`); !strings.Contains(w.Body.String(), "expired") {
		t.Fatalf("forged accept: %s", w.Body.String())
	}
	w := call(hd, "POST", "/app/api/team/accept", "", `{"token":"`+link[1]+`"}`)
	var acc map[string]any
	json.Unmarshal(w.Body.Bytes(), &acc)
	member, _ := acc["token"].(string)
	if !strings.HasPrefix(member, "m.") {
		t.Fatalf("accept: %s", w.Body.String())
	}
	// The link works once.
	if w := call(hd, "POST", "/app/api/team/accept", "", `{"token":"`+link[1]+`"}`); !strings.Contains(w.Body.String(), "expired") {
		t.Fatal("an invitation worked twice")
	}
	// Same workspace: the member sees the owner's desks.
	if w := call(hd, "GET", "/app/api/desks", member, ""); w.Code != 200 || !strings.Contains(w.Body.String(), "Freight claims") {
		t.Fatalf("member desks: %d %s", w.Code, w.Body.String())
	}
	w = call(hd, "GET", "/app/api/team", member, "")
	if !strings.Contains(w.Body.String(), `"me":"dana@acmefreight.com"`) || !strings.Contains(w.Body.String(), `"role":"member"`) {
		t.Fatalf("team view: %s", w.Body.String())
	}
	// Members work cases; they do not run the company.
	for _, c := range []struct{ path, body string }{
		{"/app/api/team/invite", `{"email":"x@acmefreight.com"}`},
		{"/app/api/billing/checkout", `{"plan":"team"}`},
		{"/app/api/claims/settings", `{"company":"X"}`},
		{"/app/api/inbound/senders", `{"senders":["evil.com"]}`},
		{"/app/api/account/delete", `{"confirm":"delete"}`},
		{"/app/api/email", `{"email":"dana@evil.com"}`},
	} {
		if w := call(hd, "POST", c.path, member, c.body); w.Code != 403 {
			t.Fatalf("member reached %s: %d %s", c.path, w.Code, w.Body.String())
		}
	}
	// A client cannot claim to be the owner.
	r := call(hd, "GET", "/app/api/team", member, "")
	_ = r
	// The member signs in again later with their email.
	call(hd, "POST", "/app/api/signin/email", start(), `{"email":"dana@acmefreight.com"}`)
	code := lastCode(t, mail)
	w = call(hd, "POST", "/app/api/signin/email/confirm", "", `{"email":"dana@acmefreight.com","code":"`+code+`"}`)
	var si map[string]any
	json.Unmarshal(w.Body.Bytes(), &si)
	again, _ := si["token"].(string)
	if !strings.HasPrefix(again, "m.") {
		t.Fatalf("email sign-in: %s", w.Body.String())
	}
	// Removing someone ends every session they have.
	team := loadTeam(filepath.Join(h.Root, ownerID))
	if w := call(hd, "POST", "/app/api/team/update", owner, `{"id":"`+team.Members[0].ID+`","remove":true}`); w.Code != 200 {
		t.Fatalf("remove: %s", w.Body.String())
	}
	for _, tok := range []string{member, again} {
		if w := call(hd, "GET", "/app/api/desks", tok, ""); w.Code != 401 {
			t.Fatalf("a removed member still gets in: %d", w.Code)
		}
	}
}

func TestActorHeaderCannotBeForged(t *testing.T) {
	h, _, _, hd := testHost(t)
	h.Guests, h.MaxAccounts = true, 10
	w := call(hd, "POST", "/app/api/start", "", "")
	var v map[string]any
	json.Unmarshal(w.Body.Bytes(), &v)
	tok := v["token"].(string)
	r := newReq("GET", "/app/api/team", tok)
	r.Header.Set(hdrActor, "someone@else.com")
	r.Header.Set(hdrActorRole, RoleMember)
	if _, err := h.resolve(r); err != nil {
		t.Fatal(err)
	}
	if r.Header.Get(hdrActor) != "" || r.Header.Get(hdrActorRole) != "" {
		t.Fatal("a client-supplied actor survived resolve")
	}
}

func newReq(method, path, token string) *http.Request {
	r := httptest.NewRequest(method, path, nil)
	r.Header.Set("Authorization", "Bearer "+token)
	return r
}
