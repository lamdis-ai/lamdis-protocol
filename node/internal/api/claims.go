package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lamdis-ai/lamdis-protocol/node/internal/agent"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/cases"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/claims"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/desk"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/docs"
	protolog "github.com/lamdis-ai/lamdis-protocol/node/internal/log"
)

// The freight claims desk, on the hosted node. Mail and uploads in the
// claims channel become claim records; a person approves a claim once and
// it is emailed to the carrier from the channel's own address, so the
// carrier's answers come back into the channel and are filed on the claim;
// the statutory follow-ups go out on their own when the carrier is late.

// outbox is how the desk sends: Outbox when set (tests), else SES.
func (h *Host) outbox() RawSender {
	if h.Outbox != nil {
		return h.Outbox
	}
	if rs, ok := h.Mail.(RawSender); ok {
		return rs
	}
	return nil
}

func (h *Host) claimsEngine(acct *Account) *claims.Engine {
	ce := h.engine(acct)
	return &claims.Engine{NewModel: h.textModel(ce.NewModel), Spent: ce.Spent}
}

// textModel is the model for text-only structured steps: the Bedrock text
// model when one is configured, else the case model.
func (h *Host) textModel(fallback func(int) agent.Model) func(int) agent.Model {
	if h.NewCaseModel != nil || h.TextModel == "" {
		return fallback
	}
	return func(max int) agent.Model {
		b := agent.NewBedrock(h.TextModel, h.AWSRegion)
		if b == nil {
			return fallback(max)
		}
		b.MaxTokens = max + 2000 // room for the model's own reasoning
		return b
	}
}

// transcribe turns one document into text as cheaply as it can be done
// well: text files as they are, PDFs from their text layer, photos through
// Textract, and only what is left through the vision model.
func (h *Host) transcribe(ctx context.Context, acct *Account, ce *cases.Engine, d claims.Doc) (string, string, error) {
	data, typ, _, err := readAccountFile(acct.Dir, d.ID)
	if err != nil {
		return "", "", err
	}
	if typ == "" {
		typ = d.Type
	}
	switch {
	case strings.HasPrefix(typ, "text/"):
		return string(data), "text", nil
	case typ == "application/pdf":
		if t, _, ok := docs.PDFText(data); ok {
			return t, "pdf-text", nil
		}
	case strings.HasPrefix(typ, "image/") && h.OCR && (typ == "image/png" || typ == "image/jpeg"):
		if t, err := docs.NewTextract(h.AWSRegion).Read(ctx, data); err == nil {
			return t, "ocr", nil
		} else {
			h.logf("claims: %s: textract on %s: %v", acct.ID, d.Name, err)
		}
	}
	t, err := ce.Transcribe(ctx, &cases.Case{}, cases.Doc{ID: d.ID, Name: d.Name, Type: d.Type})
	return t, "vision", err
}

// readDocs transcribes files for the claim reader.
func (h *Host) readDocs(ctx context.Context, acct *Account, docs []claims.Doc) map[string]string {
	ce := h.engine(acct)
	out := map[string]string{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, d := range docs {
		d := d
		if t := cases.For(acct.Dir).Text("claims", d.ID); t != "" {
			out[d.ID] = t
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			t, how, err := h.transcribe(ctx, acct, ce, d)
			if err != nil {
				h.logf("claims: %s: could not read %s: %v", acct.ID, d.Name, err)
				return
			}
			h.logf("claims: %s: read %s by %s (%d chars)", acct.ID, d.Name, how, len(t))
			cases.For(acct.Dir).PutText("claims", d.ID, t)
			mu.Lock()
			out[d.ID] = t
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out
}

var claimLocks sync.Map

func claimLock(acct string) *sync.Mutex {
	v, _ := claimLocks.LoadOrStore(acct, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// wireClaims connects an account's messages to its desk.
func (h *Host) wireClaims(acct *Account) {
	acct.App.OnMessage = func(thread, text, from string, files []FileRef) {
		if d, ok := desk.For(acct.Dir).Desk(thread); ok {
			if from == "" && len(files) == 0 {
				return
			}
			go func() {
				ctx, cancel := context.WithTimeout(h.baseCtx(), 6*time.Minute)
				defer cancel()
				if err := h.deskIntake(ctx, acct, d, text, from, files); err != nil {
					h.logf("desk: %s: %v", acct.ID, err)
					h.claimNote(ctx, acct, d.Channel, "Lamdis could not read that message into the desk: "+err.Error()+". Open the desk to enter it by hand.")
				}
			}()
			return
		}
		cfg, ok := claims.For(acct.Dir).Config()
		if !ok || thread != cfg.Channel {
			return
		}
		// A person typing in the channel without a file is talking to the
		// agent, not filing a claim.
		if from == "" && len(files) == 0 {
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(h.baseCtx(), 6*time.Minute)
			defer cancel()
			if err := h.intake(ctx, acct, cfg, text, from, files); err != nil {
				h.logf("claims: %s: %v", acct.ID, err)
				h.claimNote(ctx, acct, cfg.Channel, "Lamdis could not read that message into a claim: "+err.Error()+". Open the Claims desk to enter it by hand.")
			}
		}()
	}
}

func (h *Host) baseCtx() context.Context {
	if h.ctx != nil {
		return h.ctx
	}
	return context.Background()
}

// claimNote writes the desk's own line into the channel without waking the
// agents there.
func (h *Host) claimNote(ctx context.Context, acct *Account, channel, text string) {
	acct.App.personAppend(ctx, channel, protolog.Draft{Kind: agent.KindNote, Lane: protolog.LaneContent,
		Body: map[string]any{"text": text, "via": "claims"}})
}

func toDocs(files []FileRef) []claims.Doc {
	var out []claims.Doc
	for _, f := range files {
		out = append(out, claims.Doc{ID: f.ID, Name: f.Name, Type: f.Type})
	}
	return out
}

// intake reads one message into the desk.
func (h *Host) intake(ctx context.Context, acct *Account, cfg claims.Config, text, from string, files []FileRef) error {
	mu := claimLock(acct.ID)
	mu.Lock()
	defer mu.Unlock()
	st := claims.For(acct.Dir)
	eng := h.claimsEngine(acct)
	var open []*claims.Claim
	for _, c := range st.List() {
		if claims.Open(c.Status) {
			open = append(open, c)
		}
	}
	names := ""
	for _, f := range files {
		names += "\n[attached: " + f.Name + "]"
	}
	who := from
	if who == "" {
		who = "a person on our team"
	}
	rep, err := eng.Classify(ctx, who, text+names, open)
	if err != nil {
		return err
	}
	// A carrier writing about a claim we never filed is still a new claim
	// to us only if it came from our side.
	if rep.Kind == "new_claim" || (rep.Claim == "" && rep.Kind == "other" && len(files) > 0 && h.fromOurSide(acct, from)) {
		return h.newClaim(ctx, acct, cfg, text, files)
	}
	if rep.Claim == "" {
		h.claimNote(ctx, acct, cfg.Channel, "This looks like a carrier reply ("+strings.ReplaceAll(rep.Kind, "_", " ")+") but it does not name a PRO, BOL or claim number we have. "+rep.Summary+" Open the Claims desk to record it on the right claim.")
		return nil
	}
	now := h.now()
	today := now.UTC().Format("2006-01-02")
	var line string
	c, err := st.Update(rep.Claim, now, func(c *claims.Claim) error {
		c.Docs = append(c.Docs, toDocs(files)...)
		if rep.CarrierClaimNo != "" && c.CarrierClaimNo == "" {
			c.CarrierClaimNo = rep.CarrierClaimNo
		}
		switch rep.Kind {
		case "acknowledgment":
			if c.AckAt == "" {
				c.AckAt = today
			}
			if c.Status == claims.StatusFiled {
				c.Status = claims.StatusAcknowledged
			}
			line = "The carrier acknowledged the claim"
		case "request_for_information":
			if c.AckAt == "" {
				c.AckAt = today
			}
			c.Status = claims.StatusInfo
			line = "The carrier asks for more: " + rep.Asks
		case "declined":
			c.AnsweredAt, c.DeclinedAt, c.Status = today, today, claims.StatusDeclined
			line = "The carrier declined the claim. You have two years from today to sue"
		case "settlement_offer":
			c.AnsweredAt, c.Status, c.Offer = today, claims.StatusOffer, rep.Amount
			line = "The carrier offered " + claims.Money(rep.Amount) + " against " + claims.Money(c.Amount()) + " claimed"
		case "payment":
			c.AnsweredAt, c.Status = today, claims.StatusPaid
			c.Paid += rep.Amount
			line = "The carrier paid " + claims.Money(rep.Amount)
		default:
			line = "The carrier wrote: " + rep.Summary
		}
		c.Log(now, line+" ("+from+").")
		return nil
	})
	if err != nil {
		return err
	}
	h.claimNote(ctx, acct, cfg.Channel, fmt.Sprintf("Claim %d, %s: %s. %s", c.Number, c.Ref(), line, rep.Summary))
	return nil
}

func (h *Host) fromOurSide(acct *Account, from string) bool {
	if from == "" {
		return true
	}
	if raw, err := os.ReadFile(filepath.Join(acct.Dir, "email_confirmed")); err == nil {
		own := strings.ToLower(strings.TrimSpace(string(raw)))
		if i := strings.LastIndex(own, "@"); i >= 0 && strings.HasSuffix(strings.ToLower(from), own[i:]) {
			return true
		}
	}
	return false
}

func (h *Host) newClaim(ctx context.Context, acct *Account, cfg claims.Config, text string, files []FileRef) error {
	if ok, why := h.roomForCase(acct); !ok {
		h.claimNote(ctx, acct, cfg.Channel, why)
		return nil
	}
	st := claims.For(acct.Dir)
	docs := toDocs(files)
	texts := h.readDocs(ctx, acct, docs)
	facts, err := h.claimsEngine(acct).Read(ctx, docs, texts, text)
	if err != nil {
		return err
	}
	now := h.now()
	c, err := st.New(cfg.Channel, now)
	if err != nil {
		return err
	}
	c, err = st.Update(c.ID, now, func(c *claims.Claim) error {
		c.Docs = docs
		for k, f := range facts {
			c.Set(k, f)
		}
		if c.Get("claimant") == "" && cfg.Company != "" {
			c.Set("claimant", claims.Fact{Value: cfg.Company, By: "person"})
		}
		if len(c.Missing()) == 0 {
			c.Status = claims.StatusReady
		}
		c.Log(now, fmt.Sprintf("Opened from %d document(s); %d facts read, each quoted from its page.", len(docs), len(facts)))
		return nil
	})
	if err != nil {
		return err
	}
	msg := fmt.Sprintf("New claim %d: %s", c.Number, c.Ref())
	if v := c.Get("carrier"); v != "" {
		msg += " against " + v
	}
	if a := c.Amount(); a > 0 {
		msg += ", " + claims.Money(a)
	}
	msg += "."
	if by, how, ok := c.FileBy(); ok {
		msg += " File by " + by.Format("January 2, 2006") + " (" + how + ")."
	}
	if m := c.Missing(); len(m) > 0 {
		msg += " Still needed before it can go: " + strings.Join(m, "; ") + "."
	} else {
		msg += " Ready to send: open the Claims desk, read the letter, and approve it."
	}
	h.claimNote(ctx, acct, cfg.Channel, msg)
	return nil
}

// --- sending --------------------------------------------------------------

func (h *Host) sendClaimMail(ctx context.Context, acct *Account, cfg claims.Config, c *claims.Claim, kind, subject, body string, attach bool) error {
	ob := h.outbox()
	if ob == nil {
		return userError("Sending is not set up on this server yet.")
	}
	addr, err := acct.App.ensureAddress(ctx, cfg.Channel)
	if err != nil {
		return err
	}
	to := strings.TrimSpace(c.Get("carrier_email"))
	if !strings.Contains(to, "@") {
		return userError("The claim needs the carrier's claims email address.")
	}
	cc := append([]string{}, cfg.CC...)
	if acct.App.OwnerEmail != nil {
		if e := acct.App.OwnerEmail(); strings.Contains(e, "@") {
			cc = append(cc, e)
		}
	}
	m := Outgoing{FromName: deskName(cfg, c), From: addr, ReplyTo: addr, To: []string{to}, CC: cc, Subject: subject, Body: body}
	if attach {
		total := 0
		for _, d := range c.Docs {
			data, typ, name, err := readAccountFile(acct.Dir, d.ID)
			if err != nil {
				continue
			}
			if total+len(data) > 9<<20 {
				break // SES takes 10 MB; the rest are listed in the letter
			}
			total += len(data)
			m.Files = append(m.Files, OutFile{Name: orName(name, d.Name), Type: typ, Data: data})
		}
	}
	if _, err := ob.SendRaw(ctx, m); err != nil {
		return err
	}
	// The carrier's answers must reach the channel.
	acct.App.allowSender(to)
	now := h.now()
	_, err = claims.For(acct.Dir).Update(c.ID, now, func(x *claims.Claim) error {
		x.Sent = append(x.Sent, claims.Sent{At: now.UTC().Format(time.RFC3339), Kind: kind, To: append([]string{to}, cc...), Subject: subject})
		x.Log(now, "Emailed "+to+": "+subject)
		return nil
	})
	return err
}

func orName(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func deskName(cfg claims.Config, c *claims.Claim) string {
	co := strings.TrimSpace(cfg.Company)
	if co == "" {
		co = c.Get("claimant")
	}
	if co == "" {
		return "Freight claims"
	}
	return co + " claims"
}

// allowSender lets one address (and its domain, when it is not webmail)
// email this account's channels.
func (a *App) allowSender(addr string) {
	addr = strings.ToLower(strings.TrimSpace(addr))
	at := strings.LastIndex(addr, "@")
	if at < 0 {
		return
	}
	inboundMu.Lock()
	defer inboundMu.Unlock()
	b := a.loadInbound()
	add := func(s string) {
		for _, x := range b.Senders {
			if x == s {
				return
			}
		}
		b.Senders = append(b.Senders, s)
	}
	add(addr)
	if d := addr[at+1:]; !webmail[d] {
		add(d)
	}
	a.saveInbound(b)
}

// FollowUps sends what the rules entitle each filed claim to, and posts the
// filing-deadline reminders. It runs hourly.
func (h *Host) FollowUps(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return
	case <-time.After(time.Minute):
	}
	for {
		h.mu.Lock()
		var accts []*Account
		for _, a := range h.accounts {
			accts = append(accts, a)
		}
		h.mu.Unlock()
		for _, a := range accts {
			h.followUpAccount(ctx, a)
			h.deskFollowUps(ctx, a)
			h.refreshBilling(ctx, a)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (h *Host) followUpAccount(ctx context.Context, acct *Account) {
	st := claims.For(acct.Dir)
	cfg, ok := st.Config()
	if !ok {
		return
	}
	now := h.now()
	for _, c := range st.List() {
		if fu := c.Due(now, cfg); fu != nil {
			if c.AutoFollow && cfg.Follow {
				if err := h.sendClaimMail(ctx, acct, cfg, c, fu.Kind, fu.Subject, fu.Body, false); err != nil {
					h.logf("claims: %s: follow-up on %s: %v", acct.ID, c.ID, err)
					continue
				}
				h.claimNote(ctx, acct, cfg.Channel, fmt.Sprintf("Claim %d, %s: the carrier is late, so Lamdis sent the follow-up the rules allow (%s).", c.Number, c.Ref(), fu.Subject))
			} else if alert := "followup-" + fu.Kind + "-" + now.Format("2006-01-02"); !hasAlert(c, "followup-"+fu.Kind) {
				st.Update(c.ID, now, func(x *claims.Claim) error { x.Alerts = append(x.Alerts, alert); return nil })
				h.claimNote(ctx, acct, cfg.Channel, fmt.Sprintf("Claim %d, %s: the carrier is late. A follow-up is ready to send in the Claims desk.", c.Number, c.Ref()))
			}
		}
		if c.FiledAt == "" && claims.Open(c.Status) {
			if by, _, ok := c.FileBy(); ok {
				days := int(by.Sub(now.UTC().Truncate(24*time.Hour)) / (24 * time.Hour))
				for _, w := range []int{30, 7, 1} {
					key := fmt.Sprintf("file-%d", w)
					if days <= w && days >= 0 && !hasAlert(c, key) {
						st.Update(c.ID, now, func(x *claims.Claim) error { x.Alerts = append(x.Alerts, key); return nil })
						h.claimNote(ctx, acct, cfg.Channel, fmt.Sprintf("Claim %d, %s must be filed by %s (%d days). Still needed: %s.", c.Number, c.Ref(), by.Format("January 2, 2006"), days, strings.Join(c.Missing(), "; ")))
						break
					}
				}
			}
		}
	}
}

func hasAlert(c *claims.Claim, prefix string) bool {
	for _, a := range c.Alerts {
		if strings.HasPrefix(a, prefix) {
			return true
		}
	}
	return false
}

// --- HTTP -----------------------------------------------------------------

type claimRow struct {
	ID      string           `json:"id"`
	Number  int              `json:"number"`
	Ref     string           `json:"ref"`
	Carrier string           `json:"carrier"`
	Amount  float64          `json:"amount"`
	Paid    float64          `json:"paid"`
	Offer   float64          `json:"offer"`
	Status  string           `json:"status"`
	Next    *claims.Deadline `json:"next,omitempty"`
	Missing int              `json:"missing"`
	Updated string           `json:"updated"`
}

func (h *Host) registerClaims(acct *Account, mux *http.ServeMux) {
	st := claims.For(acct.Dir)
	fail := func(w http.ResponseWriter, code int, msg string) {
		writeStatusJSON(w, code, map[string]any{"error": msg})
	}
	get := func(w http.ResponseWriter, r *http.Request) (*claims.Claim, claims.Config, bool) {
		cfg, ok := st.Config()
		if !ok {
			fail(w, http.StatusNotFound, "There is no claims desk here. Set up Logistics first.")
			return nil, cfg, false
		}
		c, err := st.Get(r.PathValue("id"))
		if err != nil {
			fail(w, http.StatusNotFound, "No such claim.")
			return nil, cfg, false
		}
		return c, cfg, true
	}
	full := func(w http.ResponseWriter, c *claims.Claim, cfg claims.Config) {
		docs := []map[string]any{}
		for _, d := range c.Docs {
			docs = append(docs, map[string]any{"id": d.ID, "name": d.Name, "type": d.Type, "url": h.fileURL(acct.ID, d.ID)})
		}
		writeJSON(w, map[string]any{"claim": c, "deadlines": c.Deadlines(h.now()), "missing": c.Missing(), "letter": c.LetterText(cfg),
			"subject": c.Subject(), "due": c.Due(h.now(), cfg), "docs": docs, "fields": claims.Fields, "can_send": h.outbox() != nil})
	}

	mux.HandleFunc("GET /app/api/claims", func(w http.ResponseWriter, r *http.Request) {
		cfg, ok := st.Config()
		if !ok {
			writeJSON(w, map[string]any{"enabled": false})
			return
		}
		now := h.now()
		rows := []claimRow{}
		var open, late int
		var claimed, recovered, offered float64
		for _, c := range st.List() {
			row := claimRow{ID: c.ID, Number: c.Number, Ref: c.Ref(), Carrier: c.Get("carrier"), Amount: c.Amount(), Paid: c.Paid, Offer: c.Offer,
				Status: c.Status, Next: c.Next(now), Missing: len(c.Missing()), Updated: c.Updated}
			rows = append(rows, row)
			claimed += c.Amount()
			recovered += c.Paid
			if c.Status == claims.StatusOffer {
				offered += c.Offer
			}
			if claims.Open(c.Status) {
				open++
				if row.Next != nil && row.Next.State == "late" {
					late++
				}
			}
		}
		// Most urgent first: late, then nearest deadline; closed last.
		sort.SliceStable(rows, func(i, j int) bool {
			a, b := rows[i], rows[j]
			if claims.Open(a.Status) != claims.Open(b.Status) {
				return claims.Open(a.Status)
			}
			ad, bd := 1<<30, 1<<30
			if a.Next != nil {
				ad = a.Next.Days
			}
			if b.Next != nil {
				bd = b.Next.Days
			}
			return ad < bd
		})
		addr, _ := acct.App.ensureAddressIfEnabled(r.Context(), cfg.Channel)
		writeJSON(w, map[string]any{"enabled": true, "channel": cfg.Channel, "address": addr, "settings": cfg, "can_send": h.outbox() != nil,
			"claims": rows, "totals": map[string]any{"open": open, "late": late, "claimed": claimed, "recovered": recovered, "offered": offered}})
	})
	mux.HandleFunc("GET /app/api/claims/{id}", func(w http.ResponseWriter, r *http.Request) {
		if c, cfg, ok := get(w, r); ok {
			full(w, c, cfg)
		}
	})
	mux.HandleFunc("POST /app/api/claims/new", func(w http.ResponseWriter, r *http.Request) {
		if ok, why := h.roomForCase(acct); !ok {
			fail(w, http.StatusPaymentRequired, why)
			return
		}
		cfg, ok := st.Config()
		if !ok {
			fail(w, http.StatusNotFound, "There is no claims desk here.")
			return
		}
		c, err := st.New(cfg.Channel, h.now())
		if err != nil {
			fail(w, http.StatusInternalServerError, "internal error")
			return
		}
		if cfg.Company != "" {
			c, _ = st.Update(c.ID, h.now(), func(c *claims.Claim) error {
				c.Set("claimant", claims.Fact{Value: cfg.Company, By: "person"})
				c.Log(h.now(), "Opened by hand.")
				return nil
			})
		}
		full(w, c, cfg)
	})
	mux.HandleFunc("POST /app/api/claims/{id}", func(w http.ResponseWriter, r *http.Request) {
		_, cfg, ok := get(w, r)
		if !ok {
			return
		}
		var in struct {
			Facts          map[string]string `json:"facts"`
			Letter         *string           `json:"letter"`
			FilingDays     *int              `json:"filing_days"`
			CarrierClaimNo *string           `json:"carrier_claim_no"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 1<<17)).Decode(&in) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		now := h.now()
		c, err := st.Update(r.PathValue("id"), now, func(c *claims.Claim) error {
			known := map[string]bool{}
			for _, f := range claims.Fields {
				known[f.Name] = true
			}
			for k, v := range in.Facts {
				if !known[k] || len(v) > 2000 {
					continue
				}
				v = strings.TrimSpace(v)
				if strings.HasSuffix(k, "_date") && v != "" {
					t, ok := claims.ParseDate(v)
					if !ok {
						return userError("Write dates as YYYY-MM-DD.")
					}
					v = t.Format("2006-01-02")
				}
				if old := c.Get(k); old != v {
					c.Set(k, claims.Fact{Value: v, By: "person"})
					c.Log(now, fmt.Sprintf("%s set to %q by hand.", k, v))
				}
			}
			if in.Letter != nil {
				c.Letter = strings.TrimSpace(*in.Letter)
				if c.Letter == strings.TrimSpace(c.DefaultLetter(cfg)) {
					c.Letter = ""
				}
			}
			if in.FilingDays != nil && *in.FilingDays >= 0 && *in.FilingDays < 3650 {
				c.FilingDays = *in.FilingDays
			}
			if in.CarrierClaimNo != nil {
				c.CarrierClaimNo = strings.TrimSpace(*in.CarrierClaimNo)
			}
			if c.FiledAt == "" {
				if len(c.Missing()) == 0 {
					c.Status = claims.StatusReady
				} else {
					c.Status = claims.StatusDraft
				}
			}
			return nil
		})
		if err != nil {
			if ue, ok := err.(userError); ok {
				fail(w, http.StatusBadRequest, string(ue))
				return
			}
			fail(w, http.StatusInternalServerError, "internal error")
			return
		}
		full(w, c, cfg)
	})
	mux.HandleFunc("POST /app/api/claims/{id}/send", func(w http.ResponseWriter, r *http.Request) {
		c, cfg, ok := get(w, r)
		if !ok {
			return
		}
		if c.FiledAt != "" {
			fail(w, http.StatusConflict, "This claim was already sent.")
			return
		}
		if m := c.Missing(); len(m) > 0 {
			fail(w, http.StatusBadRequest, "Still needed: "+strings.Join(m, "; ")+".")
			return
		}
		if err := h.sendClaimMail(r.Context(), acct, cfg, c, "claim", c.Subject(), c.LetterText(cfg), true); err != nil {
			fail(w, http.StatusBadGateway, err.Error())
			return
		}
		now := h.now()
		c, _ = st.Update(c.ID, now, func(c *claims.Claim) error {
			c.FiledAt = now.UTC().Format("2006-01-02")
			c.Status = claims.StatusFiled
			c.AutoFollow = cfg.Follow
			c.Log(now, "Approved and filed by "+actorLabel(r)+".")
			return nil
		})
		msg := fmt.Sprintf("Claim %d, %s filed with %s. The carrier must acknowledge by %s and answer by %s.", c.Number, c.Ref(), c.Get("carrier"),
			now.AddDate(0, 0, 30).Format("January 2"), now.AddDate(0, 0, 120).Format("January 2, 2006"))
		if c.AutoFollow {
			msg += " If they are late, Lamdis follows up on its own."
		}
		h.claimNote(r.Context(), acct, cfg.Channel, msg)
		full(w, c, cfg)
	})
	mux.HandleFunc("POST /app/api/claims/{id}/followup", func(w http.ResponseWriter, r *http.Request) {
		c, cfg, ok := get(w, r)
		if !ok {
			return
		}
		fu := c.Due(h.now(), cfg)
		if fu == nil {
			fail(w, http.StatusConflict, "No follow-up is due on this claim.")
			return
		}
		if err := h.sendClaimMail(r.Context(), acct, cfg, c, fu.Kind, fu.Subject, fu.Body, false); err != nil {
			fail(w, http.StatusBadGateway, err.Error())
			return
		}
		c, _ = st.Get(c.ID)
		full(w, c, cfg)
	})
	mux.HandleFunc("POST /app/api/claims/{id}/record", func(w http.ResponseWriter, r *http.Request) {
		_, cfg, ok := get(w, r)
		if !ok {
			return
		}
		var in struct {
			Status string  `json:"status"`
			Amount float64 `json:"amount"`
			Date   string  `json:"date"`
			Note   string  `json:"note"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&in) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		now := h.now()
		day := now.UTC().Format("2006-01-02")
		if t, ok := claims.ParseDate(in.Date); ok {
			day = t.Format("2006-01-02")
		}
		c, err := st.Update(r.PathValue("id"), now, func(c *claims.Claim) error {
			switch in.Status {
			case claims.StatusAcknowledged:
				c.AckAt = day
				c.Status = in.Status
			case claims.StatusInfo:
				c.Status = in.Status
				if c.AckAt == "" {
					c.AckAt = day
				}
			case claims.StatusOffer:
				c.Status, c.Offer, c.AnsweredAt = in.Status, in.Amount, day
			case claims.StatusPaid:
				c.Status, c.AnsweredAt = in.Status, day
				c.Paid += in.Amount
			case claims.StatusDeclined:
				c.Status, c.AnsweredAt, c.DeclinedAt = in.Status, day, day
			case claims.StatusClosed:
				c.Status = in.Status
			case claims.StatusFiled:
				// Filed some other way (a carrier portal, the post).
				if c.FiledAt == "" {
					c.FiledAt = day
				}
				c.Status = in.Status
				c.AutoFollow = cfg.Follow
			default:
				return userError("Unknown status.")
			}
			line := "Recorded by hand: " + in.Status
			if in.Amount > 0 {
				line += " " + claims.Money(in.Amount)
			}
			if strings.TrimSpace(in.Note) != "" {
				line += " — " + strings.TrimSpace(in.Note)
			}
			c.Log(now, line)
			return nil
		})
		if err != nil {
			if ue, ok := err.(userError); ok {
				fail(w, http.StatusBadRequest, string(ue))
				return
			}
			fail(w, http.StatusInternalServerError, "internal error")
			return
		}
		full(w, c, cfg)
	})
	mux.HandleFunc("POST /app/api/claims/settings", func(w http.ResponseWriter, r *http.Request) {
		if !isAdmin(r) {
			fail(w, http.StatusForbidden, "Only an admin can change this.")
			return
		}
		cfg, ok := st.Config()
		if !ok {
			fail(w, http.StatusNotFound, "There is no claims desk here.")
			return
		}
		var in struct {
			Company  *string  `json:"company"`
			FromName *string  `json:"from_name"`
			CC       []string `json:"cc"`
			Follow   *bool    `json:"follow"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&in) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		if in.Company != nil {
			cfg.Company = strings.TrimSpace(*in.Company)
		}
		if in.FromName != nil {
			cfg.FromName = strings.TrimSpace(*in.FromName)
		}
		if in.CC != nil {
			cfg.CC = nil
			for _, x := range in.CC {
				if x = strings.TrimSpace(x); strings.Contains(x, "@") && !strings.ContainsAny(x, " <>,;") && len(cfg.CC) < 5 {
					cfg.CC = append(cfg.CC, x)
				}
			}
		}
		if in.Follow != nil {
			cfg.Follow = *in.Follow
		}
		if err := st.SaveConfig(cfg); err != nil {
			fail(w, http.StatusInternalServerError, "internal error")
			return
		}
		writeJSON(w, map[string]any{"settings": cfg})
	})
}

// ensureAddressIfEnabled is the channel's address when email in is on.
func (a *App) ensureAddressIfEnabled(ctx context.Context, thread string) (string, error) {
	if a.InboundDomain == "" {
		return "", nil
	}
	return a.ensureAddress(ctx, thread)
}
