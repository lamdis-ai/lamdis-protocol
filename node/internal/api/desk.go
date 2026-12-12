package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/lamdis-ai/lamdis-protocol/node/internal/claims"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/desk"
)

// Desks: casework as records for every industry (see package desk). Mail and
// files in a desk's channel open or update records; drafts go out from the
// channel's own address after a person approves them; follow-ups the
// workflow defines go out on their own when the desk allows it.

func (h *Host) deskEngine(acct *Account) *desk.Engine {
	ce := h.engine(acct)
	return &desk.Engine{NewModel: h.textModel(ce.NewModel), Spent: ce.Spent}
}

// deskIntake reads one message into a desk. It runs in the background.
func (h *Host) deskIntake(ctx context.Context, acct *Account, d desk.Settings, text, from string, files []FileRef) error {
	mu := claimLock(acct.ID)
	mu.Lock()
	defer mu.Unlock()
	st := desk.For(acct.Dir)
	w := d.Workflow
	var open []*desk.Record
	for _, r := range st.List(d.Channel) {
		if !w.IsClosed(r.Status) {
			open = append(open, r)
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
	eng := h.deskEngine(acct)
	sorted, err := eng.Classify(ctx, w, who, text+names, open)
	if err != nil {
		return err
	}
	docs := []desk.Doc{}
	for _, f := range files {
		docs = append(docs, desk.Doc{ID: f.ID, Name: f.Name, Type: f.Type})
	}
	var texts map[string]string
	if len(docs) > 0 || sorted.Record == "" {
		cd := make([]claims.Doc, len(docs))
		for i, x := range docs {
			cd[i] = claims.Doc{ID: x.ID, Name: x.Name, Type: x.Type}
		}
		texts = h.readDocs(ctx, acct, cd)
	}
	now := h.now()
	if sorted.Record == "" && sorted.Kind != "new" && !h.fromOurSide(acct, from) {
		h.claimNote(ctx, acct, d.Channel, "A reply that does not match any open "+w.Noun+": "+sorted.Summary+" Open the desk to put it on the right one.")
		return nil
	}
	// Read first, so a record never shows up half-read.
	facts, kinds, err := eng.Read(ctx, w, docs, texts, text)
	if err != nil {
		return err
	}
	var rec *desk.Record
	if sorted.Record == "" {
		if ok, why := h.roomForCase(acct); !ok {
			h.claimNote(ctx, acct, d.Channel, why)
			return nil
		}
		rec, err = st.New(d, now)
	} else {
		rec, err = st.Get(sorted.Record)
	}
	if err != nil {
		return err
	}
	status := ""
	for _, rp := range w.Replies {
		if rp.Kind == sorted.Kind && rp.Status != "" {
			status = rp.Status
		}
	}
	added := 0
	rec, err = st.Update(rec.ID, now, func(r *desk.Record) error {
		for i := range docs {
			docs[i].Kind = kinds[docs[i].ID]
		}
		r.Docs = append(r.Docs, docs...)
		for k, f := range facts {
			// What a person typed wins over what a later document says.
			if old, ok := r.Facts[k]; ok && old.By == "person" {
				continue
			}
			if r.Get(k) != f.Value {
				added++
			}
			r.Set(k, f)
		}
		if status != "" {
			r.Status = status
		}
		line := fmt.Sprintf("%s: %d document(s), %d value(s) read with their sources.", orDefault(sorted.Summary, "Message received"), len(docs), added)
		if from != "" {
			line += " From " + from + "."
		}
		r.Log(now, line)
		return nil
	})
	if err != nil {
		return err
	}
	msg := fmt.Sprintf("%s %d, %s: ", strings.Title(w.Noun), rec.Number, rec.Title(w))
	if sorted.Record == "" {
		msg += "opened. "
	} else {
		msg += sorted.Summary + " "
	}
	if nx := rec.Next(w, now); nx != nil {
		msg += nx.Label + " " + nx.Date + ". "
	}
	if m := append(rec.MissingDocs(w), rec.MissingFields(w)...); len(m) > 0 {
		msg += "Still missing: " + strings.Join(m, "; ") + "."
	} else {
		msg += "The file is complete."
	}
	h.claimNote(ctx, acct, d.Channel, msg)
	return nil
}

func orDefault(s, d string) string {
	if strings.TrimSpace(s) == "" {
		return d
	}
	return s
}

// sendDraft emails one draft from the desk's address.
func (h *Host) sendDraft(ctx context.Context, acct *Account, d desk.Settings, r *desk.Record, dr desk.Draft, key, by string) error {
	ob := h.outbox()
	if ob == nil {
		return userError("Sending is not set up on this server yet.")
	}
	to := r.Get(dr.To)
	if !strings.Contains(to, "@") {
		f, _ := d.Workflow.Field(dr.To)
		return userError("Add the " + strings.ToLower(f.Label) + " first.")
	}
	addr, err := acct.App.ensureAddress(ctx, d.Channel)
	if err != nil {
		return err
	}
	now := h.now()
	subject, body := r.Draft(d.Workflow, d, dr, now)
	if strings.Contains(subject+body, "[") && strings.Contains(subject+body, "]") {
		for _, f := range d.Workflow.Fields {
			if strings.Contains(subject+body, "["+strings.ToLower(f.Label)+"]") {
				return userError("Fill in " + strings.ToLower(f.Label) + " first; the email still has a blank for it.")
			}
		}
	}
	cc := append([]string{}, d.CC...)
	if acct.App.OwnerEmail != nil {
		if e := acct.App.OwnerEmail(); strings.Contains(e, "@") {
			cc = append(cc, e)
		}
	}
	name := orDefault(d.Company, "Lamdis")
	if _, err := ob.SendRaw(ctx, Outgoing{FromName: name, From: addr, ReplyTo: addr, To: []string{to}, CC: cc, Subject: subject, Body: body}); err != nil {
		return err
	}
	acct.App.allowSender(to)
	_, err = desk.For(acct.Dir).Update(r.ID, now, func(x *desk.Record) error {
		x.Sent = append(x.Sent, desk.Sent{At: now.UTC().Format(time.RFC3339), Draft: key, To: append([]string{to}, cc...), Subject: subject, By: by})
		if dr.Status != "" {
			x.Status = dr.Status
		}
		x.Log(now, "Emailed "+to+": "+subject+" (sent by "+by+")")
		return nil
	})
	return err
}

// deskFollowUps runs each desk's follow-ups for one account.
func (h *Host) deskFollowUps(ctx context.Context, acct *Account) {
	st := desk.For(acct.Dir)
	now := h.now()
	for _, d := range st.Desks() {
		for _, r := range st.List(d.Channel) {
			f := r.FollowUpDue(d.Workflow, now)
			if f == nil {
				continue
			}
			var dr desk.Draft
			for _, x := range d.Workflow.Drafts {
				if x.Key == f.Draft {
					dr = x
				}
			}
			if d.Follow {
				if err := h.sendDraft(ctx, acct, d, r, dr, f.Key, "follow-up"); err != nil {
					h.logf("desk: %s: %s on %s: %v", acct.ID, f.Key, r.ID, err)
					continue
				}
				h.claimNote(ctx, acct, d.Channel, fmt.Sprintf("%s %d, %s: sent “%s” on schedule.", strings.Title(d.Workflow.Noun), r.Number, r.Title(d.Workflow), dr.Label))
			} else if key := "fu-" + f.Key + "-" + now.Format("2006-01-02"); !hasPrefix(r.Alerts, "fu-"+f.Key) {
				st.Update(r.ID, now, func(x *desk.Record) error { x.Alerts = append(x.Alerts, key); return nil })
				h.claimNote(ctx, acct, d.Channel, fmt.Sprintf("%s %d, %s: “%s” is due. Open the desk to send it.", strings.Title(d.Workflow.Noun), r.Number, r.Title(d.Workflow), dr.Label))
			}
		}
	}
}

func hasPrefix(xs []string, p string) bool {
	for _, x := range xs {
		if strings.HasPrefix(x, p) {
			return true
		}
	}
	return false
}

// --- HTTP -----------------------------------------------------------------

type deskRow struct {
	ID      string    `json:"id"`
	Number  int       `json:"number"`
	Title   string    `json:"title"`
	Status  string    `json:"status"`
	Next    *desk.Due `json:"next,omitempty"`
	Missing int       `json:"missing"`
	Closed  bool      `json:"closed"`
	Updated string    `json:"updated"`
}

func (h *Host) registerDesks(acct *Account, mux *http.ServeMux) {
	st := desk.For(acct.Dir)
	fail := func(w http.ResponseWriter, code int, msg string) {
		writeStatusJSON(w, code, map[string]any{"error": msg})
	}
	failErr := func(w http.ResponseWriter, err error) {
		if ue, ok := err.(userError); ok {
			fail(w, http.StatusBadRequest, string(ue))
			return
		}
		fail(w, http.StatusInternalServerError, err.Error())
	}
	load := func(w http.ResponseWriter, r *http.Request) (*desk.Record, desk.Settings, bool) {
		rec, err := st.Get(r.PathValue("id"))
		if err != nil {
			fail(w, http.StatusNotFound, "No such record.")
			return nil, desk.Settings{}, false
		}
		d, ok := st.Desk(rec.Channel)
		if !ok {
			fail(w, http.StatusNotFound, "That desk is gone.")
			return nil, d, false
		}
		return rec, d, true
	}
	full := func(w http.ResponseWriter, rec *desk.Record, d desk.Settings) {
		now := h.now()
		docs := []map[string]any{}
		for _, x := range rec.Docs {
			docs = append(docs, map[string]any{"id": x.ID, "name": x.Name, "kind": x.Kind, "url": h.fileURL(acct.ID, x.ID)})
		}
		drafts := []map[string]any{}
		for _, dr := range d.Workflow.Drafts {
			sub, body := rec.Draft(d.Workflow, d, dr, now)
			drafts = append(drafts, map[string]any{"key": dr.Key, "label": dr.Label, "to": rec.Get(dr.To), "subject": sub, "body": body,
				"sent": rec.SentCount(dr.Key), "edited": rec.Edits[dr.Key] != ""})
		}
		var due any
		if f := rec.FollowUpDue(d.Workflow, now); f != nil {
			due = f
		}
		writeJSON(w, map[string]any{"record": rec, "workflow": d.Workflow, "deadlines": rec.Deadlines(d.Workflow, now),
			"missing_docs": rec.MissingDocs(d.Workflow), "missing_fields": rec.MissingFields(d.Workflow),
			"docs": docs, "drafts": drafts, "due": due, "quotes": rec.SortedQuotes(), "can_send": h.outbox() != nil, "title": rec.Title(d.Workflow)})
	}

	// GET /app/api/desks: every desk with its queue.
	mux.HandleFunc("GET /app/api/desks", func(w http.ResponseWriter, r *http.Request) {
		now := h.now()
		out := []map[string]any{}
		if cfg, ok := claims.For(acct.Dir).Config(); ok {
			open, late := 0, 0
			for _, c := range claims.For(acct.Dir).List() {
				if claims.Open(c.Status) {
					open++
					if n := c.Next(now); n != nil && n.State == "late" {
						late++
					}
				}
			}
			out = append(out, map[string]any{"channel": cfg.Channel, "title": "Freight claims", "noun": "claim", "kind": "claims", "open": open, "late": late})
		}
		for _, d := range st.Desks() {
			open, late, missing := 0, 0, 0
			for _, rec := range st.List(d.Channel) {
				if d.Workflow.IsClosed(rec.Status) {
					continue
				}
				open++
				if n := rec.Next(d.Workflow, now); n != nil && n.State == "late" {
					late++
				}
				if len(rec.MissingDocs(d.Workflow))+len(rec.MissingFields(d.Workflow)) > 0 {
					missing++
				}
			}
			out = append(out, map[string]any{"channel": d.Channel, "title": d.Workflow.Title, "noun": d.Workflow.Noun, "kind": "desk", "open": open, "late": late, "missing": missing})
		}
		sort.SliceStable(out, func(i, j int) bool { return fmt.Sprint(out[i]["title"]) < fmt.Sprint(out[j]["title"]) })
		writeJSON(w, map[string]any{"desks": out})
	})
	mux.HandleFunc("GET /app/api/desk/{channel}", func(w http.ResponseWriter, r *http.Request) {
		d, ok := st.Desk(r.PathValue("channel"))
		if !ok {
			fail(w, http.StatusNotFound, "No desk in that channel.")
			return
		}
		now := h.now()
		rows := []deskRow{}
		for _, rec := range st.List(d.Channel) {
			rows = append(rows, deskRow{ID: rec.ID, Number: rec.Number, Title: rec.Title(d.Workflow), Status: rec.Status, Next: rec.Next(d.Workflow, now),
				Missing: len(rec.MissingDocs(d.Workflow)) + len(rec.MissingFields(d.Workflow)), Closed: d.Workflow.IsClosed(rec.Status), Updated: rec.Updated})
		}
		sort.SliceStable(rows, func(i, j int) bool {
			if rows[i].Closed != rows[j].Closed {
				return !rows[i].Closed
			}
			a, b := 1<<30, 1<<30
			if rows[i].Next != nil {
				a = rows[i].Next.Days
			}
			if rows[j].Next != nil {
				b = rows[j].Next.Days
			}
			return a < b
		})
		addr, _ := acct.App.ensureAddressIfEnabled(r.Context(), d.Channel)
		writeJSON(w, map[string]any{"desk": d, "records": rows, "address": addr, "can_send": h.outbox() != nil})
	})
	mux.HandleFunc("POST /app/api/desk/{channel}/settings", func(w http.ResponseWriter, r *http.Request) {
		if !isAdmin(r) {
			fail(w, http.StatusForbidden, "Only an admin can change this.")
			return
		}
		d, ok := st.Desk(r.PathValue("channel"))
		if !ok {
			fail(w, http.StatusNotFound, "No desk in that channel.")
			return
		}
		var in struct {
			Company *string  `json:"company"`
			Sender  *string  `json:"sender"`
			CC      []string `json:"cc"`
			Follow  *bool    `json:"follow"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&in) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		if in.Company != nil {
			d.Company = strings.TrimSpace(*in.Company)
		}
		if in.Sender != nil {
			d.Sender = strings.TrimSpace(*in.Sender)
		}
		if in.CC != nil {
			d.CC = nil
			for _, x := range in.CC {
				if x = strings.TrimSpace(x); strings.Contains(x, "@") && !strings.ContainsAny(x, " <>,;") && len(d.CC) < 5 {
					d.CC = append(d.CC, x)
				}
			}
		}
		if in.Follow != nil {
			d.Follow = *in.Follow
		}
		if err := st.SaveDesk(d); err != nil {
			failErr(w, err)
			return
		}
		writeJSON(w, map[string]any{"desk": d})
	})
	mux.HandleFunc("POST /app/api/desk/{channel}/new", func(w http.ResponseWriter, r *http.Request) {
		if ok, why := h.roomForCase(acct); !ok {
			fail(w, http.StatusPaymentRequired, why)
			return
		}
		d, ok := st.Desk(r.PathValue("channel"))
		if !ok {
			fail(w, http.StatusNotFound, "No desk in that channel.")
			return
		}
		rec, err := st.New(d, h.now())
		if err != nil {
			failErr(w, err)
			return
		}
		full(w, rec, d)
	})
	mux.HandleFunc("GET /app/api/record/{id}", func(w http.ResponseWriter, r *http.Request) {
		if rec, d, ok := load(w, r); ok {
			full(w, rec, d)
		}
	})
	mux.HandleFunc("POST /app/api/record/{id}", func(w http.ResponseWriter, r *http.Request) {
		_, d, ok := load(w, r)
		if !ok {
			return
		}
		var in struct {
			Facts  map[string]string `json:"facts"`
			Status string            `json:"status"`
			Edits  map[string]string `json:"edits"`
			Kinds  map[string]string `json:"kinds"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 1<<18)).Decode(&in) != nil {
			fail(w, http.StatusBadRequest, "bad request")
			return
		}
		now := h.now()
		rec, err := st.Update(r.PathValue("id"), now, func(x *desk.Record) error {
			for k, v := range in.Facts {
				f, ok := d.Workflow.Field(k)
				if !ok {
					continue
				}
				v, err := desk.Normalize(f, v)
				if err != nil {
					return userError(err.Error())
				}
				if x.Get(k) != v {
					x.Set(k, desk.Fact{Value: v, By: "person"})
					x.Log(now, f.Label+" set by "+actorLabel(r)+".")
				}
			}
			if in.Status != "" && in.Status != x.Status {
				valid := false
				for _, s := range d.Workflow.Statuses {
					if s == in.Status {
						valid = true
					}
				}
				if !valid {
					return userError("Unknown status.")
				}
				x.Status = in.Status
				x.Log(now, "Status set to "+strings.ReplaceAll(in.Status, "_", " ")+" by "+actorLabel(r)+".")
			}
			for k, v := range in.Edits {
				if x.Edits == nil {
					x.Edits = map[string]string{}
				}
				for _, dr := range d.Workflow.Drafts {
					if dr.Key == k {
						_, def := x.Draft(d.Workflow, d, desk.Draft{Key: "", Subject: dr.Subject, Body: dr.Body}, now)
						if strings.TrimSpace(v) == "" || strings.TrimSpace(v) == strings.TrimSpace(def) {
							delete(x.Edits, k)
						} else {
							x.Edits[k] = v
						}
					}
				}
			}
			valid := map[string]bool{"": true}
			for _, k := range d.Workflow.Docs {
				valid[k.Key] = true
			}
			for i := range x.Docs {
				if k, ok := in.Kinds[x.Docs[i].ID]; ok && valid[k] {
					x.Docs[i].Kind = k
				}
			}
			return nil
		})
		if err != nil {
			failErr(w, err)
			return
		}
		full(w, rec, d)
	})
	mux.HandleFunc("POST /app/api/record/{id}/quote/{qid}/remove", func(w http.ResponseWriter, r *http.Request) {
		_, d, ok := load(w, r)
		if !ok {
			return
		}
		now := h.now()
		rec, err := st.Update(r.PathValue("id"), now, func(x *desk.Record) error {
			kept := x.Quotes[:0]
			for _, q := range x.Quotes {
				if q.ID == r.PathValue("qid") {
					x.Log(now, "Quote removed: "+q.Carrier+" "+q.Premium+", by "+actorLabel(r)+".")
					continue
				}
				kept = append(kept, q)
			}
			x.Quotes = kept
			return nil
		})
		if err != nil {
			failErr(w, err)
			return
		}
		full(w, rec, d)
	})
	mux.HandleFunc("POST /app/api/record/{id}/send/{draft}", func(w http.ResponseWriter, r *http.Request) {
		rec, d, ok := load(w, r)
		if !ok {
			return
		}
		key := r.PathValue("draft")
		for _, dr := range d.Workflow.Drafts {
			if dr.Key == key {
				if err := h.sendDraft(r.Context(), acct, d, rec, dr, key, actorLabel(r)); err != nil {
					failErr(w, err)
					return
				}
				rec, _ = st.Get(rec.ID)
				full(w, rec, d)
				return
			}
		}
		fail(w, http.StatusNotFound, "No such draft.")
	})
}
