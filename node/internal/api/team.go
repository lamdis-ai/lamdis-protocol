package api

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Company workspaces. A workspace belongs to the account that made it; its
// owner invites colleagues by email, and each of them signs into the same
// workspace (the same desks, records, channels and queue) as themselves.
// Admins manage the team, billing and settings; members work the cases.
// Removing someone ends their sessions at once. Everything a member sends
// is recorded with their name.

const (
	RoleAdmin  = "admin"
	RoleMember = "member"
)

// Member is one person in a company workspace.
type Member struct {
	ID         string `json:"id"`
	Email      string `json:"email"`
	Name       string `json:"name,omitempty"`
	Role       string `json:"role"`
	Status     string `json:"status"` // invited | active | removed
	InvitedBy  string `json:"invited_by,omitempty"`
	Invited    string `json:"invited"`
	Joined     string `json:"joined,omitempty"`
	InviteHash string `json:"invite_hash,omitempty"`
	InviteExp  int64  `json:"invite_exp,omitempty"`
}

type teamFile struct {
	Name    string   `json:"name,omitempty"`
	Members []Member `json:"members"`
}

var teamMu sync.Mutex

func teamPath(dir string) string { return filepath.Join(dir, "team.json") }

func loadTeam(dir string) teamFile {
	var t teamFile
	if raw, err := os.ReadFile(teamPath(dir)); err == nil {
		json.Unmarshal(raw, &t)
	}
	return t
}

func saveTeam(dir string, t teamFile) error {
	raw, _ := json.MarshalIndent(t, "", " ")
	tmp := teamPath(dir) + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, teamPath(dir))
}

// The host keeps an index from email to company, so a member who signs in
// with their address lands in the company workspace.
var teamIndexMu sync.Mutex

func (h *Host) teamIndexFile() string { return filepath.Join(h.Root, "team-index.json") }

func (h *Host) teamIndex() map[string]string {
	m := map[string]string{}
	if raw, err := os.ReadFile(h.teamIndexFile()); err == nil {
		json.Unmarshal(raw, &m)
	}
	return m
}

func (h *Host) setTeamIndex(email, company string) {
	teamIndexMu.Lock()
	defer teamIndexMu.Unlock()
	m := h.teamIndex()
	if company == "" {
		delete(m, email)
	} else {
		m[email] = company
	}
	raw, _ := json.Marshal(m)
	tmp := h.teamIndexFile() + ".tmp"
	if os.WriteFile(tmp, raw, 0o600) == nil {
		os.Rename(tmp, h.teamIndexFile())
	}
}

// companyOf is the company workspace an address is an active member of.
func (h *Host) companyOf(email string) (company string, m Member, ok bool) {
	company = h.teamIndex()[strings.ToLower(email)]
	if company == "" {
		return "", Member{}, false
	}
	for _, x := range loadTeam(filepath.Join(h.Root, company)).Members {
		if strings.EqualFold(x.Email, email) && x.Status == "active" {
			return company, x, true
		}
	}
	return "", Member{}, false
}

// --- member sessions ------------------------------------------------------------

func (h *Host) mintMemberSession(company, member string, exp time.Time) (string, error) {
	secret, err := h.guestSecret()
	if err != nil {
		return "", err
	}
	e := strconv.FormatInt(exp.Unix(), 10)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("member\x00" + company + "\x00" + member + "\x00" + e))
	return "m." + company + "." + member + "." + e + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

// readMemberSession checks the signature, the expiry, and that the person
// is still on the team.
func (h *Host) readMemberSession(tok string) (string, Member, bool) {
	p := strings.Split(tok, ".")
	if len(p) != 5 || p[0] != "m" || !accountIDRe.MatchString(p[1]) {
		return "", Member{}, false
	}
	exp, err := strconv.ParseInt(p[3], 10, 64)
	if err != nil || h.now().Unix() > exp {
		return "", Member{}, false
	}
	secret, err := h.guestSecret()
	if err != nil {
		return "", Member{}, false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("member\x00" + p[1] + "\x00" + p[2] + "\x00" + p[3]))
	if !hmac.Equal([]byte(base64.RawURLEncoding.EncodeToString(mac.Sum(nil))), []byte(p[4])) {
		return "", Member{}, false
	}
	for _, m := range loadTeam(filepath.Join(h.Root, p[1])).Members {
		if m.ID == p[2] && m.Status == "active" {
			return p[1], m, true
		}
	}
	return "", Member{}, false
}

// Actor headers: set by the host after it resolves a request, never taken
// from the client.
const (
	hdrActor     = "X-Lamdis-Actor"
	hdrActorRole = "X-Lamdis-Actor-Role"
)

func actorOf(r *http.Request) (email, role string) {
	role = r.Header.Get(hdrActorRole)
	if role == "" {
		role = RoleAdmin // the owner
	}
	return r.Header.Get(hdrActor), role
}

func isAdmin(r *http.Request) bool { _, role := actorOf(r); return role == RoleAdmin }

// actorLabel is how an action is attributed in history.
func actorLabel(r *http.Request) string {
	e, _ := actorOf(r)
	if e == "" {
		return "the owner"
	}
	return e
}

// --- HTTP -------------------------------------------------------------------------

func (h *Host) seatsFor(acct *Account) int {
	if h.StripeKey == "" {
		return 25 // pilots: no seat limit to speak of
	}
	return activePlan(acct.Dir).People
}

func (h *Host) registerTeam(acct *Account, mux *http.ServeMux) {
	fail := func(w http.ResponseWriter, code int, msg string) { writeStatusJSON(w, code, map[string]any{"error": msg}) }
	view := func(w http.ResponseWriter, r *http.Request) {
		t := loadTeam(acct.Dir)
		me, role := actorOf(r)
		owner := ""
		if acct.App.OwnerEmail != nil {
			owner = acct.App.OwnerEmail()
		}
		people := []map[string]any{{"id": "owner", "email": owner, "role": RoleAdmin, "status": "active", "owner": true}}
		used := 1
		for _, m := range t.Members {
			if m.Status == "removed" {
				continue
			}
			used++
			people = append(people, map[string]any{"id": m.ID, "email": m.Email, "role": m.Role, "status": m.Status, "joined": m.Joined, "invited": m.Invited})
		}
		writeJSON(w, map[string]any{"name": t.Name, "people": people, "seats": h.seatsFor(acct), "used": used, "me": me, "role": role, "owner_email": owner})
	}
	mux.HandleFunc("GET /app/api/team", view)
	mux.HandleFunc("POST /app/api/team/invite", func(w http.ResponseWriter, r *http.Request) {
		if !isAdmin(r) {
			fail(w, http.StatusForbidden, "Only an admin can invite people.")
			return
		}
		var in struct {
			Email string `json:"email"`
			Role  string `json:"role"`
			Name  string `json:"company"`
		}
		json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in)
		e, ok := normEmail(in.Email)
		if !ok {
			fail(w, http.StatusBadRequest, "That does not look like an email address.")
			return
		}
		if in.Role != RoleAdmin {
			in.Role = RoleMember
		}
		owner := ""
		if acct.App.OwnerEmail != nil {
			owner = acct.App.OwnerEmail()
		}
		if owner == "" {
			fail(w, http.StatusBadRequest, "Save this workspace with your own email first (Keep this, bottom left). Invitations come from you.")
			return
		}
		if strings.EqualFold(e, owner) {
			fail(w, http.StatusBadRequest, "That is you.")
			return
		}
		if c := h.teamIndex()[e]; c != "" && c != acct.ID {
			fail(w, http.StatusConflict, "That person already belongs to another company workspace on Lamdis.")
			return
		}
		if h.Mail == nil {
			fail(w, http.StatusServiceUnavailable, "This server cannot send email yet.")
			return
		}
		sb := make([]byte, 24)
		rand.Read(sb)
		secret := hex.EncodeToString(sb)
		teamMu.Lock()
		t := loadTeam(acct.Dir)
		if strings.TrimSpace(in.Name) != "" {
			t.Name = strings.TrimSpace(in.Name)
		}
		used := 1
		idx := -1
		for i, m := range t.Members {
			if m.Status != "removed" {
				used++
			}
			if strings.EqualFold(m.Email, e) {
				idx = i
			}
		}
		if idx < 0 || t.Members[idx].Status == "removed" {
			if used >= h.seatsFor(acct) {
				teamMu.Unlock()
				fail(w, http.StatusPaymentRequired, fmt.Sprintf("Your plan has %d seats and they are all taken. Upgrade in Desks → Plan for more people.", h.seatsFor(acct)))
				return
			}
		}
		idb := make([]byte, 5)
		rand.Read(idb)
		m := Member{ID: hex.EncodeToString(idb), Email: e, Role: in.Role, Status: "invited", InvitedBy: actorLabel(r),
			Invited: h.now().UTC().Format(time.RFC3339), InviteHash: hashKey(secret), InviteExp: h.now().Add(14 * 24 * time.Hour).Unix()}
		if idx >= 0 {
			m.ID = t.Members[idx].ID
			if t.Members[idx].Status == "active" {
				m.Status, m.Joined = "active", t.Members[idx].Joined
			}
			t.Members[idx] = m
		} else {
			t.Members = append(t.Members, m)
		}
		err := saveTeam(acct.Dir, t)
		teamMu.Unlock()
		if err != nil {
			fail(w, http.StatusInternalServerError, "internal error")
			return
		}
		h.setTeamIndex(e, acct.ID)
		base := strings.TrimRight(h.PublicBase, "/")
		if base == "" {
			base = "https://app.lamdis.ai"
		}
		link := base + "/app/workspace?join_team=" + acct.ID + "." + m.ID + "." + secret
		company := t.Name
		if company == "" {
			company = "their company"
		}
		body := fmt.Sprintf("%s invited you to %s's workspace on Lamdis, where your team's cases, deadlines and emails are kept.\n\nJoin here (the link works for 14 days):\n%s\n\nIf you were not expecting this, ignore it; nothing happens unless you open the link.\n\nLamdis", owner, company, link)
		if err := h.Mail.Send(r.Context(), e, owner+" invited you to Lamdis", body); err != nil {
			fail(w, http.StatusBadGateway, "Could not send the invitation: "+err.Error())
			return
		}
		view(w, r)
	})
	mux.HandleFunc("POST /app/api/team/update", func(w http.ResponseWriter, r *http.Request) {
		if !isAdmin(r) {
			fail(w, http.StatusForbidden, "Only an admin can change the team.")
			return
		}
		var in struct {
			ID     string `json:"id"`
			Role   string `json:"role"`
			Remove bool   `json:"remove"`
		}
		json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in)
		teamMu.Lock()
		t := loadTeam(acct.Dir)
		found := ""
		for i := range t.Members {
			if t.Members[i].ID != in.ID {
				continue
			}
			found = t.Members[i].Email
			if in.Remove {
				t.Members[i].Status, t.Members[i].InviteHash = "removed", ""
			} else if in.Role == RoleAdmin || in.Role == RoleMember {
				t.Members[i].Role = in.Role
			}
		}
		err := saveTeam(acct.Dir, t)
		teamMu.Unlock()
		if found == "" {
			fail(w, http.StatusNotFound, "No such person.")
			return
		}
		if err != nil {
			fail(w, http.StatusInternalServerError, "internal error")
			return
		}
		if in.Remove {
			h.setTeamIndex(strings.ToLower(found), "")
		}
		view(w, r)
	})
}

// handleTeamAccept is public: the link itself is the proof, because it was
// sent to the invited address. It answers with a session in the company.
func (h *Host) handleTeamAccept(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token string `json:"token"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 2048)).Decode(&in)
	p := strings.SplitN(in.Token, ".", 3)
	if len(p) != 3 || !accountIDRe.MatchString(p[0]) {
		writeJSON(w, map[string]any{"error": "That invitation link is not complete."})
		return
	}
	dir := filepath.Join(h.Root, p[0])
	teamMu.Lock()
	t := loadTeam(dir)
	idx := -1
	for i, m := range t.Members {
		if m.ID == p[1] && m.InviteHash != "" && subtle.ConstantTimeCompare([]byte(m.InviteHash), []byte(hashKey(p[2]))) == 1 {
			idx = i
		}
	}
	if idx < 0 || t.Members[idx].Status == "removed" || h.now().Unix() > t.Members[idx].InviteExp {
		teamMu.Unlock()
		writeJSON(w, map[string]any{"error": "That invitation has expired or was withdrawn. Ask for a new one."})
		return
	}
	t.Members[idx].Status = "active"
	t.Members[idx].InviteHash = ""
	if t.Members[idx].Joined == "" {
		t.Members[idx].Joined = h.now().UTC().Format(time.RFC3339)
	}
	m := t.Members[idx]
	err := saveTeam(dir, t)
	teamMu.Unlock()
	if err != nil {
		writeJSON(w, map[string]any{"error": "could not join"})
		return
	}
	if _, err := h.load(p[0], ""); err != nil {
		writeJSON(w, map[string]any{"error": err.Error()})
		return
	}
	tok, err := h.mintMemberSession(p[0], m.ID, h.now().Add(30*24*time.Hour))
	if err != nil {
		writeJSON(w, map[string]any{"error": "could not sign in"})
		return
	}
	writeJSON(w, map[string]any{"ok": true, "token": tok, "company": t.Name, "email": m.Email})
}
