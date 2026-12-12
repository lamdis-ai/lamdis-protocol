package desk

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Due is one computed deadline on a record.
type Due struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Date  string `json:"date"`
	Rule  string `json:"rule"`
	Cite  string `json:"cite,omitempty"`
	State string `json:"state"` // upcoming | today | late | met
	Days  int    `json:"days"`
	How   string `json:"how"` // the arithmetic, in words
}

const day = 24 * time.Hour

func dayOf(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// Federal holidays, observed (5 U.S.C. 6103), for the years casework touches.
func federalHolidays(year int) map[string]bool {
	out := map[string]bool{}
	obs := func(t time.Time) {
		switch t.Weekday() {
		case time.Saturday:
			t = t.AddDate(0, 0, -1)
		case time.Sunday:
			t = t.AddDate(0, 0, 1)
		}
		out[t.Format("2006-01-02")] = true
	}
	nth := func(m time.Month, wd time.Weekday, n int) time.Time {
		t := time.Date(year, m, 1, 0, 0, 0, 0, time.UTC)
		for t.Weekday() != wd {
			t = t.AddDate(0, 0, 1)
		}
		return t.AddDate(0, 0, 7*(n-1))
	}
	last := func(m time.Month, wd time.Weekday) time.Time {
		t := time.Date(year, m+1, 0, 0, 0, 0, 0, time.UTC)
		for t.Weekday() != wd {
			t = t.AddDate(0, 0, -1)
		}
		return t
	}
	obs(time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC))
	out[nth(time.January, time.Monday, 3).Format("2006-01-02")] = true
	out[nth(time.February, time.Monday, 3).Format("2006-01-02")] = true
	out[last(time.May, time.Monday).Format("2006-01-02")] = true
	obs(time.Date(year, 6, 19, 0, 0, 0, 0, time.UTC))
	obs(time.Date(year, 7, 4, 0, 0, 0, 0, time.UTC))
	out[nth(time.September, time.Monday, 1).Format("2006-01-02")] = true
	out[nth(time.October, time.Monday, 2).Format("2006-01-02")] = true
	obs(time.Date(year, 11, 11, 0, 0, 0, 0, time.UTC))
	out[nth(time.November, time.Thursday, 4).Format("2006-01-02")] = true
	obs(time.Date(year, 12, 25, 0, 0, 0, 0, time.UTC))
	return out
}

func isHoliday(t time.Time) bool { return federalHolidays(t.Year())[t.Format("2006-01-02")] }

func businessDay(t time.Time, kind string) bool {
	if isHoliday(t) || t.Weekday() == time.Sunday {
		return false
	}
	if kind == "specific" {
		return true
	}
	return t.Weekday() != time.Saturday
}

// AddBusinessDays moves n business days from t (n may be negative).
func AddBusinessDays(t time.Time, n int, kind string) time.Time {
	step := 1
	if n < 0 {
		step, n = -1, -n
	}
	for n > 0 {
		t = t.AddDate(0, 0, step)
		if businessDay(t, kind) {
			n--
		}
	}
	return t
}

func (r *Record) date(field string) (time.Time, bool) {
	if field == "opened" {
		t, err := time.Parse(time.RFC3339, r.Opened)
		return dayOf(t), err == nil
	}
	return ParseDate(r.Get(field))
}

// Deadlines computes every deadline the workflow sets on the record.
func (r *Record) Deadlines(w Workflow, now time.Time) []Due {
	today := dayOf(now)
	var out []Due
	for _, d := range w.Deadlines {
		start, ok := r.date(d.From)
		if !ok {
			continue
		}
		days := d.Days
		how := []string{}
		if d.ByField != "" {
			v := strings.ToUpper(strings.TrimSpace(r.Get(d.ByField)))
			n, found := d.ByValue[v]
			if !found {
				continue // the rule depends on a value we do not have or know
			}
			days = n
			how = append(how, fmt.Sprintf("%d days for %s", n, v))
		}
		t := start.AddDate(0, d.Months, 0)
		if d.Months != 0 {
			how = append(how, fmt.Sprintf("%d months", d.Months))
		}
		if d.MinusField != "" {
			n, err := strconv.Atoi(r.Get(d.MinusField))
			if err != nil {
				continue
			}
			days -= n
			how = append(how, fmt.Sprintf("less the %d-day notice period", n))
		}
		unit := "days"
		if d.Business != "" {
			t = AddBusinessDays(t, days, d.Business)
			unit = "business days"
		} else {
			t = t.AddDate(0, 0, days)
		}
		dir := "after"
		if days < 0 || (days == 0 && d.Months < 0) {
			dir = "before"
		}
		if d.ByField == "" && d.MinusField == "" && days != 0 {
			n := days
			if n < 0 {
				n = -n
			}
			how = append(how, fmt.Sprintf("%d %s", n, unit))
		}
		src := "the date opened"
		if f, ok := w.Field(d.From); ok {
			src = strings.ToLower(f.Label) + " (" + start.Format("2006-01-02") + ")"
		}
		text := "the " + src
		if len(how) > 0 {
			text = strings.Join(how, ", ") + " " + dir + " the " + src
		}
		x := Due{Key: d.Key, Label: d.Label, Date: t.Format("2006-01-02"), Rule: d.Rule, Cite: d.Cite,
			Days: int(t.Sub(today) / day), How: strings.ToUpper(text[:1]) + text[1:]}
		met := false
		for _, s := range d.MetBy {
			if r.Status == s {
				met = true
			}
		}
		switch {
		case met || w.IsClosed(r.Status):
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
	sort.SliceStable(out, func(i, j int) bool { return out[i].Date < out[j].Date })
	return out
}

// Next is the nearest unmet deadline.
func (r *Record) Next(w Workflow, now time.Time) *Due {
	for _, d := range r.Deadlines(w, now) {
		if d.State != "met" {
			d := d
			return &d
		}
	}
	return nil
}

var placeholder = regexp.MustCompile(`\{\{([a-z_:]+)\}\}`)

// Render fills a draft from the record. Unknown values stay visible as
// [label] so a person sees what is missing before anything is sent.
func (r *Record) Render(w Workflow, s Settings, text string, now time.Time) string {
	dues := map[string]Due{}
	for _, d := range r.Deadlines(w, now) {
		dues[d.Key] = d
	}
	return placeholder.ReplaceAllStringFunc(text, func(m string) string {
		n := m[2 : len(m)-2]
		switch {
		case n == "missing":
			var items []string
			for _, x := range append(r.MissingDocs(w), r.MissingFields(w)...) {
				items = append(items, "- "+x)
			}
			if len(items) == 0 {
				return "(nothing: the file is complete)"
			}
			return strings.Join(items, "\n")
		case n == "quotes":
			return r.QuoteTable()
		case n == "sender":
			if s.Sender != "" {
				return s.Sender
			}
			return s.Company
		case n == "company":
			if s.Company != "" {
				return s.Company
			}
			return "[your company]"
		case n == "noun":
			return w.Noun
		case strings.HasPrefix(n, "deadline:"):
			if d, ok := dues[strings.TrimPrefix(n, "deadline:")]; ok {
				if t, ok := ParseDate(d.Date); ok {
					return t.Format("January 2, 2006")
				}
			}
			return "[" + strings.TrimPrefix(n, "deadline:") + " date]"
		}
		v := r.Get(n)
		if v == "" {
			f, _ := w.Field(n)
			return "[" + strings.ToLower(f.Label) + "]"
		}
		if f, _ := w.Field(n); f.Type == "date" {
			if t, ok := ParseDate(v); ok {
				return t.Format("January 2, 2006")
			}
		}
		if f, _ := w.Field(n); f.Type == "money" {
			return fmt.Sprintf("$%.2f", ParseMoney(v))
		}
		return v
	})
}

// Draft renders one draft, with the person's edit if there is one.
func (r *Record) Draft(w Workflow, s Settings, d Draft, now time.Time) (subject, body string) {
	body = d.Body
	if e := strings.TrimSpace(r.Edits[d.Key]); e != "" {
		return r.Render(w, s, d.Subject, now), e
	}
	return r.Render(w, s, d.Subject, now), r.Render(w, s, body, now)
}

// FollowUpDue is the follow-up this record needs now, or nil.
func (r *Record) FollowUpDue(w Workflow, now time.Time) *Followup {
	if w.IsClosed(r.Status) {
		return nil
	}
	dues := map[string]Due{}
	for _, d := range r.Deadlines(w, now) {
		dues[d.Key] = d
	}
	for _, f := range w.Followups {
		f := f
		switch f.While {
		case "":
		case "missing":
			if len(r.MissingDocs(w))+len(r.MissingFields(w)) == 0 {
				continue
			}
		default:
			if r.Status != f.While {
				continue
			}
		}
		if f.Max > 0 && r.SentCount(f.Key) >= f.Max {
			continue
		}
		if f.At != "" {
			d, ok := dues[f.At]
			if !ok || d.State == "met" || d.Days > f.Before || r.SentCount(f.Key) > 0 {
				continue
			}
			return &f
		}
		last, ok := r.LastSent(f.Key)
		if !ok {
			last, ok = r.LastSent(f.Draft)
		}
		if !ok {
			continue // the first request is a person's to send
		}
		if dayOf(now).Sub(dayOf(last)) >= time.Duration(f.Every)*day {
			return &f
		}
	}
	return nil
}

// SortedQuotes is the record's quotes, cheapest first; a quote whose
// premium cannot be read goes last.
func (r *Record) SortedQuotes() []Quote {
	qs := append([]Quote(nil), r.Quotes...)
	sort.SliceStable(qs, func(i, j int) bool {
		a, b := ParseMoney(qs[i].Premium), ParseMoney(qs[j].Premium)
		if (a > 0) != (b > 0) {
			return a > 0
		}
		return a < b
	})
	return qs
}

// QuoteTable is the quotes written out for an email to the client.
func (r *Record) QuoteTable() string {
	qs := r.SortedQuotes()
	if len(qs) == 0 {
		return "(no quotes saved yet)"
	}
	var b strings.Builder
	for i, q := range qs {
		fmt.Fprintf(&b, "%d. %s: %s", i+1, q.Carrier, q.Premium)
		if q.Term != "" {
			b.WriteString(" " + q.Term)
		}
		var more []string
		if q.Deductible != "" {
			more = append(more, "deductible "+q.Deductible)
		}
		if q.Coverages != "" {
			more = append(more, q.Coverages)
		}
		if q.Number != "" {
			more = append(more, "quote "+q.Number)
		}
		if len(more) > 0 {
			b.WriteString(" (" + strings.Join(more, "; ") + ")")
		}
		if i < len(qs)-1 {
			b.WriteString("\n")
		}
	}
	return b.String()
}
