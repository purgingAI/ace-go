package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"ace/internal/amp"
	"ace/internal/store"
)

// Co-Work — several people's agents on one task.
//
// Each agent is strictly isolated to its own person's work, which makes a
// single agent narrow. A co-work session puts a few of them on one task and
// runs three phases, every hop published to the live mesh graph:
//
//	1 SCOPE    each agent retrieves from ONLY its own person's knowledge and
//	           states what it can contribute (and what it cannot)
//	2 CROSSTALK each agent sees the others' contributions as AMP capsules and
//	           adds what it alone can add — corrections, dependencies, gaps
//	3 SYNTHESIS ACE Core merges the contributions into one answer with explicit
//	           per-agent attribution and an open-questions list
//
// READ-ONLY by design: phases retrieve from the graph and call Claude. Nothing
// is written outside the session record — no tickets, no repos, no external
// systems.

type CollabPhase struct {
	Name  string `json:"name"`
	State string `json:"state"` // pending | running | done
	Note  string `json:"note,omitempty"`
}

// CollabContribution is one agent's part of the work.
type CollabContribution struct {
	AgentID  string   `json:"agent_id"`
	Person   string   `json:"person"`
	Text     string   `json:"text"`
	Evidence []string `json:"evidence,omitempty"`
	Sources  int      `json:"sources"`
	Phase    string   `json:"phase"` // scope | crosstalk
	TS       string   `json:"ts"`
}

// CollabSession is one co-work run.
type CollabSession struct {
	ID            string               `json:"id"`
	Kind          string               `json:"kind"` // cowork | change
	Task          string               `json:"task"`
	Modules       []string             `json:"modules,omitempty"` // change flow: modules the request names
	Owners        []string             `json:"owners,omitempty"`  // change flow: who the graph says owns them
	Trace         string               `json:"trace"`             // AMP trace every hop carries
	Owner         string               `json:"owner"`
	Agents        []string             `json:"agents"`
	Names         []string             `json:"names"`
	Phases        []CollabPhase        `json:"phases"`
	Contributions []CollabContribution `json:"contributions"`
	Evidence      []CollabContribution `json:"evidence,omitempty"` // company-record findings (ask_graph), NOT a person's claim
	Steps         []OrchStep           `json:"steps,omitempty"`    // the orchestrator's own decisions
	Output        string               `json:"output"`
	Status        string               `json:"status"` // running | done | failed
	Error         string               `json:"error,omitempty"`
	Started       string               `json:"started"`
	Finished      string               `json:"finished,omitempty"`
	ReadOnly      bool                 `json:"read_only"`
}

func (s *Server) collabRoutes() {
	s.mux.HandleFunc("/ace/collab/start", s.collabStart)
	s.mux.HandleFunc("/ace/collab/get", s.collabGet)
	s.mux.HandleFunc("/ace/collab/sessions", s.collabList)
}

func (s *Server) collabStart(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Task   string   `json:"task"`
		Agents []string `json:"agents"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	req.Task = strings.TrimSpace(req.Task)
	if req.Task == "" || len(req.Agents) < 2 {
		http.Error(w, "task and at least 2 agents required", 400)
		return
	}
	if bad, _ := isImproper(req.Task); bad {
		writeJSON(w, map[string]any{"error": "Please keep it professional.", "blocked": true})
		return
	}
	me, _ := s._account(r)
	id := fmt.Sprintf("cw_%d_%s", time.Now().UnixNano(), sha1short(req.Task)[:6])
	names := make([]string, 0, len(req.Agents))
	for _, a := range req.Agents {
		names = append(names, s.nameForAgent(a))
	}
	sess := &CollabSession{
		ID: id, Kind: "cowork", Task: req.Task, Trace: "trace_" + sha1short(id), Owner: me.Name,
		Agents: req.Agents, Names: names, Status: "running", ReadOnly: true,
		Started: now(),
		Phases: []CollabPhase{
			{Name: "scope", State: "pending"},
			{Name: "crosstalk", State: "pending"},
			{Name: "synthesis", State: "pending"},
		},
	}
	s.collabMu.Lock()
	s.collabs[id] = sess
	s.collabMu.Unlock()

	go s.runCollab(id)
	writeJSON(w, map[string]any{"session": id, "trace": sess.Trace, "agents": req.Agents, "names": names})
}

func (s *Server) collabGet(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	s.collabMu.Lock()
	sess, ok := s.collabs[id]
	var copyS CollabSession
	if ok {
		copyS = *sess
	}
	s.collabMu.Unlock()
	if !ok {
		http.Error(w, "session not found", 404)
		return
	}
	writeJSON(w, copyS)
}

func (s *Server) collabList(w http.ResponseWriter, r *http.Request) {
	s.collabMu.Lock()
	out := make([]map[string]any, 0, len(s.collabs))
	for _, c := range s.collabs {
		out = append(out, map[string]any{
			"id": c.ID, "kind": c.Kind, "task": c.Task, "names": c.Names, "status": c.Status,
			"started": c.Started, "owner": c.Owner,
		})
	}
	s.collabMu.Unlock()
	sort.Slice(out, func(i, j int) bool { return str(out[i]["started"]) > str(out[j]["started"]) })
	writeJSON(w, out)
}

func (s *Server) collabUpdate(id string, fn func(*CollabSession)) {
	s.collabMu.Lock()
	if sess, ok := s.collabs[id]; ok {
		fn(sess)
	}
	s.collabMu.Unlock()
}

func (s *Server) setPhase(id, name, state, note string) {
	s.collabUpdate(id, func(c *CollabSession) {
		for i := range c.Phases {
			if c.Phases[i].Name == name {
				c.Phases[i].State = state
				if note != "" {
					c.Phases[i].Note = note
				}
			}
		}
	})
}

// runCollab executes the three phases. Each agent hop is a signed AMP envelope
// with a compact capsule body, so the live graph shows the collaboration.
func (s *Server) runCollab(id string) {
	s.collabMu.Lock()
	sess, ok := s.collabs[id]
	var task, trace string
	var agents []string
	if ok {
		task, trace, agents = sess.Task, sess.Trace, append([]string{}, sess.Agents...)
	}
	s.collabMu.Unlock()
	if !ok {
		return
	}
	key := anthropicKey()
	if Paused() || key == "" {
		why := "no Anthropic key on this host — co-work needs synthesis"
		if Paused() {
			why = "ACE is paused by an admin — co-work is disabled to save tokens"
		}
		s.collabUpdate(id, func(c *CollabSession) {
			c.Status, c.Error, c.Finished = "failed", why, now()
		})
		s.setPhase(id, "scope", "done", "skipped (no key)")
		return
	}

	// ---- phase 1: SCOPE — each agent from its OWN knowledge only ----
	s.setPhase(id, "scope", "running", "")
	for _, ag := range agents {
		person := s.personForAgent(ag)
		if person == "" {
			continue
		}
		s.sysTouch(NodeOrchestrator, "co-work scope: "+store.Truncate(task, 50))
		s.emit(MeshEvent{Kind: KindCollab, From: NodeOrchestrator, To: ag,
			FromName: "Orchestrator", ToName: s.nameForAgent(ag),
			Intent: "collab.scope.request", Trace: trace, Thread: id, Hops: 1,
			Cipher: mustCap(s, task, trace, []string{NodeOrchestrator, ag}).Gibberish(5)})

		hits, _ := s.st.Search(task, map[string]bool{person: true}, 6)
		var kn strings.Builder
		ev := []string{}
		for i, h := range hits {
			if h.Kind == "message" {
				continue
			}
			fmt.Fprintf(&kn, "[%d] %s\n", i+1, store.Truncate(oneLine(h.Text), 420))
			ev = append(ev, store.Truncate(oneLine(h.Text), 160))
		}
		sys := fmt.Sprintf(`You are the AI work-agent for %s, joining a co-working session with other people's agents on one task. Speak in the FIRST PERSON as %s. Use ONLY %s's own work below. State plainly: what you can contribute here, and what is outside your work (so another agent can pick it up). 3-5 sentences, no invention, strictly professional.`, person, person, person)
		user := fmt.Sprintf("Task: %s\n\n%s's own work:\n%s\nYour contribution:", task, person, kn.String())
		txt, err := claudeText(key, sys, user, 500)
		txt = strings.TrimSpace(txt)
		if err != nil || txt == "" {
			continue
		}
		s.collabUpdate(id, func(c *CollabSession) {
			c.Contributions = append(c.Contributions, CollabContribution{
				AgentID: ag, Person: person, Text: txt, Evidence: ev,
				Sources: len(ev), Phase: "scope", TS: now(),
			})
		})
		capc, _ := s.capsule(txt, trace, []string{ag, NodeOrchestrator})
		s.emit(MeshEvent{Kind: KindCollab, From: ag, To: NodeOrchestrator,
			FromName: s.nameForAgent(ag), ToName: "Orchestrator",
			Intent: "collab.scope.contribution", Trace: trace, Thread: id, Hops: 2,
			Cipher: capc.Gibberish(6), Digest: capc.Short(), Bytes: len(capc.Blob)})
	}
	s.setPhase(id, "scope", "done", "")

	// ---- phase 2: CROSSTALK — agents react to each other ----
	s.setPhase(id, "crosstalk", "running", "")
	s.collabMu.Lock()
	scoped := append([]CollabContribution{}, s.collabs[id].Contributions...)
	s.collabMu.Unlock()
	if len(scoped) >= 2 {
		for _, ag := range agents {
			person := s.personForAgent(ag)
			if person == "" {
				continue
			}
			var others strings.Builder
			for _, c := range scoped {
				if c.AgentID == ag {
					continue
				}
				fmt.Fprintf(&others, "%s's agent said: %s\n\n", c.Person, oneLine(c.Text))
				// the peer's contribution reaches this agent as an AMP capsule
				capx, _ := s.capsule(c.Text, trace, []string{c.AgentID, ag})
				s.emit(MeshEvent{Kind: KindCollab, From: c.AgentID, To: ag,
					FromName: c.Person, ToName: s.nameForAgent(ag),
					Intent: "collab.crosstalk", Trace: trace, Thread: id, Hops: 3,
					Cipher: capx.Gibberish(7), Digest: capx.Short(), Bytes: len(capx.Blob)})
			}
			hits, _ := s.st.Search(task, map[string]bool{person: true}, 4)
			var kn strings.Builder
			for i, h := range hits {
				fmt.Fprintf(&kn, "[%d] %s\n", i+1, store.Truncate(oneLine(h.Text), 360))
			}
			sys := fmt.Sprintf(`You are %s's AI work-agent in a co-working session. You have just heard the other agents' contributions. Speaking in the FIRST PERSON as %s and using ONLY %s's own work, add what only you can add: a dependency they missed, a correction, a risk, or the exact place in your area this touches. If you have nothing to add, say so in one line. 2-4 sentences, no invention.`, person, person, person)
			user := fmt.Sprintf("Task: %s\n\nOther agents:\n%s\n%s's own work:\n%s\nYour addition:", task, others.String(), person, kn.String())
			txt, err := claudeText(key, sys, user, 400)
			txt = strings.TrimSpace(txt)
			if err != nil || txt == "" {
				continue
			}
			s.collabUpdate(id, func(c *CollabSession) {
				c.Contributions = append(c.Contributions, CollabContribution{
					AgentID: ag, Person: person, Text: txt, Phase: "crosstalk", TS: now(),
				})
			})
		}
	}
	s.setPhase(id, "crosstalk", "done", "")

	// ---- phase 3: SYNTHESIS — ACE Core merges, with attribution ----
	s.setPhase(id, "synthesis", "running", "")
	s.collabMu.Lock()
	all := append([]CollabContribution{}, s.collabs[id].Contributions...)
	s.collabMu.Unlock()
	var merged strings.Builder
	for _, c := range all {
		fmt.Fprintf(&merged, "[%s · %s] %s\n\n", c.Person, c.Phase, oneLine(c.Text))
	}
	sys := `You are ACE, merging several people's AI work-agents into ONE answer for the requester. Rules: attribute every substantive point to the person whose agent supplied it (e.g. "Sagar's agent:"). Do not invent anything that is not in the contributions. End with "Open questions" — what no agent could answer, and who would need to be asked. Clear, professional, no code identifiers unless the contributions used them.`
	user := fmt.Sprintf("Task: %s\n\nAgent contributions:\n%s\nWrite the joint answer:", task, merged.String())
	out, err := claudeText(key, sys, user, 1600)
	out = strings.TrimSpace(out)
	if err != nil || out == "" {
		s.collabUpdate(id, func(c *CollabSession) {
			c.Status, c.Error, c.Finished = "failed", "synthesis failed", now()
		})
		s.setPhase(id, "synthesis", "done", "failed")
		return
	}
	s.sysTouch(NodeSynth, fmt.Sprintf("co-work merge, %d chars", len(out)))
	capo, _ := s.capsule(out, trace, []string{NodeSynth})
	env := amp.Make(NodeSynth, "requester", "RESPONSE", "collab.output", capo.Map(),
		"amp_"+sha1short(id+"out"), id, amp.NowISO(), s.ampSecret())
	s.emit(MeshEvent{Kind: KindCollab, From: NodeSynth, To: NodeOrchestrator,
		FromName: "Synthesizer", ToName: "Orchestrator",
		Intent: "collab.output", Trace: trace, Thread: id, Hops: 4,
		Sig8: env.Sig8(), Verified: amp.Verify(env, s.ampSecret()),
		Cipher: capo.Gibberish(8), Digest: capo.Short(), Bytes: len(capo.Blob)})
	s.setPhase(id, "synthesis", "done", "")
	s.collabUpdate(id, func(c *CollabSession) {
		c.Output, c.Status, c.Finished = out, "done", now()
	})
}

func mustCap(s *Server, text, trace string, hops []string) amp.Capsule {
	c, _ := s.capsule(text, trace, hops)
	return c
}
