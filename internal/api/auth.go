package api

import (
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"time"

	"ace/internal/store"
)

// online if the account sent a heartbeat within this window.
const onlineWindow = 50 * time.Second

func newToken() string {
	b := make([]byte, 20)
	rand.Read(b)
	return "ace_" + hex.EncodeToString(b)
}

func accountAgentID(email, name string) string {
	h := sha1.Sum([]byte(strings.ToLower(strings.TrimSpace(name + "|" + email))))
	return "agent_" + hex.EncodeToString(h[:])[:10]
}

// _account resolves the caller's account from the X-Ace-Token header.
func (s *Server) _account(r *http.Request) (store.Account, bool) {
	tok := r.Header.Get("X-Ace-Token")
	if tok == "" {
		tok = r.URL.Query().Get("token")
	}
	a, ok, _ := s.st.AccountByToken(tok)
	return a, ok
}

func online(a store.Account) bool {
	if a.LastSeen == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339, a.LastSeen)
	return err == nil && time.Since(t) < onlineWindow
}

// login onboards a user. The FIRST account ever created becomes an
// auto-approved admin ("for now make me admin"); everyone else is pending until
// an admin approves. Approved accounts get their agent trained in the
// background on that person's own commits/tickets.
// techDept reports whether a department gets a personal agent. Only engineering/
// tech people have code to train on — everyone else uses ACE read-only.
func techDept(d string) bool {
	d = strings.ToLower(strings.TrimSpace(d))
	return d == "tech" || d == "engineering" || d == "eng"
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var req struct{ Email, Name, Department string }
	json.NewDecoder(r.Body).Decode(&req)
	email := strings.ToLower(strings.TrimSpace(req.Email))
	name := strings.TrimSpace(req.Name)
	dept := strings.ToLower(strings.TrimSpace(req.Department))
	if !strings.Contains(email, "@") {
		http.Error(w, "valid email required", 400)
		return
	}
	if name == "" {
		name = strings.SplitN(email, "@", 2)[0]
	}
	if dept == "" {
		dept = "other"
	}

	acc, exists, _ := s.st.GetAccount(email)
	if !exists {
		n, _ := s.st.CountAccounts()
		adminEmail := strings.ToLower(strings.TrimSpace(os.Getenv("ACE_ADMIN_EMAIL")))
		isAdmin := n == 0 || (adminEmail != "" && email == adminEmail)
		isTech := techDept(dept)
		acc = store.Account{
			Email: email, Name: name, Role: "member", Department: dept,
			Token: newToken(), Approved: isAdmin, Created: now(),
		}
		if isAdmin {
			acc.Role = "admin"
		}
		if isTech {
			acc.AgentID = accountAgentID(email, name)   // only tech gets an agent
			acc.GitName = s.resolveGitName(email, name) // link to real git committer (email→name)
		} else {
			acc.Trained = true // no agent to train — never show the training screen
		}
		if err := s.st.UpsertAccount(acc); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if isTech {
			s.st.UpsertAgent(acc.AgentID, acc.Name, acc.Email)
			if acc.Approved {
				go s.trainAgent(acc) // train immediately for approved tech (admin)
			}
		}
	}

	if !acc.Approved {
		s.announcePresence(email) // graph shows them instantly, no refresh
		writeJSON(w, map[string]any{"status": "pending",
			"message": "Your account is awaiting an admin's approval. You'll get in once approved."})
		return
	}
	// A returning user may have no token: adminRevoke deliberately clears it,
	// and re-approving does not mint a new one — so signing in again answered
	// with an empty token and the UI could only say "Sign in failed". Signing in
	// is exactly when a session should be (re-)issued.
	if acc.Token == "" {
		acc.Token = newToken()
		if err := s.st.SetAccountField(email, "token", acc.Token); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
	}
	s.st.SetAccountField(email, "last_seen", now())
	s.announcePresence(email) // graph shows them instantly, no refresh
	writeJSON(w, map[string]any{
		"token": acc.Token, "agent_id": acc.AgentID, "name": acc.Name, "role": acc.Role,
		"department": acc.Department, "has_agent": acc.AgentID != "",
		"trained": acc.Trained, "auto_mode": acc.AutoMode,
	})
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	acc, ok := s._account(r)
	if !ok {
		http.Error(w, "unauthorized", 401)
		return
	}
	if !acc.Approved {
		s.announcePresence(acc.Email) // heartbeat can flip them back online
		writeJSON(w, map[string]any{"status": "pending"})
		return
	}
	s.st.SetAccountField(acc.Email, "last_seen", now()) // heartbeat → online
	step, pct := "", 100
	if !acc.Trained {
		if ts, ok := s.getProg(acc.Email); ok {
			step, pct = ts.Step, ts.Pct
		} else {
			step, pct = "queued for training…", 2
		}
	}
	// An agent whose git identity never matched a real committer has NO memory.
	// Say so here rather than letting the person discover it from a vague reply.
	needsLink := acc.AgentID != "" && techDept(acc.Department) && !s.gitLinked(acc)
	writeJSON(w, map[string]any{
		"email": acc.Email, "name": acc.Name, "role": acc.Role, "agent_id": acc.AgentID,
		"department": acc.Department, "has_agent": acc.AgentID != "",
		"approved": true, "trained": acc.Trained, "auto_mode": acc.AutoMode, "online": true,
		"train_step": step, "train_pct": pct,
		"git_name": acc.GitName, "needs_git_link": needsLink,
	})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	// stateless: client drops the token. We also clear the heartbeat so the
	// user immediately shows offline to others.
	if acc, ok := s._account(r); ok {
		s.st.SetAccountField(acc.Email, "last_seen", "")
		s.announcePresence(acc.Email) // others see them drop off instantly
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (s *Server) setAuto(w http.ResponseWriter, r *http.Request) {
	acc, ok := s._account(r)
	if !ok {
		http.Error(w, "unauthorized", 401)
		return
	}
	var req struct {
		On bool `json:"on"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	s.st.SetAccountField(acc.Email, "auto_mode", req.On)
	s.announcePresence(acc.Email)
	writeJSON(w, map[string]any{"auto_mode": req.On})
}

// ---- admin ----

func (s *Server) adminUsers(w http.ResponseWriter, r *http.Request) {
	acc, ok := s._account(r)
	if !ok || acc.Role != "admin" {
		http.Error(w, "admin only", 403)
		return
	}
	list, _ := s.st.ListAccounts()
	out := make([]map[string]any, 0, len(list))
	for _, a := range list {
		out = append(out, map[string]any{
			"email": a.Email, "name": a.Name, "role": a.Role, "department": a.Department,
			"git_name": s.gitNameOf(a), "has_agent": a.AgentID != "", "approved": a.Approved,
			"trained": a.Trained, "auto_mode": a.AutoMode, "online": online(a), "agent_id": a.AgentID,
			// flagged where it gets fixed: an agent with no committer link has no memory
			"needs_git_link": a.AgentID != "" && techDept(a.Department) && !s.gitLinked(a),
		})
	}
	writeJSON(w, map[string]any{"users": out})
}

func (s *Server) adminApprove(w http.ResponseWriter, r *http.Request) {
	acc, ok := s._account(r)
	if !ok || acc.Role != "admin" {
		http.Error(w, "admin only", 403)
		return
	}
	var req struct{ Email string }
	json.NewDecoder(r.Body).Decode(&req)
	target, exists, _ := s.st.GetAccount(strings.ToLower(strings.TrimSpace(req.Email)))
	if !exists {
		http.Error(w, "no such account", 404)
		return
	}
	s.st.SetAccountField(target.Email, "approved", true)
	if target.Token == "" { // e.g. previously revoked — give them a working session again
		s.st.SetAccountField(target.Email, "token", newToken())
	}
	// only tech accounts get an agent trained on their work
	if target.AgentID != "" && techDept(target.Department) {
		s.st.UpsertAgent(target.AgentID, target.Name, target.Email)
		if !target.Trained {
			go s.trainAgent(target)
		}
	}
	writeJSON(w, map[string]any{"ok": true, "approved": target.Email, "department": target.Department})
}

// adminSetDepartment lets an admin change a person's department (users cannot
// change their own). Moving in/out of tech gains/loses the personal agent.
func (s *Server) adminSetDepartment(w http.ResponseWriter, r *http.Request) {
	acc, ok := s._account(r)
	if !ok || acc.Role != "admin" {
		http.Error(w, "admin only", 403)
		return
	}
	var req struct{ Email, Department string }
	json.NewDecoder(r.Body).Decode(&req)
	email := strings.ToLower(strings.TrimSpace(req.Email))
	dept := strings.ToLower(strings.TrimSpace(req.Department))
	if dept == "" {
		dept = "other"
	}
	target, exists, _ := s.st.GetAccount(email)
	if !exists {
		http.Error(w, "no such account", 404)
		return
	}
	wasTech, nowTech := techDept(target.Department), techDept(dept)
	s.st.SetAccountField(email, "department", dept)
	switch {
	case nowTech && !wasTech: // gained tech → provision + train an agent
		aid := target.AgentID
		if aid == "" {
			aid = accountAgentID(target.Email, target.Name)
		}
		s.st.SetAccountField(email, "agent_id", aid)
		s.st.SetAccountField(email, "trained", false)
		s.st.UpsertAgent(aid, target.Name, target.Email)
		target.AgentID, target.Department = aid, dept
		if target.Approved {
			go s.trainAgent(target)
		}
	case wasTech && !nowTech: // left tech → drop the agent, leave the mesh
		s.st.SetAccountField(email, "agent_id", "")
		s.st.SetAccountField(email, "trained", true)
	}
	writeJSON(w, map[string]any{"ok": true, "email": email, "department": dept})
}

// adminSetGitIdentity links a (tech) account to a specific git committer, so its
// agent trains on that person's real work. Admin-only; retrains the agent.
func (s *Server) adminSetGitIdentity(w http.ResponseWriter, r *http.Request) {
	acc, ok := s._account(r)
	if !ok || acc.Role != "admin" {
		http.Error(w, "admin only", 403)
		return
	}
	var req struct {
		Email   string `json:"email"`
		GitName string `json:"git_name"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	email := strings.ToLower(strings.TrimSpace(req.Email))
	git := strings.TrimSpace(req.GitName)
	target, exists, _ := s.st.GetAccount(email)
	if !exists {
		http.Error(w, "no such account", 404)
		return
	}
	s.st.SetAccountField(email, "git_name", git)
	// re-train the agent on the newly-linked identity's work
	if target.AgentID != "" && techDept(target.Department) && target.Approved {
		target.GitName = git
		s.st.SetAccountField(email, "trained", false)
		go s.trainAgent(target)
	}
	writeJSON(w, map[string]any{"ok": true, "email": email, "git_name": git})
}

// adminRevoke removes a user's access: un-approves them, kills their current
// session (clears token), and takes them out of the mesh. They keep their
// account/settings but must be re-approved by an admin to get back in — their
// next login lands in the pending queue. Admins can't remove themselves.
func (s *Server) adminRevoke(w http.ResponseWriter, r *http.Request) {
	acc, ok := s._account(r)
	if !ok || acc.Role != "admin" {
		http.Error(w, "admin only", 403)
		return
	}
	var req struct{ Email string }
	json.NewDecoder(r.Body).Decode(&req)
	email := strings.ToLower(strings.TrimSpace(req.Email))
	if email == "" {
		http.Error(w, "email required", 400)
		return
	}
	if email == acc.Email {
		http.Error(w, "you can't remove yourself", 400)
		return
	}
	t, exists, _ := s.st.GetAccount(email)
	if !exists {
		http.Error(w, "no such account", 404)
		return
	}
	t.Approved = false // back to pending
	t.Token = ""       // dead session → must log in again
	t.LastSeen = ""    // immediately offline
	t.AutoMode = false
	if err := s.st.UpsertAccount(t); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "email": email, "status": "pending"})
}

// committers lists git committer identities (for the admin git-identity picker).
func (s *Server) committers(w http.ResponseWriter, r *http.Request) {
	if a, ok := s._account(r); !ok || a.Role != "admin" {
		http.Error(w, "admin only", 403)
		return
	}
	people, _ := s.st.ListPeople(false)
	out := make([]map[string]any, 0, len(people))
	for _, p := range people {
		out = append(out, map[string]any{"name": p.Name, "commits": p.Commits, "active": p.Active})
	}
	writeJSON(w, out)
}
