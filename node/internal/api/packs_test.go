package api

import (
	"context"
	"strings"
	"testing"

	"github.com/lamdis-ai/lamdis-protocol/node/internal/agent"
	"github.com/lamdis-ai/lamdis-protocol/node/internal/packs"
)

func TestEveryPackInstalls(t *testing.T) {
	if len(packs.List()) < 7 {
		t.Fatalf("expected the seven industries, got %d", len(packs.List()))
	}
	for _, p := range packs.List() {
		t.Run(p.ID, func(t *testing.T) {
			s, priv, self := newNode(t)
			a := &App{Store: s, Key: priv, Self: self, DataDir: t.TempDir(), Token: "x"}
			ctx := context.Background()
			res, err := a.installPack(ctx, p, "America/New_York")
			if err != nil {
				t.Fatal(err)
			}
			st := agent.ReadStructure(ctx, s, self)
			if !st.IsProject[res.Project] {
				t.Fatal("no project made")
			}
			if len(res.Channels) != len(p.Channels) {
				t.Fatalf("channels: %d, want %d", len(res.Channels), len(p.Channels))
			}
			cfg, _ := agent.LoadConfig(a.DataDir)
			if len(cfg.Agents) != len(p.Agents) {
				t.Fatalf("agents: %d, want %d", len(cfg.Agents), len(p.Agents))
			}
			for _, c := range p.Channels {
				id := res.Channels[c.Title]
				if st.Parent[id] != res.Project {
					t.Fatalf("%s is not in the project", c.Title)
				}
				tl, err := s.Thread(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				b, has := agent.LoadBrief(tl, self)
				if !has || !strings.Contains(b.Text, "Prepare, never send") || b.Autonomy != "ask" {
					t.Fatalf("%s brief missing or not ask-first: %+v", c.Title, b)
				}
				if c.Agent != "" && c.Engine == "" && c.Desk == "" && (len(b.Chime) != 1 || cfg.PersonaByID(b.Chime[0]) == nil || !b.MainQuiet) {
					t.Fatalf("%s is not worked by its agent", c.Title)
				}
				for _, rid := range c.Rules {
					r, _ := p.Rule(rid)
					if !strings.Contains(b.Text, r.Cite) {
						t.Fatalf("%s brief does not quote %s", c.Title, r.Cite)
					}
				}
				if (c.Sweep != "") != (len(b.Rhythms) == 1) {
					t.Fatalf("%s rhythm mismatch", c.Title)
				}
			}
			again, err := a.installPack(ctx, p, "")
			if err != nil || !again.Existing || again.Project != res.Project {
				t.Fatalf("second install should return the first: %+v %v", again, err)
			}
			cfg2, _ := agent.LoadConfig(a.DataDir)
			if len(cfg2.Agents) != len(p.Agents) {
				t.Fatal("second install added agents")
			}
		})
	}
}

func TestTwelveAgentLimit(t *testing.T) {
	s, priv, self := newNode(t)
	a := &App{Store: s, Key: priv, Self: self, DataDir: t.TempDir()}
	ctx := context.Background()
	n := 0
	var lastErr error
	for _, p := range packs.List() {
		if _, err := a.installPack(ctx, p, ""); err != nil {
			lastErr = err
			break
		}
		n++
	}
	if n != 3 || lastErr == nil || !strings.Contains(lastErr.Error(), "twelve") {
		t.Fatalf("installed %d before refusing (%v); expected three packs of four", n, lastErr)
	}
}
