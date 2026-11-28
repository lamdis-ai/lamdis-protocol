package api

// First-party product counts for the hosted appeals app.
//
// Nothing here is about a person or a case. The host keeps one small file,
// <root>/.funnel.json, of counters keyed by day, step and the landing page
// that sent the account (utm_source/utm_content, first touch). No account
// IDs, no case IDs, no text, no IP addresses, and nothing is sent anywhere:
// the owner reads the totals with a signed request (GET /ops/stats, see
// ops/stats.sh and docs/funnel.md).
//
// The only per-account state is <account>/funnel.json, holding where the
// account first arrived from and the last day it was counted as a visit, so
// a restart doesn't count the same person twice in a day. It goes when the
// account goes.

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Steps counted. Each is counted at most once per case (visit: once per
// account per day).
const (
	StepVisit      = "visit"       // an account used the app that day
	StepCaseStart  = "case_start"  // denial letter uploaded, case opened
	StepReadDone   = "read_done"   // first successful read of a case
	StepLetterDone = "letter_done" // first appeal letter drafted for a case
	StepDoctorLink = "doctor_link" // link for the doctor's office made
	StepDoctorUp   = "doctor_upload"
	StepSent       = "appeal_sent" // person marked the appeal as sent
)

// maxLabelsPerDay bounds the file against junk utm values.
const maxLabelsPerDay = 300

// opsStatsPubKey verifies GET /ops/stats. The private half lives with the
// owner (~/.lamdis/ops-stats.key); LAMDIS_OPS_PUBKEY replaces it.
const opsStatsPubKey = "g4OGgrsNu8CQz6nD6yvAr+HFy+wKIBQ10SEL4wJi0Zs="

// Funnel is the host's counters.
type Funnel struct {
	path string
	mu   sync.Mutex
	days map[string]map[string]int // day -> "step|label" -> n
	seen sync.Map                  // account id -> day last counted as a visit
}

func newFunnel(root string) *Funnel {
	f := &Funnel{path: filepath.Join(root, ".funnel.json"), days: map[string]map[string]int{}}
	if raw, err := os.ReadFile(f.path); err == nil {
		json.Unmarshal(raw, &f.days)
		if f.days == nil {
			f.days = map[string]map[string]int{}
		}
	}
	return f
}

// Add counts one step on a day for a source label.
func (f *Funnel) Add(day, step, label string) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	d := f.days[day]
	if d == nil {
		d = map[string]int{}
		f.days[day] = d
	}
	key := step + "|" + label
	if _, ok := d[key]; !ok && len(d) >= maxLabelsPerDay {
		key = step + "|other"
	}
	d[key]++
	raw, _ := json.Marshal(f.days)
	tmp := f.path + ".tmp"
	if os.WriteFile(tmp, raw, 0o600) == nil {
		os.Rename(tmp, f.path)
	}
}

// StatRow is one counter.
type StatRow struct {
	Day    string `json:"day"`
	Step   string `json:"step"`
	Source string `json:"source"`
	N      int    `json:"n"`
}

// Rows returns every counter from `since` (YYYY-MM-DD, inclusive) on.
func (f *Funnel) Rows(since string) []StatRow {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []StatRow{}
	for day, d := range f.days {
		if day < since {
			continue
		}
		for k, n := range d {
			step, label, _ := strings.Cut(k, "|")
			out = append(out, StatRow{Day: day, Step: step, Source: label, N: n})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Day != b.Day {
			return a.Day < b.Day
		}
		if a.Step != b.Step {
			return a.Step < b.Step
		}
		return a.Source < b.Source
	})
	return out
}

// arrival is what an account keeps about where it came from.
type arrival struct {
	Source  string `json:"source,omitempty"`
	Content string `json:"content,omitempty"`
	Seen    string `json:"seen,omitempty"` // last day counted as a visit
}

func readArrival(dir string) (arrival, bool) {
	var a arrival
	raw, err := os.ReadFile(filepath.Join(dir, "funnel.json"))
	if err != nil {
		return a, false
	}
	json.Unmarshal(raw, &a)
	return a, true
}

func writeArrival(dir string, a arrival) {
	raw, _ := json.Marshal(a)
	os.WriteFile(filepath.Join(dir, "funnel.json"), raw, 0o600)
}

// cleanUTM keeps a utm value only if it is a short slug.
func cleanUTM(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" || len(s) > 64 {
		return ""
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return ""
		}
	}
	return s
}

// label is the source an account's steps are counted under.
func (a arrival) label() string {
	if a.Source == "" {
		return "(direct)"
	}
	if a.Content == "" {
		return a.Source
	}
	return a.Source + "/" + a.Content
}

// parseFrom reads the X-Lamdis-From header the app page sends, a query
// string holding utm_source and utm_content from the address it was opened at.
func parseFrom(r *http.Request) (src, content string) {
	v, err := url.ParseQuery(r.Header.Get("X-Lamdis-From"))
	if err != nil {
		return "", ""
	}
	src = cleanUTM(v.Get("utm_source"))
	if src == "" {
		return "", ""
	}
	return src, cleanUTM(v.Get("utm_content"))
}

func (h *Host) today() string { return h.now().UTC().Format("2006-01-02") }

// funnelVisit records where an account arrived from (first touch only) and
// counts it once a day.
func (h *Host) funnelVisit(acct *Account, r *http.Request) {
	if h.funnel == nil || acct == nil {
		return
	}
	day := h.today()
	if v, ok := h.funnel.seen.Load(acct.ID); ok && v.(string) == day {
		return
	}
	a, had := readArrival(acct.Dir)
	if !had {
		a.Source, a.Content = parseFrom(r)
	}
	if a.Seen == day {
		h.funnel.seen.Store(acct.ID, day)
		return
	}
	a.Seen = day
	writeArrival(acct.Dir, a)
	h.funnel.seen.Store(acct.ID, day)
	h.funnel.Add(day, StepVisit, a.label())
}

// funnelStep counts one step for an account, under its arrival source.
func (h *Host) funnelStep(acct *Account, step string) {
	if h.funnel == nil || acct == nil {
		return
	}
	a, _ := readArrival(acct.Dir)
	h.funnel.Add(h.today(), step, a.label())
}

// opsKey is the public key /ops/stats requests must be signed with.
func opsKey() ed25519.PublicKey {
	s := os.Getenv("LAMDIS_OPS_PUBKEY")
	if s == "" {
		s = opsStatsPubKey
	}
	k, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(k) != ed25519.PublicKeySize {
		return nil
	}
	return ed25519.PublicKey(k)
}

// OpsStatsMessage is what the owner signs: the path and a unix time.
func OpsStatsMessage(ts int64) []byte {
	return []byte("lamdis-ops-stats\n" + strconv.FormatInt(ts, 10))
}

// handleOpsStats returns the counters to a request signed with the owner's
// key: header X-Lamdis-Ops: <unix seconds>.<base64 signature>, within five
// minutes of now. Anything else gets a 404, so the route doesn't advertise
// itself.
func (h *Host) handleOpsStats(w http.ResponseWriter, r *http.Request) {
	key := opsKey()
	tsS, sigS, ok := strings.Cut(r.Header.Get("X-Lamdis-Ops"), ".")
	ts, err := strconv.ParseInt(tsS, 10, 64)
	sig, serr := base64.StdEncoding.DecodeString(sigS)
	skew := h.now().Unix() - ts
	if key == nil || !ok || err != nil || serr != nil || skew > 300 || skew < -300 ||
		!ed25519.Verify(key, OpsStatsMessage(ts), sig) {
		http.NotFound(w, r)
		return
	}
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	if days <= 0 || days > 400 {
		days = 30
	}
	since := h.now().UTC().AddDate(0, 0, -(days - 1)).Format("2006-01-02")
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]any{"since": since, "rows": h.funnel.Rows(since)})
}
