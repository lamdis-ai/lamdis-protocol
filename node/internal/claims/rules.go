package claims

import (
	"fmt"
	"strings"
	"time"
)

// Deadline is one date the rules set on a claim.
type Deadline struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Date  string `json:"date"` // YYYY-MM-DD
	Rule  string `json:"rule"`
	Cite  string `json:"cite"`
	// State is "upcoming", "today", "late" or "met".
	State string `json:"state"`
	Days  int    `json:"days"` // from today; negative when past
}

const day = 24 * time.Hour

// ParseDate reads the dates people and documents write.
func ParseDate(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	for _, f := range []string{"2006-01-02", time.RFC3339, "01/02/2006", "1/2/2006", "01/02/06", "1/2/06", "January 2, 2006", "Jan 2, 2006", "2 January 2006", "02-Jan-2006"} {
		if t, err := time.Parse(f, s); err == nil {
			return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC), true
		}
	}
	return time.Time{}, false
}

func ymd(t time.Time) string { return t.Format("2006-01-02") }

func dayOf(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func (c *Claim) date(field string) (time.Time, bool) {
	switch field {
	case "filed":
		return ParseDate(c.FiledAt)
	case "ack":
		return ParseDate(c.AckAt)
	case "answered":
		return ParseDate(c.AnsweredAt)
	case "declined":
		return ParseDate(c.DeclinedAt)
	}
	return ParseDate(c.Get(field))
}

// FileBy is the last day to file: nine months from delivery (the shortest
// period a carrier may set), or the carrier's longer period when known.
// For a shipment never delivered, it runs from the ship date as a stand-in
// for "a reasonable time for delivery", which is flagged to the person.
func (c *Claim) FileBy() (time.Time, string, bool) {
	start, from := c.date("delivery_date")
	what := "delivery"
	if !from {
		start, from = c.date("ship_date")
		what = "the ship date (no delivery date: check the carrier's terms for non-delivery)"
	}
	if !from {
		return time.Time{}, "", false
	}
	if c.FilingDays > 0 {
		return start.AddDate(0, 0, c.FilingDays), fmt.Sprintf("%d days from %s, under the carrier's terms", c.FilingDays, what), true
	}
	return start.AddDate(0, 9, 0), "nine months from " + what, true
}

// Deadlines are every date the rules set on this claim, as of now.
func (c *Claim) Deadlines(now time.Time) []Deadline {
	today := dayOf(now)
	var out []Deadline
	add := func(key, label string, d time.Time, met bool, rule, cite string) {
		x := Deadline{Key: key, Label: label, Date: ymd(d), Rule: rule, Cite: cite, Days: int(d.Sub(today) / day)}
		switch {
		case met:
			x.State = "met"
		case x.Days < 0:
			x.State = "late"
		case x.Days == 0:
			x.State = "today"
		default:
			x.State = "upcoming"
		}
		out = append(out, x)
	}
	filed, isFiled := c.date("filed")
	if by, how, ok := c.FileBy(); ok {
		add("file", "File the claim by", by, isFiled, "A carrier may not set a filing period shorter than nine months; this is "+how+".", "49 U.S.C. 14706(e)(1)")
	}
	if !isFiled {
		return out
	}
	_, acked := c.date("ack")
	answered, isAnswered := c.date("answered")
	add("ack", "Carrier acknowledges by", filed.AddDate(0, 0, 30), acked || isAnswered,
		"The carrier must acknowledge the claim in writing within 30 days of receiving it, unless it pays or declines it first.", "49 CFR 370.5(a)")
	add("answer", "Carrier pays, declines or offers by", filed.AddDate(0, 0, 120), isAnswered,
		"The carrier must pay, decline or make a firm settlement offer within 120 days of receiving the claim.", "49 CFR 370.9(a)")
	if !isAnswered && today.After(filed.AddDate(0, 0, 120)) {
		next := filed.AddDate(0, 0, 120)
		for !next.After(today) {
			next = next.AddDate(0, 0, 60)
		}
		add("status", "Carrier's next written status due", next, false,
			"Past 120 days, the carrier must tell the claimant in writing why the claim is open, and again every 60 days until it disposes of it.", "49 CFR 370.9(b)")
	}
	_ = answered
	if d, ok := c.date("declined"); ok {
		add("suit", "Last day to sue", d.AddDate(2, 0, 0), false,
			"A carrier may not give less than two years to bring a civil action, counted from its written notice of disallowance.", "49 U.S.C. 14706(e)(1)")
	}
	return out
}

// Next is the nearest deadline that is not met, or nil.
func (c *Claim) Next(now time.Time) *Deadline {
	var best *Deadline
	for _, d := range c.Deadlines(now) {
		if d.State == "met" {
			continue
		}
		d := d
		if best == nil || d.Days < best.Days {
			best = &d
		}
	}
	return best
}

// FollowUp is an email the rules entitle the claimant to send now.
type FollowUp struct {
	Kind    string `json:"kind"`
	Subject string `json:"subject"`
	Body    string `json:"body"`
}

// Due is the follow-up this claim needs today, or nil. Each milestone gets
// one email; past 120 days, one every 60 days.
func (c *Claim) Due(now time.Time, cfg Config) *FollowUp {
	filed, ok := c.date("filed")
	if !ok || !Open(c.Status) {
		return nil
	}
	if _, answered := c.date("answered"); answered {
		return nil
	}
	today := dayOf(now)
	_, acked := c.date("ack")
	if !acked && today.After(filed.AddDate(0, 0, 30)) && !c.HasSent("ack-overdue") && !today.After(filed.AddDate(0, 0, 120)) {
		return c.followUp("ack-overdue", now, cfg)
	}
	if today.After(filed.AddDate(0, 0, 120)) {
		if !c.HasSent("answer-overdue") {
			return c.followUp("answer-overdue", now, cfg)
		}
		last := filed
		for _, s := range c.Sent {
			if s.Kind == "answer-overdue" || s.Kind == "status-request" {
				if t, ok := ParseDate(s.At); ok && t.After(last) {
					last = t
				}
			}
		}
		if !today.Before(last.AddDate(0, 0, 60)) {
			return c.followUp("status-request", now, cfg)
		}
	}
	return nil
}

func (c *Claim) header(cfg Config) string {
	var b strings.Builder
	line := func(k, v string) {
		if strings.TrimSpace(v) != "" {
			fmt.Fprintf(&b, "%s: %s\n", k, v)
		}
	}
	line("Claimant", c.Get("claimant"))
	line("Carrier", c.Get("carrier"))
	line("Carrier claim number", c.CarrierClaimNo)
	line("PRO number", c.Get("pro"))
	line("Bill of lading", c.Get("bol"))
	line("Ship date", c.Get("ship_date"))
	line("Delivery date", c.Get("delivery_date"))
	line("Origin", c.Get("origin"))
	line("Destination", c.Get("destination"))
	line("Consignee", c.Get("consignee"))
	line("Commodity", c.Get("commodity"))
	line("Pieces / weight", strings.Trim(c.Get("pieces")+" / "+c.Get("weight"), " /"))
	if a := c.Amount(); a > 0 {
		line("Amount claimed", Money(a))
	}
	return b.String()
}

func signature(cfg Config, c *Claim) string {
	name := strings.TrimSpace(cfg.FromName)
	co := strings.TrimSpace(cfg.Company)
	if co == "" {
		co = c.Get("claimant")
	}
	switch {
	case name != "" && co != "":
		return name + "\n" + co
	case co != "":
		return co + " claims"
	}
	return name
}

// Subject is the claim email's subject line.
func (c *Claim) Subject() string {
	parts := []string{"Freight claim", c.Ref()}
	if cl := c.Get("claimant"); cl != "" {
		parts = append(parts, cl)
	}
	if a := c.Amount(); a > 0 {
		parts = append(parts, Money(a))
	}
	return strings.Join(parts, " – ")
}

// DefaultLetter is the claim letter built from the record. It states what
// 49 CFR 370.3(b) requires: the shipment identified, liability asserted,
// and payment of a specified amount demanded.
func (c *Claim) DefaultLetter(cfg Config) string {
	var b strings.Builder
	carrier := c.Get("carrier")
	if carrier == "" {
		carrier = "Claims Department"
	}
	fmt.Fprintf(&b, "To %s claims department,\n\n", carrier)
	fmt.Fprintf(&b, "%s files this claim for loss and damage to the shipment below and holds %s liable for it.\n\n", orDefault(c.Get("claimant"), "The claimant"), carrier)
	b.WriteString(c.header(cfg))
	b.WriteString("\nWhat happened\n")
	b.WriteString(orDefault(c.Get("description"), "[describe the loss or damage]") + "\n")
	if ex := c.Get("exceptions"); ex != "" {
		b.WriteString("Exceptions noted on the delivery receipt: " + ex + "\n")
	}
	b.WriteString("\nAmount\n")
	if a := c.Amount(); a > 0 {
		fmt.Fprintf(&b, "We claim %s", Money(a))
		if basis := c.Facts["amount"].Quote; basis != "" {
			b.WriteString(", based on the commercial invoice")
		}
		b.WriteString(", and demand payment of that amount.\n")
	} else {
		b.WriteString("[the amount claimed]\n")
	}
	if len(c.Docs) > 0 {
		b.WriteString("\nEnclosed\n")
		for _, d := range c.Docs {
			b.WriteString("- " + d.Name + "\n")
		}
	}
	b.WriteString("\nPlease acknowledge this claim in writing within 30 days of receiving it (49 CFR 370.5(a)), and pay, decline or make a firm settlement offer within 120 days (49 CFR 370.9(a)). Reply to this email and it reaches us.\n\n")
	b.WriteString(signature(cfg, c))
	return strings.TrimSpace(b.String())
}

// LetterText is the letter to send: the person's edit, or the default.
func (c *Claim) LetterText(cfg Config) string {
	if strings.TrimSpace(c.Letter) != "" {
		return c.Letter
	}
	return c.DefaultLetter(cfg)
}

func (c *Claim) followUp(kind string, now time.Time, cfg Config) *FollowUp {
	filed, _ := c.date("filed")
	ref := c.Ref()
	if c.CarrierClaimNo != "" {
		ref += ", your claim " + c.CarrierClaimNo
	}
	var body string
	var subject string
	switch kind {
	case "ack-overdue":
		subject = "Acknowledgment overdue – " + c.Subject()
		body = fmt.Sprintf("We filed the claim below on %s. Under 49 CFR 370.5(a), a carrier must acknowledge a claim in writing within 30 days of receiving it; that was %s, and we have no acknowledgment.\n\nPlease acknowledge the claim and give us your claim number, and tell us of any further documents you need.\n\n%s",
			filed.Format("January 2, 2006"), filed.AddDate(0, 0, 30).Format("January 2, 2006"), c.header(cfg))
	case "answer-overdue":
		subject = "Claim not answered in 120 days – " + c.Subject()
		body = fmt.Sprintf("We filed the claim below on %s. Under 49 CFR 370.9(a), a carrier must pay, decline or make a firm settlement offer within 120 days of receiving a claim; that was %s. If you cannot, 370.9(b) requires you to tell us in writing why, and again every 60 days.\n\nPlease tell us how you will resolve this claim.\n\n%s",
			filed.Format("January 2, 2006"), filed.AddDate(0, 0, 120).Format("January 2, 2006"), c.header(cfg))
	default:
		subject = "Status request – " + c.Subject()
		body = fmt.Sprintf("Our claim below (filed %s) is still open. Under 49 CFR 370.9(b), please tell us in writing why it has not been resolved and when it will be.\n\n%s",
			filed.Format("January 2, 2006"), c.header(cfg))
	}
	body = fmt.Sprintf("Regarding %s.\n\n%s\n%s", ref, body, signature(cfg, c))
	return &FollowUp{Kind: kind, Subject: subject, Body: strings.TrimSpace(body)}
}

func orDefault(s, d string) string {
	if strings.TrimSpace(s) == "" {
		return d
	}
	return s
}
