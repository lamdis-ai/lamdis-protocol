// Package desk runs casework as records, for any industry.
//
// A workflow is data: the fields a case has, the documents it needs, the
// deadlines the rules set, the emails it sends, and when it follows up. The
// engine reads documents into the record (every field quoted from its page or
// left blank), sorts incoming replies onto the right record, computes the
// deadlines, renders the drafts, and keeps the history. People approve what
// leaves; follow-ups the workflow defines can go out on their own.
//
// Freight claims (package claims) was the first desk and keeps its own,
// richer engine; this is the same idea made general.
package desk

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Field is one thing a case records.
type Field struct {
	Name     string `json:"name"`
	Label    string `json:"label"`
	Desc     string `json:"desc"`
	Type     string `json:"type,omitempty"` // text (default), date, money, email, number
	Required bool   `json:"required,omitempty"`
	// Ref marks identifiers that replies quote (claim, loan, policy numbers).
	Ref bool `json:"ref,omitempty"`
}

// DocKind is one document a case expects.
type DocKind struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Required bool   `json:"required,omitempty"`
}

// Deadline is one date the rules set, counted from a field.
type Deadline struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	From  string `json:"from"` // a date field, or "opened"
	Days  int    `json:"days,omitempty"`
	// Months are added before days.
	Months int `json:"months,omitempty"`
	// Business counts business days: "general" (Mon–Fri, not federal
	// holidays) or "specific" (Mon–Sat, not federal holidays: Regulation Z's
	// rescission-and-closing definition).
	Business string `json:"business,omitempty"`
	// MinusField subtracts a number of days held in a field (a notice
	// period written in the contract).
	MinusField string `json:"minus_field,omitempty"`
	// ByField picks Days from a table by a field's value (a state).
	ByField string         `json:"by_field,omitempty"`
	ByValue map[string]int `json:"by_value,omitempty"`
	Rule    string         `json:"rule"`
	Cite    string         `json:"cite,omitempty"`
	// MetBy are statuses that satisfy it.
	MetBy []string `json:"met_by,omitempty"`
}

// Draft is an email the desk prepares from the record.
type Draft struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	// To names the email field it goes to.
	To      string `json:"to"`
	Subject string `json:"subject"`
	Body    string `json:"body"`
	// Status, when set, is what the record becomes once it is sent.
	Status string `json:"status,omitempty"`
}

// Followup sends a draft again on a schedule.
type Followup struct {
	Key   string `json:"key"`
	Draft string `json:"draft"`
	// Either Every days while the condition holds…
	Every int `json:"every,omitempty"`
	// …or once when a deadline is this many days away (negative: after).
	At     string `json:"at,omitempty"`
	Before int    `json:"before,omitempty"`
	// While: "missing" (required documents or fields still missing) or a
	// status the record must still be in.
	While string `json:"while,omitempty"`
	Max   int    `json:"max,omitempty"`
}

// Reply is a kind of message the counterparty sends back.
type Reply struct {
	Kind   string `json:"kind"`
	Desc   string `json:"desc"`
	Status string `json:"status,omitempty"`
}

// Workflow is one desk.
type Workflow struct {
	ID        string     `json:"id"`
	Title     string     `json:"title"`
	Noun      string     `json:"noun"`
	About     string     `json:"about"`
	Fields    []Field    `json:"fields"`
	Docs      []DocKind  `json:"docs,omitempty"`
	Deadlines []Deadline `json:"deadlines,omitempty"`
	Statuses  []string   `json:"statuses"`
	Drafts    []Draft    `json:"drafts,omitempty"`
	Followups []Followup `json:"followups,omitempty"`
	Replies   []Reply    `json:"replies,omitempty"`
	// Closed are statuses that end the work.
	Closed []string `json:"closed,omitempty"`
}

// Validate checks that a workflow refers only to what it defines.
func (w Workflow) Validate() error {
	if w.ID == "" || w.Title == "" || w.Noun == "" || len(w.Fields) == 0 || len(w.Statuses) == 0 {
		return fmt.Errorf("desk %q: id, title, noun, fields and statuses are required", w.ID)
	}
	fields := map[string]Field{}
	for _, f := range w.Fields {
		if f.Name == "" || f.Label == "" {
			return fmt.Errorf("desk %s: a field needs a name and label", w.ID)
		}
		fields[f.Name] = f
	}
	status := map[string]bool{}
	for _, s := range w.Statuses {
		status[s] = true
	}
	for _, s := range w.Closed {
		if !status[s] {
			return fmt.Errorf("desk %s: closed status %q is not a status", w.ID, s)
		}
	}
	dl := map[string]bool{}
	for _, d := range w.Deadlines {
		if d.From != "opened" && fields[d.From].Type != "date" {
			return fmt.Errorf("desk %s: deadline %s counts from %q, which is not a date field", w.ID, d.Key, d.From)
		}
		if d.MinusField != "" && fields[d.MinusField].Type != "number" {
			return fmt.Errorf("desk %s: deadline %s subtracts %q, which is not a number field", w.ID, d.Key, d.MinusField)
		}
		if d.ByField != "" && fields[d.ByField].Name == "" {
			return fmt.Errorf("desk %s: deadline %s looks up %q, which is not a field", w.ID, d.Key, d.ByField)
		}
		for _, s := range d.MetBy {
			if !status[s] {
				return fmt.Errorf("desk %s: deadline %s met by unknown status %q", w.ID, d.Key, s)
			}
		}
		dl[d.Key] = true
	}
	dr := map[string]bool{}
	for _, d := range w.Drafts {
		if fields[d.To].Type != "email" {
			return fmt.Errorf("desk %s: draft %s goes to %q, which is not an email field", w.ID, d.Key, d.To)
		}
		if d.Status != "" && !status[d.Status] {
			return fmt.Errorf("desk %s: draft %s sets unknown status %q", w.ID, d.Key, d.Status)
		}
		for _, m := range placeholder.FindAllStringSubmatch(d.Subject+d.Body, -1) {
			n := m[1]
			if strings.HasPrefix(n, "deadline:") {
				if !dl[strings.TrimPrefix(n, "deadline:")] {
					return fmt.Errorf("desk %s: draft %s names unknown deadline %s", w.ID, d.Key, n)
				}
				continue
			}
			if n != "missing" && n != "quotes" && n != "sender" && n != "company" && n != "noun" && fields[n].Name == "" {
				return fmt.Errorf("desk %s: draft %s names unknown field {{%s}}", w.ID, d.Key, n)
			}
		}
		dr[d.Key] = true
	}
	for _, f := range w.Followups {
		if !dr[f.Draft] {
			return fmt.Errorf("desk %s: follow-up %s sends unknown draft %s", w.ID, f.Key, f.Draft)
		}
		if f.At != "" && !dl[f.At] {
			return fmt.Errorf("desk %s: follow-up %s waits on unknown deadline %s", w.ID, f.Key, f.At)
		}
		if f.At == "" && f.Every <= 0 {
			return fmt.Errorf("desk %s: follow-up %s needs every or at", w.ID, f.Key)
		}
		if f.While != "" && f.While != "missing" && !status[f.While] {
			return fmt.Errorf("desk %s: follow-up %s waits while unknown status %q", w.ID, f.Key, f.While)
		}
	}
	for _, r := range w.Replies {
		if r.Status != "" && !status[r.Status] {
			return fmt.Errorf("desk %s: reply %s sets unknown status %q", w.ID, r.Kind, r.Status)
		}
	}
	return nil
}

// Field finds one field.
func (w Workflow) Field(name string) (Field, bool) {
	for _, f := range w.Fields {
		if f.Name == name {
			return f, true
		}
	}
	return Field{}, false
}

// IsClosed reports whether a status ends the work.
func (w Workflow) IsClosed(status string) bool {
	for _, s := range w.Closed {
		if s == status {
			return true
		}
	}
	return false
}

// --- records ---------------------------------------------------------------

// Fact is one field's value and where it came from.
type Fact struct {
	Value string `json:"value"`
	Quote string `json:"quote,omitempty"`
	Doc   string `json:"doc,omitempty"`
	By    string `json:"by,omitempty"` // read | person
}

// Doc is one file on a record.
type Doc struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
	Kind string `json:"kind,omitempty"` // a DocKind.Key, or ""
}

// Event is a line of history.
type Event struct {
	At   string `json:"at"`
	Text string `json:"text"`
}

// Sent is an email that went out.
type Sent struct {
	At      string   `json:"at"`
	Draft   string   `json:"draft"`
	To      []string `json:"to"`
	Subject string   `json:"subject"`
	By      string   `json:"by"` // person | follow-up
}

// Quote is one carrier's price, read off the carrier's own quote page.
// Every value on it is quoted from that page or left out.
type Quote struct {
	ID         string `json:"id"`
	Carrier    string `json:"carrier"`
	Premium    string `json:"premium"`
	Term       string `json:"term,omitempty"`
	Number     string `json:"number,omitempty"`
	Deductible string `json:"deductible,omitempty"`
	Coverages  string `json:"coverages,omitempty"`
	Source     string `json:"source,omitempty"` // the page title and address it was read from
	Quote      string `json:"quote,omitempty"`  // the words on that page that give the premium
	At         string `json:"at"`
	By         string `json:"by,omitempty"`
}

// Record is one case.
type Record struct {
	ID       string            `json:"id"`
	Number   int               `json:"number"`
	Channel  string            `json:"channel"`
	Workflow string            `json:"workflow"`
	Status   string            `json:"status"`
	Facts    map[string]Fact   `json:"facts"`
	Docs     []Doc             `json:"docs"`
	Edits    map[string]string `json:"edits,omitempty"` // draft key -> edited body
	Events   []Event           `json:"events"`
	Sent     []Sent            `json:"sent"`
	Quotes   []Quote           `json:"quotes,omitempty"`
	Alerts   []string          `json:"alerts,omitempty"`
	Opened   string            `json:"opened"`
	Updated  string            `json:"updated"`
}

// Get is a field's value.
func (r *Record) Get(name string) string { return strings.TrimSpace(r.Facts[name].Value) }

// Set records a field.
func (r *Record) Set(name string, f Fact) {
	if r.Facts == nil {
		r.Facts = map[string]Fact{}
	}
	f.Value = strings.TrimSpace(f.Value)
	if f.Value == "" {
		delete(r.Facts, name)
		return
	}
	r.Facts[name] = f
}

// Log adds a line of history.
func (r *Record) Log(now time.Time, text string) {
	r.Events = append(r.Events, Event{At: now.UTC().Format(time.RFC3339), Text: text})
}

// Title is how a record is named to a person.
func (r *Record) Title(w Workflow) string {
	for _, f := range w.Fields {
		if f.Ref && r.Get(f.Name) != "" {
			return f.Label + " " + r.Get(f.Name)
		}
	}
	for _, f := range w.Fields {
		if f.Type == "" || f.Type == "text" {
			if v := r.Get(f.Name); v != "" {
				if len(v) > 48 {
					v = v[:48] + "…"
				}
				return v
			}
		}
	}
	return fmt.Sprintf("%s %d", w.Noun, r.Number)
}

// MissingFields are required fields with no value.
func (r *Record) MissingFields(w Workflow) []string {
	var out []string
	for _, f := range w.Fields {
		if f.Required && r.Get(f.Name) == "" {
			out = append(out, f.Label)
		}
	}
	return out
}

// MissingDocs are required documents not yet on the record.
func (r *Record) MissingDocs(w Workflow) []string {
	have := map[string]bool{}
	for _, d := range r.Docs {
		have[d.Kind] = true
	}
	var out []string
	for _, k := range w.Docs {
		if k.Required && !have[k.Key] {
			out = append(out, k.Label)
		}
	}
	return out
}

// HasSent counts emails of a draft (or follow-up key) already sent.
func (r *Record) SentCount(key string) int {
	n := 0
	for _, s := range r.Sent {
		if s.Draft == key {
			n++
		}
	}
	return n
}

// LastSent is when a draft last went out.
func (r *Record) LastSent(key string) (time.Time, bool) {
	var last time.Time
	ok := false
	for _, s := range r.Sent {
		if s.Draft == key {
			if t, err := time.Parse(time.RFC3339, s.At); err == nil && t.After(last) {
				last, ok = t, true
			}
		}
	}
	return last, ok
}

// --- money and dates -------------------------------------------------------

// ParseMoney reads "$12,480.00".
func ParseMoney(s string) float64 {
	s = strings.NewReplacer("$", "", ",", "", "USD", "", " ", "").Replace(strings.TrimSpace(s))
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return 0
	}
	f, _ := r.Float64()
	return f
}

// ParseDate reads the dates people and documents write.
func ParseDate(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	for _, f := range []string{"2006-01-02", time.RFC3339, "01/02/2006", "1/2/2006", "01/02/06", "1/2/06", "January 2, 2006", "Jan 2, 2006", "2 January 2006"} {
		if t, err := time.Parse(f, s); err == nil {
			return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC), true
		}
	}
	return time.Time{}, false
}

// Normalize cleans a value for its field's type, or says why it cannot.
func Normalize(f Field, v string) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", nil
	}
	switch f.Type {
	case "date":
		t, ok := ParseDate(v)
		if !ok {
			return "", fmt.Errorf("%s: write the date as YYYY-MM-DD", f.Label)
		}
		return t.Format("2006-01-02"), nil
	case "money":
		if ParseMoney(v) <= 0 && strings.Trim(v, "$0., ") != "" {
			return "", fmt.Errorf("%s: write an amount like 1250.00", f.Label)
		}
		return strconv.FormatFloat(ParseMoney(v), 'f', 2, 64), nil
	case "number":
		n, err := strconv.Atoi(strings.Fields(strings.ReplaceAll(v, ",", ""))[0])
		if err != nil {
			return "", fmt.Errorf("%s: write a whole number", f.Label)
		}
		return strconv.Itoa(n), nil
	case "email":
		if !strings.Contains(v, "@") || strings.ContainsAny(v, " <>,;") {
			return "", fmt.Errorf("%s: that is not an email address", f.Label)
		}
		return strings.ToLower(v), nil
	}
	return v, nil
}

// --- storage ---------------------------------------------------------------

// Settings are a desk's per-channel settings.
type Settings struct {
	Channel  string   `json:"channel"`
	Workflow Workflow `json:"workflow"`
	Company  string   `json:"company,omitempty"`
	Sender   string   `json:"sender,omitempty"`
	CC       []string `json:"cc,omitempty"`
	// Follow lets follow-ups go out on their own.
	Follow bool `json:"follow"`
}

// Store keeps an account's desks and records.
type Store struct {
	Dir string
	mu  sync.Mutex
}

var stores sync.Map

// For is the store for an account directory.
func For(dir string) *Store {
	v, _ := stores.LoadOrStore(dir, &Store{Dir: dir})
	return v.(*Store)
}

func (s *Store) root() string { return filepath.Join(s.Dir, "desks") }

func writeAtomic(path string, raw []byte) error {
	os.MkdirAll(filepath.Dir(path), 0o700)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Desks are every desk in the account, by channel.
func (s *Store) Desks() map[string]Settings {
	out := map[string]Settings{}
	raw, err := os.ReadFile(filepath.Join(s.root(), "desks.json"))
	if err == nil {
		json.Unmarshal(raw, &out)
	}
	return out
}

// Desk is one channel's desk.
func (s *Store) Desk(channel string) (Settings, bool) {
	d, ok := s.Desks()[channel]
	return d, ok
}

// SaveDesk writes one desk's settings.
func (s *Store) SaveDesk(d Settings) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := s.Desks()
	all[d.Channel] = d
	raw, _ := json.MarshalIndent(all, "", " ")
	return writeAtomic(filepath.Join(s.root(), "desks.json"), raw)
}

var idRe = regexp.MustCompile(`^[a-z0-9]{12}$`)

func newID() string {
	b := make([]byte, 12)
	rand.Read(b)
	const al = "abcdefghijklmnopqrstuvwxyz0123456789"
	for i := range b {
		b[i] = al[int(b[i])%len(al)]
	}
	return string(b)
}

func (s *Store) path(id string) string { return filepath.Join(s.root(), "records", id+".json") }

// New opens a record on a desk.
func (s *Store) New(d Settings, now time.Time) (*Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 1
	for _, r := range s.list() {
		if r.Channel == d.Channel && r.Number >= n {
			n = r.Number + 1
		}
	}
	ts := now.UTC().Format(time.RFC3339)
	r := &Record{ID: newID(), Number: n, Channel: d.Channel, Workflow: d.Workflow.ID, Status: d.Workflow.Statuses[0],
		Facts: map[string]Fact{}, Docs: []Doc{}, Events: []Event{}, Sent: []Sent{}, Opened: ts, Updated: ts}
	return r, s.put(r)
}

func (s *Store) put(r *Record) error {
	raw, _ := json.MarshalIndent(r, "", " ")
	return writeAtomic(s.path(r.ID), raw)
}

// Get reads a record.
func (s *Store) Get(id string) (*Record, error) {
	if !idRe.MatchString(id) {
		return nil, os.ErrNotExist
	}
	raw, err := os.ReadFile(s.path(id))
	if err != nil {
		return nil, err
	}
	var r Record
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	return &r, nil
}

// Update changes a record under the lock.
func (s *Store) Update(id string, now time.Time, fn func(r *Record) error) (*Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.Get(id)
	if err != nil {
		return nil, err
	}
	if err := fn(r); err != nil {
		return nil, err
	}
	r.Updated = now.UTC().Format(time.RFC3339)
	return r, s.put(r)
}

// List is every record on a channel ("" for all), newest first.
func (s *Store) List(channel string) []*Record {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*Record
	for _, r := range s.list() {
		if channel == "" || r.Channel == channel {
			out = append(out, r)
		}
	}
	return out
}

func (s *Store) list() []*Record {
	ents, _ := os.ReadDir(filepath.Join(s.root(), "records"))
	var out []*Record
	for _, e := range ents {
		if r, err := s.Get(strings.TrimSuffix(e.Name(), ".json")); err == nil {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Opened > out[j].Opened || (out[i].Opened == out[j].Opened && out[i].Number > out[j].Number)
	})
	return out
}
