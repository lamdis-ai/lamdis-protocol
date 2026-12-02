// Package packs holds the industry setups a workspace can start from.
//
// A pack is not a different product. It is the same agent workspace, set up
// the way a team in one industry would set it up by hand: a project for the
// work, a channel per job, an agent per job with instructions written for
// that job, and the rules the work runs on, quoted with their citations.
// Installing one only creates ordinary channels, agents and briefs, so the
// team can change any of it afterwards like anything else they made.
package packs

import (
	"embed"

	"encoding/json"
	"fmt"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/desk"
	"sort"
	"strings"
)

//go:embed data/*.json desks/*.json
var files embed.FS

// Rule is one rule the work runs on, quoted where it can be.
type Rule struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Text  string `json:"text"`
	Cite  string `json:"cite"`
	URL   string `json:"url,omitempty"`
}

// Agent is one member of the team the pack adds.
type Agent struct {
	Name  string `json:"name"`
	About string `json:"about"`
}

// Channel is one job: where its cases go and how its agent works.
type Channel struct {
	Title string `json:"title"`
	// Agent is the Agent.Name that works this channel.
	Agent string `json:"agent,omitempty"`
	// Brief is the channel's standing instruction.
	Brief string `json:"brief"`
	// Rules are Rule.IDs quoted into the brief.
	Rules []string `json:"rules,omitempty"`
	// Starter is the first note in the channel: how to hand it a case.
	Starter string `json:"starter"`
	// Desk names a workflow in desks/ that runs this channel's cases as
	// records.
	Desk string `json:"desk,omitempty"`
	// Engine names a built-in desk that runs this channel's cases as
	// records (only "freight-claims" so far).
	Engine string `json:"engine,omitempty"`
	// Sweep, when set, is the question for a daily review at 08:00.
	Sweep string `json:"sweep,omitempty"`
}

// Pack is one industry's setup.
type Pack struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Project  string    `json:"project"`
	Summary  string    `json:"summary"`
	Intro    string    `json:"intro"`
	Agents   []Agent   `json:"agents"`
	Channels []Channel `json:"channels"`
	Rules    []Rule    `json:"rules"`
}

// Common is appended to every brief a pack writes. It is how regulated work
// is done here, whatever the industry.
const Common = `How to work:
- Every fact you write comes from a document in this channel. Say which one, and the page or line. If you cannot find it, say so and ask; never fill a gap with a guess.
- When a rule sets a deadline, quote the rule with its citation and show the arithmetic: the start date, what counts (calendar or business days), and the date it lands on. If the start date is not in the documents, ask for it.
- Prepare, never send. Anything that leaves this workspace (an email, a filing, a portal submission, a payment) is drafted here and put to a person as a decision. They approve, change or stop it.
- Keep one short status at the top of each case: what it is, the next deadline, what you are waiting for, and who has to act.
- Rules differ by state, contract and plan. When the answer depends on one you have not been given, say which and ask.`

var all map[string]Pack

// Desks are the workflows a channel can run, by id.
var Desks = map[string]desk.Workflow{}

func init() {
	all = map[string]Pack{}
	dents, err := files.ReadDir("desks")
	if err != nil {
		panic(err)
	}
	for _, e := range dents {
		b, _ := files.ReadFile("desks/" + e.Name())
		var w desk.Workflow
		dec := json.NewDecoder(strings.NewReader(string(b)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&w); err != nil {
			panic(fmt.Sprintf("packs: desks/%s: %v", e.Name(), err))
		}
		if err := w.Validate(); err != nil {
			panic(fmt.Sprintf("packs: desks/%s: %v", e.Name(), err))
		}
		Desks[w.ID] = w
	}
	ents, err := files.ReadDir("data")
	if err != nil {
		panic(err)
	}
	for _, e := range ents {
		b, err := files.ReadFile("data/" + e.Name())
		if err != nil {
			panic(err)
		}
		var p Pack
		if err := json.Unmarshal(b, &p); err != nil {
			panic(fmt.Sprintf("packs: %s: %v", e.Name(), err))
		}
		if err := p.Validate(); err != nil {
			panic(fmt.Sprintf("packs: %s: %v", e.Name(), err))
		}
		all[p.ID] = p
	}
}

// Validate checks that a pack refers only to what it defines.
func (p Pack) Validate() error {
	if p.ID == "" || p.Name == "" || p.Project == "" {
		return fmt.Errorf("id, name and project are required")
	}
	agents := map[string]bool{}
	for _, a := range p.Agents {
		if a.Name == "" || len([]rune(a.Name)) > 32 || strings.ContainsAny(a.Name, "<>\"\n @") {
			return fmt.Errorf("agent name %q is not usable", a.Name)
		}
		if agents[strings.ToLower(a.Name)] {
			return fmt.Errorf("agent %q twice", a.Name)
		}
		agents[strings.ToLower(a.Name)] = true
	}
	rules := map[string]bool{}
	for _, r := range p.Rules {
		if r.ID == "" || r.Cite == "" || r.Text == "" {
			return fmt.Errorf("rule %q needs an id, text and a citation", r.ID)
		}
		rules[r.ID] = true
	}
	if len(p.Channels) == 0 {
		return fmt.Errorf("no channels")
	}
	for _, c := range p.Channels {
		if c.Title == "" || c.Brief == "" || c.Starter == "" {
			return fmt.Errorf("channel %q needs a title, brief and starter", c.Title)
		}
		if c.Agent != "" && !agents[strings.ToLower(c.Agent)] {
			return fmt.Errorf("channel %q names agent %q, which the pack does not add", c.Title, c.Agent)
		}
		if c.Desk != "" {
			if _, ok := Desks[c.Desk]; !ok {
				return fmt.Errorf("channel %q runs desk %q, which does not exist", c.Title, c.Desk)
			}
		}
		for _, id := range c.Rules {
			if !rules[id] {
				return fmt.Errorf("channel %q quotes rule %q, which the pack does not define", c.Title, id)
			}
		}
	}
	return nil
}

// List is every pack, by name.
func List() []Pack {
	out := make([]Pack, 0, len(all))
	for _, p := range all {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Get finds a pack by id.
func Get(id string) (Pack, bool) {
	p, ok := all[id]
	return p, ok
}

// Rule finds one of the pack's rules.
func (p Pack) Rule(id string) (Rule, bool) {
	for _, r := range p.Rules {
		if r.ID == id {
			return r, true
		}
	}
	return Rule{}, false
}

// BriefFor is the full standing instruction for one of the pack's channels.
func (p Pack) BriefFor(c Channel) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(c.Brief))
	if len(c.Rules) > 0 {
		b.WriteString("\n\nRules for this work (quote them; do not paraphrase a deadline):")
			for _, id := range c.Rules {
			r, _ := p.Rule(id)
			b.WriteString("\n- " + r.Title + ": " + r.Text + " (" + r.Cite)
			if r.URL != "" {
				b.WriteString(", " + r.URL)
			}
			b.WriteString(")")
		}
	}
	b.WriteString("\n\n" + Common)
	return b.String()
}

// RuleBook is the note the project starts with: every rule, with sources.
func (p Pack) RuleBook() string {
	var b strings.Builder
	b.WriteString("Rule book for " + p.Name + ". The agents quote these and link the source. Rules that depend on your state, contract or plan are asked for, never assumed.\n")
	for _, r := range p.Rules {
		b.WriteString("\n• " + r.Title + ". " + r.Text + " — " + r.Cite)
		if r.URL != "" {
			b.WriteString(" " + r.URL)
		}
	}
	return b.String()
}
