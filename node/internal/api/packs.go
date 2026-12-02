package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/lamdis-ai/lamdis-protocol/node/internal/agent"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/claims"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/desk"
	protolog "github.com/lamdis-ai/lamdis-protocol/node/internal/log"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/packs"
)

// Industry packs: a project, a channel per job, an agent per job, and the
// rule book, made in one step from internal/packs. Everything it makes is an
// ordinary channel, agent and brief, so the team edits it like their own.

func (a *App) registerPacks(mux *http.ServeMux) {
	mux.HandleFunc("GET /app/api/packs", a.owner(a.handlePacks))
	mux.HandleFunc("POST /app/api/packs/install", a.owner(a.handlePackInstall))
}

type packView struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Project  string   `json:"project"`
	Summary  string   `json:"summary"`
	Channels []string `json:"channels"`
	Agents   []string `json:"agents"`
	Rules    int      `json:"rules"`
	// Installed is the project id when this account already has it.
	Installed string `json:"installed,omitempty"`
}

// GET /app/api/packs lists the packs and which are already set up here.
func (a *App) handlePacks(w http.ResponseWriter, r *http.Request) {
	have := a.installedPacks(r.Context())
	out := []packView{}
	for _, p := range packs.List() {
		v := packView{ID: p.ID, Name: p.Name, Project: p.Project, Summary: p.Summary, Rules: len(p.Rules), Installed: have[p.ID]}
		for _, c := range p.Channels {
			v.Channels = append(v.Channels, c.Title)
		}
		for _, ag := range p.Agents {
			v.Agents = append(v.Agents, ag.Name)
		}
		out = append(out, v)
	}
	writeJSON(w, map[string]any{"packs": out})
}

// installedPacks maps pack id to the project made from it, read from the
// marker each install writes into its project.
func (a *App) installedPacks(ctx context.Context) map[string]string {
	out := map[string]string{}
	s := agent.ReadStructure(ctx, a.Store, a.Self)
	for pid := range s.IsProject {
		tl, err := a.Store.Thread(ctx, pid)
		if err != nil {
			continue
		}
		for _, e := range tl.Entries() {
			if e.Kind != kindPack {
				continue
			}
			var b struct {
				Pack string `json:"pack"`
			}
			if json.Unmarshal(e.Body, &b) == nil && b.Pack != "" {
				out[b.Pack] = pid
			}
		}
	}
	return out
}

const kindPack = "project.pack"

// POST /app/api/packs/install {id, zone} sets a pack up and returns the
// project. Installing one that is already here returns the existing project.
func (a *App) handlePackInstall(w http.ResponseWriter, r *http.Request) {
	if !isAdmin(r) {
		writeStatusJSON(w, http.StatusForbidden, map[string]any{"error": "Only an admin can set up an industry."})
		return
	}
	var in struct {
		ID   string `json:"id"`
		Zone string `json:"zone"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&in) != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	p, ok := packs.Get(in.ID)
	if !ok {
		http.Error(w, "no such pack", http.StatusNotFound)
		return
	}
	if in.Zone != "" {
		if _, err := time.LoadLocation(in.Zone); err != nil {
			in.Zone = ""
		}
	}
	res, err := a.installPack(r.Context(), p, in.Zone)
	if err != nil {
		writeJSON(w, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, res)
}

type packResult struct {
	Project  string            `json:"project"`
	Title    string            `json:"title"`
	Channels map[string]string `json:"channels"`
	Agents   map[string]string `json:"agents"`
	Existing bool              `json:"existing,omitempty"`
	// Start is where a person should land: the desk's channel when the
	// pack has one, else the project.
	Start string `json:"start"`
}

type userError string

func (e userError) Error() string { return string(e) }

func (a *App) installPack(ctx context.Context, p packs.Pack, zone string) (*packResult, error) {
	if pid := a.installedPacks(ctx)[p.ID]; pid != "" {
		return &packResult{Project: pid, Title: p.Project, Existing: true}, nil
	}

	// The agents first: a channel's brief names them by id.
	cfg, _ := agent.LoadConfig(a.DataDir)
	ids := map[string]string{}
	for _, ag := range p.Agents {
		for _, have := range cfg.Agents {
			if strings.EqualFold(have.Name, ag.Name) {
				ids[strings.ToLower(ag.Name)] = have.ID
			}
		}
	}
	added := 0
	for _, ag := range p.Agents {
		if ids[strings.ToLower(ag.Name)] == "" {
			added++
		}
	}
	if len(cfg.Agents)+added > 12 {
		return nil, userError("This would make more than twelve agents. Remove some from Your team first.")
	}
	for _, ag := range p.Agents {
		if ids[strings.ToLower(ag.Name)] != "" {
			continue
		}
		per := agent.Persona{ID: agent.NewPersonaID(), Name: ag.Name, About: ag.About}
		cfg.Agents = append(cfg.Agents, per)
		ids[strings.ToLower(ag.Name)] = per.ID
	}
	if added > 0 {
		if err := agent.SaveConfig(a.DataDir, cfg); err != nil {
			return nil, err
		}
	}

	pid, err := a.newThread(ctx, p.Project)
	if err != nil {
		return nil, err
	}
	if _, err := a.personAppend(ctx, pid, protolog.Draft{Kind: agent.KindProject, Lane: protolog.LaneContent,
		Body: map[string]any{"text": p.Intro}}); err != nil {
		return nil, err
	}
	if _, err := a.personAppend(ctx, pid, protolog.Draft{Kind: kindPack, Lane: protolog.LaneContent,
		Body: map[string]any{"pack": p.ID}}); err != nil {
		return nil, err
	}
	if _, err := a.personAppend(ctx, pid, protolog.Draft{Kind: protolog.KindMessage, Lane: protolog.LaneContent,
		Body: map[string]any{"text": p.RuleBook()}}); err != nil {
		return nil, err
	}
	var titles []string
	for _, c := range p.Channels {
		titles = append(titles, "#"+c.Title)
	}
	if err := a.setBrief(ctx, pid, agent.Brief{OnNewEntry: "off", Autonomy: "ask",
		Rhythms: []agent.Rhythm{{Name: "Daily board", At: "08:30", Zone: zone,
			Prompt: "Read every channel in this project. Write one short board of open cases across all of them, ordered by the next deadline: the case, the channel, the deadline, and who has to act. Put anything late or due within three days first. Say plainly when nothing needs a person today."}},
		Text: "This is the " + p.Project + " project. Its channels are " + strings.Join(titles, ", ") +
			", each worked by its own agent. Here you keep the whole picture across them and answer questions about any case. Do not redo a channel agent's work.\n\n" + packs.Common}); err != nil {
		return nil, err
	}

	res := &packResult{Project: pid, Title: p.Project, Channels: map[string]string{}, Agents: map[string]string{}}
	for k, v := range ids {
		res.Agents[k] = v
	}
	for _, c := range p.Channels {
		cid, err := a.newThread(ctx, c.Title)
		if err != nil {
			return nil, err
		}
		if err := a.member(ctx, pid, cid, "add"); err != nil {
			return nil, err
		}
		b := agent.Brief{Text: p.BriefFor(c), OnNewEntry: "off", Autonomy: "ask"}
		if per := ids[strings.ToLower(c.Agent)]; per != "" {
			b.Agents = []string{per}
			b.Chime = []string{per}
			b.MainQuiet = true
		}
		if c.Desk != "" {
			b.Chime = nil
			b.MainQuiet = true
			if err := desk.For(a.DataDir).SaveDesk(desk.Settings{Channel: cid, Workflow: packs.Desks[c.Desk], Follow: true}); err != nil {
				return nil, err
			}
		}
		if c.Engine == "freight-claims" {
			// The desk reads what arrives and posts its own lines; the agent
			// answers when someone asks it with @, so nothing is said twice.
			b.Chime = nil
			b.MainQuiet = true
			if err := claims.For(a.DataDir).SaveConfig(claims.Config{Channel: cid, Follow: true}); err != nil {
				return nil, err
			}
		}
		if c.Sweep != "" {
			rh := agent.Rhythm{Name: "Morning", At: "08:00", Zone: zone, Prompt: c.Sweep}
			if len(b.Agents) > 0 {
				rh.Persona = b.Agents[0]
			}
			b.Rhythms = []agent.Rhythm{rh}
		}
		if err := a.setBrief(ctx, cid, b); err != nil {
			return nil, err
		}
		starter := c.Starter
		if a.InboundDomain != "" {
			if addr, err := a.ensureAddress(ctx, cid); err == nil {
				starter += "\n\nOr forward the email to " + addr + " and it arrives here with its attachments."
			}
		}
		if _, err := a.personAppend(ctx, cid, protolog.Draft{Kind: agent.KindNote, Lane: protolog.LaneContent,
			Body: map[string]any{"text": starter}}); err != nil {
			return nil, err
		}
		res.Channels[c.Title] = cid
		if (c.Engine != "" || c.Desk != "") && res.Start == "" {
			res.Start = cid
		}
		a.settled(ctx, cid)
	}
	a.settled(ctx, pid)
	if res.Start == "" {
		res.Start = pid
	}
	return res, nil
}

// setBrief writes a thread's brief the way the Settings sheet does.
func (a *App) setBrief(ctx context.Context, thread string, b agent.Brief) error {
	if b.Rhythms == nil {
		b.Rhythms = []agent.Rhythm{}
	}
	body := map[string]any{"text": strings.TrimSpace(b.Text), "on_new_entry": b.OnNewEntry, "every": b.Every,
		"web": b.Web, "allow_domains": b.AllowDomains, "tools": b.Tools, "rhythms": b.Rhythms, "autonomy": b.Autonomy,
		"agents": b.Agents, "chime": b.Chime, "main_quiet": b.MainQuiet}
	_, err := a.personAppend(ctx, thread, protolog.Draft{Kind: agent.KindBrief, Lane: protolog.LaneContent, Body: body})
	return err
}

// settled tells the scheduler that what the install wrote is already read,
// so setting a team up does not set every agent in it talking at once.
func (a *App) settled(ctx context.Context, thread string) {
	if a.Scheduler != nil {
		a.Scheduler.Consume(ctx, thread)
	}
}
