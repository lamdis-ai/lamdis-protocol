package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lamdis-ai/lamdis-protocol/node/internal/agent"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/claims"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/desk"
)

// The browser extension: it reads the form on whatever portal a person has
// open, asks here which of a record's values go in which boxes, and fills
// them. It never submits; the person checks every box and presses the
// button themselves. A value can only come from the record, so the
// extension cannot type anything the record does not already say.

// --- connection keys --------------------------------------------------------

type extKey struct {
	ID      string `json:"id"`
	Hash    string `json:"hash"`
	Label   string `json:"label"`
	Created string `json:"created"`
	Used    string `json:"used,omitempty"`
}

var extMu sync.Mutex

func extFile(dir string) string { return filepath.Join(dir, "extension-keys.json") }

func loadExtKeys(dir string) []extKey {
	var ks []extKey
	if raw, err := os.ReadFile(extFile(dir)); err == nil {
		json.Unmarshal(raw, &ks)
	}
	return ks
}

func saveExtKeys(dir string, ks []extKey) error {
	raw, _ := json.MarshalIndent(ks, "", " ")
	tmp := extFile(dir) + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, extFile(dir))
}

func hashKey(secret string) string {
	s := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(s[:])
}

var accountIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)

// readExtensionKey accepts "lx.<account>.<secret>".
func (h *Host) readExtensionKey(tok string) (string, bool) {
	if !strings.HasPrefix(tok, "lx.") {
		return "", false
	}
	parts := strings.SplitN(tok, ".", 3)
	if len(parts) != 3 || !accountIDRe.MatchString(parts[1]) || len(parts[2]) < 30 {
		return "", false
	}
	dir := filepath.Join(h.Root, parts[1])
	want := hashKey(parts[2])
	extMu.Lock()
	defer extMu.Unlock()
	ks := loadExtKeys(dir)
	for i, k := range ks {
		if subtle.ConstantTimeCompare([]byte(k.Hash), []byte(want)) == 1 {
			if day := h.now().UTC().Format("2006-01-02"); ks[i].Used != day {
				ks[i].Used = day
				saveExtKeys(dir, ks)
			}
			return parts[1], true
		}
	}
	return "", false
}

// --- records the extension can fill from ------------------------------------

type fillSource struct {
	Ref    string            `json:"ref"` // "rec:<id>" or "claim:<id>"
	Desk   string            `json:"desk"`
	Title  string            `json:"title"`
	Status string            `json:"status"`
	Values map[string]string `json:"-"`
	Labels map[string]string `json:"-"`
}

func (h *Host) fillSources(acct *Account) []fillSource {
	var out []fillSource
	st := desk.For(acct.Dir)
	for _, d := range st.Desks() {
		for _, r := range st.List(d.Channel) {
			if d.Workflow.IsClosed(r.Status) {
				continue
			}
			fs := fillSource{Ref: "rec:" + r.ID, Desk: d.Workflow.Title, Title: r.Title(d.Workflow), Status: r.Status, Values: map[string]string{}, Labels: map[string]string{}}
			for _, f := range d.Workflow.Fields {
				if v := r.Get(f.Name); v != "" {
					fs.Values[f.Name], fs.Labels[f.Name] = v, f.Label
				}
			}
			if d.Company != "" {
				fs.Values["our_company"], fs.Labels["our_company"] = d.Company, "Our company"
			}
			out = append(out, fs)
		}
	}
	for _, c := range claims.For(acct.Dir).List() {
		if !claims.Open(c.Status) {
			continue
		}
		fs := fillSource{Ref: "claim:" + c.ID, Desk: "Freight claims", Title: c.Ref(), Status: c.Status, Values: map[string]string{}, Labels: map[string]string{}}
		for _, f := range claims.Fields {
			if v := c.Get(f.Name); v != "" {
				fs.Values[f.Name], fs.Labels[f.Name] = v, f.Desc
			}
		}
		if c.CarrierClaimNo != "" {
			fs.Values["carrier_claim_no"], fs.Labels["carrier_claim_no"] = c.CarrierClaimNo, "the carrier's claim number"
		}
		out = append(out, fs)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Desk+out[i].Title < out[j].Desk+out[j].Title })
	return out
}

// --- filling ------------------------------------------------------------------

// FormField is one box the extension found on the page.
type FormField struct {
	ID          string   `json:"id"`
	Label       string   `json:"label"`
	Name        string   `json:"name,omitempty"`
	Type        string   `json:"type,omitempty"`
	Placeholder string   `json:"placeholder,omitempty"`
	Options     []string `json:"options,omitempty"`
	Section     string   `json:"section,omitempty"`
}

// FillValue is what goes in one box, and which record value it came from.
type FillValue struct {
	ID    string `json:"id"`
	Value string `json:"value"`
	From  string `json:"from"`
}

var digits = regexp.MustCompile(`[0-9]`)

func onlyDigits(s string) string { return strings.Join(digits.FindAllString(s, -1), "") }

// faithful reports whether a value typed into a box still says what the
// record says: the same words, or the same digits (a date or phone written
// another way), or a part of it (a city out of an address).
func faithful(val, src string) bool {
	v, s := strings.ToLower(strings.TrimSpace(val)), strings.ToLower(strings.TrimSpace(src))
	if v == "" {
		return false
	}
	if strings.Contains(s, v) || strings.Contains(v, s) {
		return true
	}
	if dv, ds := onlyDigits(v), onlyDigits(s); len(dv) >= 2 && (dv == ds || strings.Contains(ds, dv)) {
		return true
	}
	if t1, ok := desk.ParseDate(val); ok {
		if t2, ok := desk.ParseDate(src); ok && t1.Equal(t2) {
			return true
		}
	}
	if a, b := desk.ParseMoney(val), desk.ParseMoney(src); a > 0 && a == b {
		return true
	}
	return false
}

var fillSpec = agent.ToolSpec{Name: "submit_fill", Description: "Say what goes in each box. Call exactly once.",
	Parameters: map[string]any{"type": "object", "required": []string{"values"}, "properties": map[string]any{
		"values": map[string]any{"type": "array", "items": map[string]any{"type": "object", "required": []string{"id", "value", "from"}, "properties": map[string]any{
			"id":    map[string]any{"type": "string", "description": "the box id"},
			"value": map[string]any{"type": "string", "description": "exactly what to type, formatted the way the box expects (dates as the placeholder shows, an option copied exactly for a dropdown)"},
			"from":  map[string]any{"type": "string", "description": "the record value's name it comes from"},
		}}},
	}}}

func (h *Host) fill(ctx context.Context, acct *Account, src fillSource, fields []FormField, page string) ([]FillValue, error) {
	var rec strings.Builder
	keys := make([]string, 0, len(src.Values))
	for k := range src.Values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&rec, "- %s (%s): %s\n", k, src.Labels[k], src.Values[k])
	}
	var form strings.Builder
	for _, f := range fields {
		fmt.Fprintf(&form, "- id %s: label %q", f.ID, f.Label)
		if f.Name != "" {
			fmt.Fprintf(&form, ", name %q", f.Name)
		}
		if f.Type != "" {
			fmt.Fprintf(&form, ", type %s", f.Type)
		}
		if f.Placeholder != "" {
			fmt.Fprintf(&form, ", placeholder %q", f.Placeholder)
		}
		if f.Section != "" {
			fmt.Fprintf(&form, ", section %q", f.Section)
		}
		if len(f.Options) > 0 {
			fmt.Fprintf(&form, ", options %q", f.Options)
		}
		form.WriteString("\n")
	}
	sys := "You fill in web forms from a case record. Only use the record's values: for each box that one of them answers, give the value formatted the way the box expects and name the record value it came from. Leave out every box the record does not answer. Never invent, estimate or combine facts that are not in the record."
	user := "Page: " + page + "\n\nRecord (" + src.Desk + ", " + src.Title + "):\n" + rec.String() + "\nBoxes on the page:\n" + form.String()
	eng := h.deskEngine(acct)
	v, err := structuredWith(ctx, eng.NewModel, eng.Spent, "fill", 3000, sys, user, fillSpec)
	if err != nil {
		return nil, err
	}
	byID := map[string]FormField{}
	for _, f := range fields {
		byID[f.ID] = f
	}
	var out []FillValue
	seen := map[string]bool{}
	list, _ := v["values"].([]any)
	for _, it := range list {
		m, _ := it.(map[string]any)
		id, _ := m["id"].(string)
		val, _ := m["value"].(string)
		from, _ := m["from"].(string)
		f, ok := byID[id]
		srcVal, has := src.Values[from]
		if !ok || !has || seen[id] || strings.TrimSpace(val) == "" {
			continue
		}
		if len(f.Options) > 0 {
			match := ""
			for _, o := range f.Options {
				if strings.EqualFold(strings.TrimSpace(o), strings.TrimSpace(val)) {
					match = o
				}
			}
			if match == "" {
				continue
			}
			val = match
			// A dropdown choice is a judgment; it must still be grounded in
			// the record value it names.
			if !faithful(val, srcVal) && !faithful(srcVal, val) && !strings.Contains(strings.ToLower(srcVal), strings.ToLower(strings.Fields(val)[0])) {
				continue
			}
		} else if !faithful(val, srcVal) {
			continue
		}
		seen[id] = true
		out = append(out, FillValue{ID: id, Value: val, From: from})
	}
	return out, nil
}

// structuredWith is the desk engine's one-tool call, for callers outside it.
func structuredWith(ctx context.Context, newModel func(int) agent.Model, spent func(string, agent.Usage), what string, maxOut int, system, user string, spec agent.ToolSpec) (map[string]any, error) {
	if newModel == nil {
		return nil, fmt.Errorf("no model")
	}
	m := newModel(maxOut)
	if m == nil {
		return nil, fmt.Errorf("no model configured")
	}
	msgs := []agent.Message{{Role: "system", Content: system}, {Role: "user", Content: user}}
	for attempt := 0; attempt < 2; attempt++ {
		out, u, err := m.Complete(ctx, msgs, []agent.ToolSpec{spec})
		if spent != nil {
			spent(what, u)
		}
		if err != nil {
			return nil, err
		}
		for _, tc := range out.ToolCalls {
			if tc.Function.Name == spec.Name {
				var v map[string]any
				if json.Unmarshal([]byte(tc.Function.Arguments), &v) == nil {
					return v, nil
				}
			}
		}
		if i, j := strings.Index(out.Content, "{"), strings.LastIndex(out.Content, "}"); i >= 0 && j > i {
			var v map[string]any
			if json.Unmarshal([]byte(out.Content[i:j+1]), &v) == nil {
				return v, nil
			}
		}
		msgs = append(msgs, out, agent.Message{Role: "user", Content: "Call " + spec.Name + " exactly once with valid arguments."})
	}
	return nil, fmt.Errorf("the model did not answer in the expected shape")
}

func (h *Host) registerFill(acct *Account, mux *http.ServeMux) {
	fail := func(w http.ResponseWriter, code int, msg string) {
		writeStatusJSON(w, code, map[string]any{"error": msg})
	}
	mux.HandleFunc("POST /app/api/extension/key", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Label string `json:"label"`
		}
		json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in)
		b := make([]byte, 24)
		rand.Read(b)
		secret := hex.EncodeToString(b)
		idb := make([]byte, 4)
		rand.Read(idb)
		extMu.Lock()
		ks := loadExtKeys(acct.Dir)
		if len(ks) >= 20 {
			extMu.Unlock()
			fail(w, http.StatusBadRequest, "Twenty keys is the most an account keeps. Remove one first.")
			return
		}
		label := strings.TrimSpace(in.Label)
		if label == "" {
			label = "Browser"
		}
		ks = append(ks, extKey{ID: hex.EncodeToString(idb), Hash: hashKey(secret), Label: label, Created: h.now().UTC().Format(time.RFC3339)})
		err := saveExtKeys(acct.Dir, ks)
		extMu.Unlock()
		if err != nil {
			fail(w, http.StatusInternalServerError, "internal error")
			return
		}
		writeJSON(w, map[string]any{"key": "lx." + acct.ID + "." + secret, "label": label})
	})
	mux.HandleFunc("GET /app/api/extension/keys", func(w http.ResponseWriter, r *http.Request) {
		out := []map[string]string{}
		for _, k := range loadExtKeys(acct.Dir) {
			out = append(out, map[string]string{"id": k.ID, "label": k.Label, "created": k.Created, "used": k.Used})
		}
		writeJSON(w, map[string]any{"keys": out})
	})
	mux.HandleFunc("POST /app/api/extension/revoke", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ID string `json:"id"`
		}
		json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in)
		extMu.Lock()
		ks := loadExtKeys(acct.Dir)
		keep := ks[:0]
		for _, k := range ks {
			if k.ID != in.ID {
				keep = append(keep, k)
			}
		}
		saveExtKeys(acct.Dir, keep)
		extMu.Unlock()
		writeJSON(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /app/api/fill/records", func(w http.ResponseWriter, r *http.Request) {
		srcs := h.fillSources(acct)
		out := []map[string]any{}
		for _, s := range srcs {
			out = append(out, map[string]any{"ref": s.Ref, "desk": s.Desk, "title": s.Title, "status": s.Status, "values": len(s.Values)})
		}
		writeJSON(w, map[string]any{"records": out})
	})
	mux.HandleFunc("POST /app/api/fill", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Ref    string      `json:"ref"`
			Fields []FormField `json:"fields"`
			Page   string      `json:"page"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in) != nil || in.Ref == "" {
			fail(w, http.StatusBadRequest, "ref and fields are required")
			return
		}
		if len(in.Fields) == 0 {
			writeJSON(w, map[string]any{"values": []FillValue{}})
			return
		}
		if len(in.Fields) > 400 {
			in.Fields = in.Fields[:400]
		}
		var src *fillSource
		for _, s := range h.fillSources(acct) {
			if s.Ref == in.Ref {
				s := s
				src = &s
			}
		}
		if src == nil {
			fail(w, http.StatusNotFound, "That record is closed or gone.")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
		defer cancel()
		vals, err := h.fill(ctx, acct, *src, in.Fields, in.Page)
		if err != nil {
			fail(w, http.StatusBadGateway, "Could not work out the form: "+err.Error())
			return
		}
		if vals == nil {
			vals = []FillValue{}
		}
		labels := map[string]string{}
		for _, v := range vals {
			labels[v.From] = src.Labels[v.From]
		}
		writeJSON(w, map[string]any{"values": vals, "labels": labels})
	})
	// POST /app/api/fill/quote: the extension sends the text of a carrier's
	// quote page; the price on it is saved to the record.
	mux.HandleFunc("POST /app/api/fill/quote", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Ref  string `json:"ref"`
			Page string `json:"page"`
			URL  string `json:"url"`
			Text string `json:"text"`
		}
		if json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in) != nil || in.Ref == "" {
			fail(w, http.StatusBadRequest, "ref and text are required")
			return
		}
		if !strings.HasPrefix(in.Ref, "rec:") {
			fail(w, http.StatusBadRequest, "Quotes are saved to desk records.")
			return
		}
		in.Text = strings.TrimSpace(in.Text)
		if len(in.Text) < 20 {
			fail(w, http.StatusBadRequest, "There is no quote on this page to read.")
			return
		}
		if len(in.Text) > 60000 {
			in.Text = in.Text[:60000]
		}
		st := desk.For(acct.Dir)
		id := strings.TrimPrefix(in.Ref, "rec:")
		rec, err := st.Get(id)
		if err != nil {
			fail(w, http.StatusNotFound, "That record is closed or gone.")
			return
		}
		d, ok := st.Desk(rec.Channel)
		if !ok || d.Workflow.IsClosed(rec.Status) {
			fail(w, http.StatusNotFound, "That record is closed or gone.")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
		defer cancel()
		q, err := h.readQuote(ctx, acct, in.Page, in.URL, in.Text)
		if err != nil {
			fail(w, http.StatusBadGateway, "Could not read this page: "+err.Error())
			return
		}
		if q == nil {
			fail(w, http.StatusUnprocessableEntity, "No premium on this page. Open the page that shows the quoted price, then try again.")
			return
		}
		now := h.now()
		q.ID, q.At, q.By = newQuoteID(), now.UTC().Format(time.RFC3339), actorLabel(r)
		q.Source = strings.TrimSpace(in.Page + " " + in.URL)
		rec, err = st.Update(id, now, func(x *desk.Record) error {
			kept := x.Quotes[:0]
			for _, o := range x.Quotes {
				// A second read of the same quote replaces the first.
				if !(o.Number != "" && o.Number == q.Number) && !(strings.EqualFold(o.Carrier, q.Carrier) && o.Premium == q.Premium) {
					kept = append(kept, o)
				}
			}
			x.Quotes = append(kept, *q)
			x.Log(now, "Quote saved: "+q.Carrier+" "+q.Premium+", by "+actorLabel(r)+".")
			return nil
		})
		if err != nil {
			fail(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, map[string]any{"quote": q, "quotes": len(rec.Quotes)})
	})
}

func newQuoteID() string {
	b := make([]byte, 6)
	rand.Read(b)
	return "q" + hex.EncodeToString(b)
}

var quoteSpec = agent.ToolSpec{Name: "submit_quote", Description: "Report the quote on the page. Call exactly once.",
	Parameters: map[string]any{"type": "object", "required": []string{"found"}, "properties": map[string]any{
		"found":         map[string]any{"type": "boolean", "description": "true only if the page shows a quoted premium"},
		"carrier":       map[string]any{"type": "string", "description": "the insurance company quoting, as the page names it"},
		"premium":       map[string]any{"type": "string", "description": "the total premium exactly as printed, e.g. $1,284.00"},
		"premium_words": map[string]any{"type": "string", "description": "the exact words on the page that give the premium, copied character for character"},
		"term":          map[string]any{"type": "string", "description": "the period the premium covers as printed (per year, 6 months, monthly), or empty"},
		"number":        map[string]any{"type": "string", "description": "the quote or reference number as printed, or empty"},
		"deductible":    map[string]any{"type": "string", "description": "the deductible as printed, or empty"},
		"coverages":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "the main limits, each copied from the page as printed (e.g. Dwelling $410,000)"},
	}}}

// squash makes text comparable: lower case, single spaces.
func squash(s string) string { return strings.Join(strings.Fields(strings.ToLower(s)), " ") }

// readQuote finds the quote on a carrier page. Every value must appear on the
// page; anything that does not is dropped, and without a premium there is no quote.
func (h *Host) readQuote(ctx context.Context, acct *Account, page, url, text string) (*desk.Quote, error) {
	sys := "You read an insurance carrier's quote page. Report the quoted premium and the details printed with it. Copy every value exactly as the page prints it. If the page shows no quoted premium (a form, an error, a login page), set found to false. Never estimate or calculate a price."
	user := "Page: " + page + "\nAddress: " + url + "\n\nText on the page:\n" + text
	eng := h.deskEngine(acct)
	v, err := structuredWith(ctx, eng.NewModel, eng.Spent, "quote", 1500, sys, user, quoteSpec)
	if err != nil {
		return nil, err
	}
	if f, _ := v["found"].(bool); !f {
		return nil, nil
	}
	str := func(k string) string { x, _ := v[k].(string); return strings.TrimSpace(x) }
	body := squash(text)
	onPage := func(x string) bool { return x != "" && strings.Contains(body, squash(x)) }
	q := &desk.Quote{Premium: str("premium"), Quote: str("premium_words")}
	if !onPage(q.Premium) || desk.ParseMoney(q.Premium) <= 0 {
		return nil, nil
	}
	if !onPage(q.Quote) || !strings.Contains(squash(q.Quote), squash(q.Premium)) {
		q.Quote = ""
	}
	if c := str("carrier"); onPage(c) || (c != "" && strings.Contains(squash(page+" "+url), squash(c))) {
		q.Carrier = c
	} else {
		q.Carrier = carrierFromURL(url)
	}
	for k, dst := range map[string]*string{"term": &q.Term, "number": &q.Number, "deductible": &q.Deductible} {
		if x := str(k); onPage(x) {
			*dst = x
		}
	}
	var cov []string
	list, _ := v["coverages"].([]any)
	for _, it := range list {
		if c, _ := it.(string); onPage(strings.TrimSpace(c)) && len(cov) < 8 {
			cov = append(cov, strings.TrimSpace(c))
		}
	}
	q.Coverages = strings.Join(cov, "; ")
	return q, nil
}

// carrierFromURL names a quote by its site when the page does not name the carrier.
func carrierFromURL(u string) string {
	u = strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://")
	if i := strings.IndexAny(u, "/?#:"); i >= 0 {
		u = u[:i]
	}
	parts := strings.Split(u, ".")
	if len(parts) >= 2 {
		return parts[len(parts)-2] + "." + parts[len(parts)-1]
	}
	if u == "" {
		return "Unnamed carrier"
	}
	return u
}
