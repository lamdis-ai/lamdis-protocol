// Package claims runs freight loss and damage claims from start to finish:
// a claim record built from the shipment's documents, the letter that files
// it, the carrier's deadlines under 49 CFR Part 370, the follow-ups when a
// carrier is late, and the carrier's answers matched back to the claim.
//
// The model reads documents and classifies replies. Everything that has a
// legal consequence (deadlines, the letter, when to follow up) is computed
// here, from the record, so it is the same every time and can be checked.
package claims

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Status is where a claim is.
const (
	StatusDraft        = "draft"        // facts still missing
	StatusReady        = "ready"        // complete; waiting for a person to approve and send
	StatusFiled        = "filed"        // sent to the carrier
	StatusAcknowledged = "acknowledged" // carrier confirmed receipt
	StatusInfo         = "info"         // carrier asked for more
	StatusOffer        = "offer"        // carrier offered a settlement
	StatusPaid         = "paid"
	StatusDeclined     = "declined"
	StatusClosed       = "closed"
)

// Open reports whether a status still needs work.
func Open(s string) bool {
	return s != StatusPaid && s != StatusClosed
}

// Fact is one field, with where it came from.
type Fact struct {
	Value string `json:"value"`
	Quote string `json:"quote,omitempty"`
	Doc   string `json:"doc,omitempty"`
	// By is "read" when it came from a document, "person" when typed.
	By string `json:"by,omitempty"`
}

// Doc is one file on the claim.
type Doc struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

// Event is one line of the claim's history.
type Event struct {
	At   string `json:"at"`
	Text string `json:"text"`
}

// Sent is one email that went out.
type Sent struct {
	At      string   `json:"at"`
	Kind    string   `json:"kind"` // claim, ack-overdue, answer-overdue, status-request
	To      []string `json:"to"`
	Subject string   `json:"subject"`
}

// Claim is one loss or damage claim.
type Claim struct {
	ID      string `json:"id"`
	Number  int    `json:"number"`
	Channel string `json:"channel"`
	Status  string `json:"status"`
	// Facts by field name: carrier, carrier_email, bol, pro, ship_date,
	// delivery_date, origin, destination, consignee, commodity, pieces,
	// weight, description, exceptions, amount, claimant.
	Facts map[string]Fact `json:"facts"`
	Docs  []Doc           `json:"docs"`
	// CarrierClaimNo is the carrier's own reference, once they give one.
	CarrierClaimNo string  `json:"carrier_claim_no,omitempty"`
	FiledAt        string  `json:"filed_at,omitempty"`
	AckAt          string  `json:"ack_at,omitempty"`
	AnsweredAt     string  `json:"answered_at,omitempty"`
	DeclinedAt     string  `json:"declined_at,omitempty"`
	Offer          float64 `json:"offer,omitempty"`
	Paid           float64 `json:"paid,omitempty"`
	// FilingDays is the carrier's claim filing period when its terms are
	// known and longer than the nine-month minimum; 0 means nine months.
	FilingDays int `json:"filing_days,omitempty"`
	// AutoFollow lets the desk send the statutory follow-ups on its own
	// once a person has approved the claim itself.
	AutoFollow bool `json:"auto_follow"`
	// Letter is the claim letter a person may have edited; empty means the
	// desk's own.
	Letter string `json:"letter,omitempty"`
	// Alerts are the reminders already posted, so each goes once.
	Alerts  []string `json:"alerts,omitempty"`
	Events  []Event  `json:"events"`
	Sent    []Sent   `json:"sent"`
	Created string   `json:"created"`
	Updated string   `json:"updated"`
}

// Get is a fact's value, or "".
func (c *Claim) Get(name string) string { return strings.TrimSpace(c.Facts[name].Value) }

// Set records a fact.
func (c *Claim) Set(name string, f Fact) {
	if c.Facts == nil {
		c.Facts = map[string]Fact{}
	}
	f.Value = strings.TrimSpace(f.Value)
	if f.Value == "" {
		delete(c.Facts, name)
		return
	}
	c.Facts[name] = f
}

// Log adds to the history.
func (c *Claim) Log(now time.Time, text string) {
	c.Events = append(c.Events, Event{At: now.UTC().Format(time.RFC3339), Text: text})
}

// HasSent reports whether an email of this kind already went out.
func (c *Claim) HasSent(kind string) bool {
	for _, s := range c.Sent {
		if s.Kind == kind {
			return true
		}
	}
	return false
}

// SentCount is how many of a kind went out.
func (c *Claim) SentCount(kind string) int {
	n := 0
	for _, s := range c.Sent {
		if s.Kind == kind {
			n++
		}
	}
	return n
}

// Amount is the claimed amount in dollars, or 0 when not known.
func (c *Claim) Amount() float64 { return ParseMoney(c.Get("amount")) }

// ParseMoney reads "$12,480.00" or "12480".
func ParseMoney(s string) float64 {
	s = strings.NewReplacer("$", "", ",", "", "USD", "", " ", "").Replace(strings.TrimSpace(s))
	if s == "" {
		return 0
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return 0
	}
	f, _ := r.Float64()
	return f
}

// Money prints dollars.
func Money(f float64) string {
	s := fmt.Sprintf("%.2f", f)
	whole, cents := s[:len(s)-3], s[len(s)-3:]
	neg := strings.HasPrefix(whole, "-")
	whole = strings.TrimPrefix(whole, "-")
	var b strings.Builder
	for i, ch := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(ch)
	}
	if neg {
		return "-$" + b.String() + cents
	}
	return "$" + b.String() + cents
}

// Required are the facts a claim cannot be filed without: what 49 CFR
// 370.3(b) asks for (the shipment identified, a specified amount) and where
// to send it.
var Required = []struct{ Name, Label string }{
	{"carrier", "the carrier's name"},
	{"carrier_email", "the carrier's claims email address"},
	{"pro", "the PRO number (or the BOL number)"},
	{"delivery_date", "the delivery date"},
	{"description", "what was lost or damaged"},
	{"amount", "the amount claimed"},
	{"claimant", "your company's name, as the claimant"},
}

// Missing lists what a claim still needs before it can be sent.
func (c *Claim) Missing() []string {
	var out []string
	for _, r := range Required {
		if r.Name == "pro" && (c.Get("pro") != "" || c.Get("bol") != "") {
			continue
		}
		if r.Name == "amount" {
			if c.Amount() <= 0 {
				out = append(out, r.Label)
			}
			continue
		}
		if r.Name == "carrier_email" {
			if !strings.Contains(c.Get("carrier_email"), "@") {
				out = append(out, r.Label)
			}
			continue
		}
		if c.Get(r.Name) == "" {
			out = append(out, r.Label)
		}
	}
	return out
}

// Ref is how a claim is named to a person: the PRO, else the BOL.
func (c *Claim) Ref() string {
	if p := c.Get("pro"); p != "" {
		return "PRO " + p
	}
	if b := c.Get("bol"); b != "" {
		return "BOL " + b
	}
	return fmt.Sprintf("claim %d", c.Number)
}

// --- storage -------------------------------------------------------------

// Store keeps an account's claims as one JSON file each.
type Store struct {
	Dir string
	mu  sync.Mutex
}

var stores sync.Map

// For is the store for an account directory.
func For(accountDir string) *Store {
	v, _ := stores.LoadOrStore(accountDir, &Store{Dir: accountDir})
	return v.(*Store)
}

func (s *Store) root() string { return filepath.Join(s.Dir, "claims") }

// Config is the desk's settings for the account.
type Config struct {
	Channel  string `json:"channel"`
	Company  string `json:"company,omitempty"`
	FromName string `json:"from_name,omitempty"`
	// CC are addresses copied on every email to a carrier.
	CC []string `json:"cc,omitempty"`
	// Follow is false to make every follow-up wait for a person.
	Follow bool `json:"follow"`
}

// Config reads the desk's settings; ok is false when there is no desk.
func (s *Store) Config() (Config, bool) {
	var c Config
	raw, err := os.ReadFile(filepath.Join(s.root(), "config.json"))
	if err != nil || json.Unmarshal(raw, &c) != nil || c.Channel == "" {
		return Config{}, false
	}
	return c, true
}

// SaveConfig writes the desk's settings.
func (s *Store) SaveConfig(c Config) error {
	os.MkdirAll(s.root(), 0o700)
	raw, _ := json.MarshalIndent(c, "", " ")
	return writeAtomic(filepath.Join(s.root(), "config.json"), raw)
}

func writeAtomic(path string, raw []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func validID(id string) bool {
	if len(id) != 12 {
		return false
	}
	for _, ch := range id {
		if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9') {
			return false
		}
	}
	return true
}

// New makes and saves an empty claim.
func (s *Store) New(channel string, now time.Time) (*Claim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 1
	for _, c := range s.list() {
		if c.Number >= n {
			n = c.Number + 1
		}
	}
	b := make([]byte, 12)
	rand.Read(b)
	const al = "abcdefghijklmnopqrstuvwxyz0123456789"
	for i := range b {
		b[i] = al[int(b[i])%len(al)]
	}
	ts := now.UTC().Format(time.RFC3339)
	c := &Claim{ID: string(b), Number: n, Channel: channel, Status: StatusDraft, Facts: map[string]Fact{},
		Events: []Event{}, Sent: []Sent{}, Created: ts, Updated: ts}
	return c, s.put(c)
}

// Get reads one claim.
func (s *Store) Get(id string) (*Claim, error) {
	if !validID(id) {
		return nil, os.ErrNotExist
	}
	raw, err := os.ReadFile(filepath.Join(s.root(), id+".json"))
	if err != nil {
		return nil, err
	}
	var c Claim
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

func (s *Store) put(c *Claim) error {
	os.MkdirAll(s.root(), 0o700)
	raw, _ := json.MarshalIndent(c, "", " ")
	return writeAtomic(filepath.Join(s.root(), c.ID+".json"), raw)
}

// Update changes one claim under the store's lock.
func (s *Store) Update(id string, now time.Time, fn func(c *Claim) error) (*Claim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := s.Get(id)
	if err != nil {
		return nil, err
	}
	if err := fn(c); err != nil {
		return nil, err
	}
	c.Updated = now.UTC().Format(time.RFC3339)
	return c, s.put(c)
}

// List is every claim, newest first.
func (s *Store) List() []*Claim {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.list()
}

func (s *Store) list() []*Claim {
	ents, _ := os.ReadDir(s.root())
	var out []*Claim
	for _, e := range ents {
		id := strings.TrimSuffix(e.Name(), ".json")
		if !validID(id) {
			continue
		}
		if c, err := s.Get(id); err == nil {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Number > out[j].Number })
	return out
}
