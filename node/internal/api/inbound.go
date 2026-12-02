package api

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lamdis-ai/lamdis-protocol/node/internal/inbound"
	protolog "github.com/lamdis-ai/lamdis-protocol/node/internal/log"
)

// Email in: every channel can have its own address. Forward a thread to it
// and the email, with its attachments, becomes a message in the channel,
// which wakes whoever works there.
//
// An address that anyone can write to is an address anyone can give the
// agent instructions through, so mail is taken only from senders the
// account allows: by default the signed-in person's own company domain (or,
// for a webmail address, that one address), plus whoever they add.

type inboundBook struct {
	Addresses map[string]inboundAddr `json:"addresses"`
	Senders   []string               `json:"senders,omitempty"`
	// Held is the last few messages that were refused, so the person can see
	// why something they forwarded never arrived.
	Held []inboundHeld `json:"held,omitempty"`
}

type inboundAddr struct {
	Thread  string `json:"thread"`
	Created string `json:"created"`
}

type inboundHeld struct {
	At      string `json:"at"`
	From    string `json:"from"`
	Subject string `json:"subject"`
	Why     string `json:"why"`
}

var inboundMu sync.Mutex

func (a *App) inboundFile() string { return filepath.Join(a.DataDir, "inbound.json") }

func (a *App) loadInbound() inboundBook {
	b := inboundBook{Addresses: map[string]inboundAddr{}}
	if raw, err := os.ReadFile(a.inboundFile()); err == nil {
		json.Unmarshal(raw, &b)
	}
	if b.Addresses == nil {
		b.Addresses = map[string]inboundAddr{}
	}
	return b
}

func (a *App) saveInbound(b inboundBook) error {
	raw, _ := json.MarshalIndent(b, "", " ")
	tmp := a.inboundFile() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, a.inboundFile())
}

func (a *App) registerInbound(mux *http.ServeMux) {
	mux.HandleFunc("GET /app/api/thread/{id}/inbound", a.owner(a.handleInboundGet))
	mux.HandleFunc("POST /app/api/thread/{id}/inbound", a.owner(a.handleInboundCreate))
	mux.HandleFunc("POST /app/api/inbound/senders", a.owner(a.handleInboundSenders))
}

func (a *App) addressFor(thread string) string {
	for tok, ad := range a.loadInbound().Addresses {
		if ad.Thread == thread {
			return tok + "@" + a.InboundDomain
		}
	}
	return ""
}

func (a *App) handleInboundGet(w http.ResponseWriter, r *http.Request) {
	if a.InboundDomain == "" {
		writeJSON(w, map[string]any{"enabled": false})
		return
	}
	b := a.loadInbound()
	writeJSON(w, map[string]any{"enabled": true, "address": a.addressFor(r.PathValue("id")),
		"senders": a.allowedSenders(b), "held": b.Held})
}

func (a *App) handleInboundCreate(w http.ResponseWriter, r *http.Request) {
	addr, err := a.ensureAddress(r.Context(), r.PathValue("id"))
	if err != nil {
		writeJSON(w, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, map[string]any{"address": addr})
}

// ensureAddress gives a channel its address, or returns the one it has.
func (a *App) ensureAddress(ctx context.Context, thread string) (string, error) {
	if a.InboundDomain == "" {
		return "", userError("Email in is not available on this node.")
	}
	if _, err := a.Store.Thread(ctx, thread); err != nil {
		return "", userError("No such channel.")
	}
	inboundMu.Lock()
	defer inboundMu.Unlock()
	if addr := a.addressFor(thread); addr != "" {
		return addr, nil
	}
	tok := newInboundToken()
	if a.InboundRegister != nil {
		if err := a.InboundRegister(tok); err != nil {
			return "", err
		}
	}
	b := a.loadInbound()
	b.Addresses[tok] = inboundAddr{Thread: thread, Created: a.now().UTC().Format(time.RFC3339)}
	if err := a.saveInbound(b); err != nil {
		return "", err
	}
	return tok + "@" + a.InboundDomain, nil
}

// newInboundToken is ten characters nobody will guess: lowercase letters
// and digits without the ones people misread.
func newInboundToken() string {
	const alphabet = "abcdefghjkmnpqrstuvwxyz23456789"
	b := make([]byte, 10)
	rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

func (a *App) handleInboundSenders(w http.ResponseWriter, r *http.Request) {
	if !isAdmin(r) {
		writeStatusJSON(w, http.StatusForbidden, map[string]any{"error": "Only an admin can change who may email in."})
		return
	}
	var in struct {
		Senders []string `json:"senders"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&in) != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var clean []string
	for _, s := range in.Senders {
		s = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), "@")))
		if s == "" || strings.ContainsAny(s, " <>,;") || !strings.Contains(s, ".") {
			continue
		}
		clean = append(clean, s)
		if len(clean) == 50 {
			break
		}
	}
	inboundMu.Lock()
	b := a.loadInbound()
	b.Senders = clean
	err := a.saveInbound(b)
	inboundMu.Unlock()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"senders": a.allowedSenders(b)})
}

// webmail domains are shared by everyone, so allowing one would allow the
// world; a person on one of them is allowed as their own address only.
var webmail = map[string]bool{"gmail.com": true, "googlemail.com": true, "yahoo.com": true, "outlook.com": true,
	"hotmail.com": true, "live.com": true, "icloud.com": true, "me.com": true, "aol.com": true, "proton.me": true,
	"protonmail.com": true, "gmx.com": true, "mail.com": true, "yandex.com": true, "zoho.com": true}

// allowedSenders is the effective list: what the person added, and their
// own domain (or address) when they are signed in.
func (a *App) allowedSenders(b inboundBook) []string {
	out := append([]string{}, b.Senders...)
	if a.OwnerEmail != nil {
		if e := strings.ToLower(strings.TrimSpace(a.OwnerEmail())); strings.Contains(e, "@") {
			d := e[strings.LastIndex(e, "@")+1:]
			if webmail[d] {
				out = append(out, e)
			} else {
				out = append(out, d)
			}
		}
	}
	return out
}

func senderAllowed(from string, allowed []string) bool {
	from = strings.ToLower(from)
	at := strings.LastIndex(from, "@")
	if at < 0 {
		return false
	}
	dom := from[at+1:]
	for _, s := range allowed {
		if s == from || s == dom || (!strings.Contains(s, "@") && strings.HasSuffix(dom, "."+s)) {
			return true
		}
	}
	return false
}

// Deliver puts one email into the channel its address belongs to. It
// returns what happened, for the host's log.
func (a *App) Deliver(ctx context.Context, token string, m *inbound.Message) (string, error) {
	inboundMu.Lock()
	b := a.loadInbound()
	inboundMu.Unlock()
	ad, ok := b.Addresses[token]
	if !ok {
		return "unknown address", nil
	}
	why := ""
	switch {
	case !m.Clean:
		why = "marked as spam or a virus"
	case !senderAllowed(m.From, a.allowedSenders(b)):
		why = "the sender is not on the allowed list"
	}
	if why != "" {
		inboundMu.Lock()
		b = a.loadInbound()
		b.Held = append([]inboundHeld{{At: a.now().UTC().Format(time.RFC3339), From: m.From, Subject: m.Subject, Why: why}}, b.Held...)
		if len(b.Held) > 20 {
			b.Held = b.Held[:20]
		}
		a.saveInbound(b)
		inboundMu.Unlock()
		return "held: " + why, nil
	}
	var refs []FileRef
	var skipped []string
	for _, at := range m.Attachments {
		if len(refs) == 10 {
			skipped = append(skipped, at.Name+" (more than ten files)")
			continue
		}
		ref, err := a.saveFile(cleanName(at.Name), at.Data)
		if err != nil {
			skipped = append(skipped, at.Name)
			continue
		}
		refs = append(refs, ref)
	}
	var t strings.Builder
	who := m.From
	if m.FromName != "" {
		who = m.FromName + " <" + m.From + ">"
	}
	fmt.Fprintf(&t, "Email from %s\nSubject: %s\n", who, m.Subject)
	if m.Date != "" {
		fmt.Fprintf(&t, "Sent: %s\n", m.Date)
	}
	if m.Text != "" {
		t.WriteString("\n" + m.Text)
	}
	if len(skipped) > 0 {
		t.WriteString("\n\nNot kept (Lamdis takes PDFs, images and text files): " + strings.Join(skipped, ", "))
	}
	body := map[string]any{"text": strings.TrimSpace(t.String()), "via": "email"}
	if len(refs) > 0 {
		body["files"] = refs
	}
	e, err := a.personAppend(ctx, ad.Thread, protolog.Draft{Kind: protolog.KindMessage, Lane: protolog.LaneContent, Body: body})
	if err != nil {
		return "", err
	}
	a.replyAsTheySeeFit(ad.Thread, e.ID)
	if a.OnMessage != nil {
		a.OnMessage(ad.Thread, strings.TrimSpace(t.String()), m.From, refs)
	}
	return fmt.Sprintf("posted with %d files", len(refs)), nil
}
