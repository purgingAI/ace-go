// Package api is ACE 2.0's HTTP layer over the backend-agnostic store.Store
// (embedded SQLite+vec, or ArcadeDB over HTTP). It ports the endpoints the
// Python /ace/* service exposed (people, person, overview, ask=GraphRAG) plus
// availability and the agent-to-agent chat.
package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"ace/internal/store"
)

type Server struct {
	st   store.Store
	mux  *http.ServeMux
	src  string // teamlens.db path, for agent training
	data string // directory for on-disk artefacts the store does not hold (OKF bundles)
	mu   sync.Mutex
	prog map[string]trainState // live per-account training progress (by email)

	// ambient signals state
	sigMu     sync.Mutex
	sigCache  []Signal
	sigTime   time.Time
	autopilot bool
	acked     map[string]string // signal id -> approve|dismiss|snooze

	// live agent-mesh telemetry (mesh.go): ring buffer of hops, call-edge
	// counters, and the set of SSE subscribers watching the graph
	meshMu    sync.Mutex
	meshLog   []MeshEvent
	meshSeq   int64
	meshSubs  map[int]meshSub
	meshSubID int
	meshEdges map[string]*meshEdgeStat

	// co-work sessions (collab.go): agents of several people on one task
	collabMu sync.Mutex
	collabs  map[string]*CollabSession

	// cached person -> owned modules/projects, for knowledge routing (route.go)
	ownMu    sync.Mutex
	ownCache []ownedBy
	ownTime  time.Time

	// live counters for ACE's own internal nodes (nodes.go)
	sysStats map[string]*sysStat

	// live presence: who is online/auto right now (presence.go)
	presSubs  map[int]presSub
	presState map[string]PresenceFrame
}

// presSub is one watcher of the presence stream.
type presSub struct {
	id int
	ch chan PresenceFrame
}

// trainState is a live snapshot of an agent's training pipeline.
type trainState struct {
	Step string
	Pct  int
}

func New(st store.Store, src string) *Server {
	s := &Server{st: st, mux: http.NewServeMux(), src: src,
		prog: map[string]trainState{}, acked: map[string]string{},
		meshSubs: map[int]meshSub{}, meshEdges: map[string]*meshEdgeStat{},
		collabs: map[string]*CollabSession{}, sysStats: map[string]*sysStat{},
		presSubs: map[int]presSub{}, presState: map[string]PresenceFrame{}}
	s.routes()
	s.loadPaused() // a restart must not silently re-enable spending
	return s
}

func (s *Server) setProg(email, step string, pct int) {
	s.mu.Lock()
	s.prog[email] = trainState{Step: step, Pct: pct}
	s.mu.Unlock()
}

func (s *Server) getProg(email string) (trainState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.prog[email]
	return t, ok
}

func (s *Server) Handler() http.Handler { return s.mux }

// SetDataDir points the on-disk artefacts (OKF bundles and their sources) at dir. Defaults to
// ./data, so a dev run and the deployed service agree without extra flags.
func (s *Server) SetDataDir(dir string) { s.data = dir }

func (s *Server) dataDir() string {
	if s.data != "" {
		return s.data
	}
	return "data"
}

func (s *Server) routes() {
	s.mux.HandleFunc("/", s.ui)
	s.mux.HandleFunc("/ace2", s.ui)
	// demo console — self-contained, so a live demo can't be broken by the
	// main console and vice versa
	s.mux.HandleFunc("/demo", s.demoUI)
	s.mux.HandleFunc("/demo/app.js", s.demoAsset)
	s.mux.HandleFunc("/demo/graph", s.demoGraphHandler)
	s.mux.HandleFunc("/demo/ask", s.demoAsk)
	// Merger: porting a feature between regional forks (merger.go)
	s.mux.HandleFunc("/merger", s.mergerUI)
	s.mux.HandleFunc("/ace/merger/repos", s.mergerReposHandler)
	s.mux.HandleFunc("/ace/merger/analyze", s.mergerAnalyze)
	s.mux.HandleFunc("/ace/merger/apply", s.mergerApply)
	s.mux.HandleFunc("/ace/merger/resolve", s.mergerResolve)
	s.mux.HandleFunc("/ace/merger/accept", s.mergerAccept)
	s.mux.HandleFunc("/ace/merger/verify", s.mergerVerify)
	s.mux.HandleFunc("/ace/merger/push", s.mergerPush)
	s.mux.HandleFunc("/ace/merger/status", s.mergerStatus)
	s.mux.HandleFunc("/ace/merger/discard", s.mergerDiscard)
	s.mux.HandleFunc("/okf", s.okfUI)
	s.mux.HandleFunc("/ace/okf/upload", s.okfUpload)
	s.mux.HandleFunc("/ace/okf/build", s.okfBuild)
	s.mux.HandleFunc("/ace/okf/status", s.okfStatus)
	s.mux.HandleFunc("/ace/okf/bundles", s.okfBundles)
	s.mux.HandleFunc("/ace/okf/concepts", s.okfConcepts)
	s.mux.HandleFunc("/ace/okf/ask", s.okfAsk)
	s.mux.HandleFunc("/ace/health", s.health)
	s.mux.HandleFunc("/ace/overview", s.overview)
	s.mux.HandleFunc("/ace/people", s.people)
	s.mux.HandleFunc("/ace/person", s.person)
	s.mux.HandleFunc("/ace/availability", s.avail)
	s.mux.HandleFunc("/ace/ask", s.ask)
	s.mux.HandleFunc("/ace/tts", s.tts)
	// Knowledge handoff by hand gesture (palm.go): enrol a hand, then pinch-pull on one machine
	// and open your palm on another to carry a capsule of what your agent knows across.
	s.mux.HandleFunc("/palm", s.palmUI)
	s.mux.HandleFunc("/jarvis", s.jarvisUI)
	// Voice: ACE through a headset — the Meta glasses are simply a Bluetooth mic + speakers.
	s.mux.HandleFunc("/voice", s.voiceUI)
	s.mux.HandleFunc("/ace/voice/intent", s.voiceIntent)
	s.mux.HandleFunc("/ace/voice/history", s.voiceHistory)
	// Watch your laptop camera from your phone while the console is open (watch.go).
	// A member reads only their own feed; an ACE admin can list and view every live one.
	s.mux.HandleFunc("/watch", s.watchUI)
	s.mux.HandleFunc("/ace/watch/publish", s.watchPublish)
	s.mux.HandleFunc("/ace/watch/frame", s.watchFrameGet)
	s.mux.HandleFunc("/ace/watch/stream", s.watchStream) // one connection, frames pushed as published
	s.mux.HandleFunc("/ace/watch/status", s.watchStatus)
	s.mux.HandleFunc("/ace/watch/sessions", s.watchSessions) // admin: every live feed
	s.mux.HandleFunc("/ace/watch/control", s.watchControl)   // turn a camera on/off remotely
	s.mux.HandleFunc("/ace/watch/command", s.watchCommandGet)
	s.mux.HandleFunc("/ace/watch/clienterror", s.watchClientError)
	s.mux.HandleFunc("/ace/watch/ticket", s.watchTicketIssue) // lets a plain <img> be the client
	s.mux.HandleFunc("/ace/watch/selftest", s.watchSelfTest)  // transport check, no account needed
	s.mux.HandleFunc("/ace/watch/stop", s.watchStop)
	s.mux.HandleFunc("/ace/palm/enrol", s.palmEnrol)
	s.mux.HandleFunc("/ace/palm/identify", s.palmIdentify)
	s.mux.HandleFunc("/ace/palm/score", s.palmScore)
	s.mux.HandleFunc("/ace/palm/enrolments", s.palmEnrolments)
	s.mux.HandleFunc("/ace/palm/forget", s.palmForget)
	s.mux.HandleFunc("/ace/handoff/grab", s.handoffGrab)
	s.mux.HandleFunc("/ace/handoff/release", s.handoffRelease)
	s.mux.HandleFunc("/ace/handoff/in-flight", s.handoffInFlight)
	// auth / onboarding
	s.mux.HandleFunc("/ace/login", s.login)
	s.mux.HandleFunc("/ace/me", s.me)
	s.mux.HandleFunc("/ace/logout", s.logout)
	s.mux.HandleFunc("/ace/account/auto", s.setAuto)
	s.mux.HandleFunc("/ace/admin/users", s.adminUsers)
	s.mux.HandleFunc("/ace/admin/approve", s.adminApprove)
	s.mux.HandleFunc("/ace/admin/department", s.adminSetDepartment)
	s.mux.HandleFunc("/ace/admin/gitidentity", s.adminSetGitIdentity)
	s.mux.HandleFunc("/ace/admin/revoke", s.adminRevoke)
	s.mux.HandleFunc("/ace/committers", s.committers)
	// ambient signals (Mesa-style proactive ops)
	s.mux.HandleFunc("/ace/signals", s.signals)
	s.mux.HandleFunc("/ace/signals/ack", s.signalAck)
	s.mux.HandleFunc("/ace/signals/autopilot", s.signalAutopilot)
	s.mux.HandleFunc("/ace/systems", s.systems)
	s.mux.HandleFunc("/ace/cache", s.cacheReport) // prompt-cache hit ratio + silent misses
	s.mux.HandleFunc("/ace/cosmos", s.cosmos)     // whole graph as nodes+edges for the 3D constellation
	s.mux.HandleFunc("/ace/amp/info", s.ampInfo)
	s.mux.HandleFunc("/ace/orchestrate", s.orchestrate)
	s.mux.HandleFunc("/ace/admin/killswitch", s.killSwitch) // admin: stop/resume all spending // "change X" → planner + owners + report
	s.chatRoutes()
	s.meshRoutes()   // live agent-call graph + SSE stream
	s.collabRoutes() // co-work: several people's agents on one task
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"ok": true, "service": "ace-go", "backend": s.st.GetMeta("backend"),
		"paused": Paused()})
}

// overview powers the KPI header — active count, not all-time.
func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	ov, err := s.st.Overview()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	writeJSON(w, ov)
}

type personRow struct {
	Name     string   `json:"name"`
	Commits  int      `json:"commits"`
	LastSeen string   `json:"last_seen"`
	Active   bool     `json:"active"`
	Modules  []string `json:"modules,omitempty"`
}

// people lists active committers (departed >window are excluded).
func (s *Server) people(w http.ResponseWriter, r *http.Request) {
	ppl, err := s.st.ListPeople(true)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	var out []personRow
	for _, p := range ppl {
		mods, _ := s.st.Neighbors("person", p.Name, "OWNS")
		if len(mods) > 6 {
			mods = mods[:6]
		}
		out = append(out, personRow{p.Name, p.Commits, p.LastSeen, p.Active, mods})
	}
	writeJSON(w, out)
}

// person returns one person's full graph neighborhood + recent code-focus.
func (s *Server) person(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if name == "" {
		http.Error(w, "name required", 400)
		return
	}
	p, ok, err := s.st.GetPerson(name)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if !ok {
		writeJSON(w, map[string]any{"error": "person not found", "name": name})
		return
	}
	modules, _ := s.st.Neighbors("person", name, "OWNS")
	projects, _ := s.st.Neighbors("person", name, "CONTRIBUTES")
	techs, _ := s.st.Techs(name, 12)
	focus, _ := s.st.FocusDocs(name, 5)
	writeJSON(w, map[string]any{
		"name": p.Name, "commits": p.Commits, "last_seen": p.LastSeen, "active": p.Active,
		"modules": modules, "projects": projects, "techs": techs, "focus": focus,
	})
}

func (s *Server) avail(w http.ResponseWriter, r *http.Request) {
	a, err := availability(s.st, 14)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	writeJSON(w, a)
}

// ask is the GraphRAG endpoint: retrieve top evidence from the vector corpus,
// expand via the graph, and synthesize a grounded answer (Claude if a key is
// present; otherwise an extractive summary of the evidence).
func (s *Server) ask(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Q      string `json:"q"`
		Person string `json:"person"`
	}
	if r.Method == http.MethodPost {
		json.NewDecoder(r.Body).Decode(&req)
	} else {
		req.Q = r.URL.Query().Get("q")
		req.Person = r.URL.Query().Get("person")
	}
	if strings.TrimSpace(req.Q) == "" {
		http.Error(w, "q required", 400)
		return
	}
	var people map[string]bool
	if req.Person != "" {
		people = map[string]bool{req.Person: true}
	}
	hits, err := s.st.Search(req.Q, people, 8)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	// Report the REAL pipeline on the mesh: the asker hands the question to the
	// orchestrator, which calls the retriever, which reads the corpus, and the
	// synthesizer writes the answer back. One hop per step that actually ran.
	asker, askerName := NodeCore, "ACE Core"
	if me, _ := s._account(r); me.AgentID != "" {
		asker, askerName = me.AgentID, me.Name
	}
	_ = askerName
	trace := "ask_" + sha1short(req.Q+now())
	s.sysTouch(NodeOrchestrator, "ask: "+store.Truncate(req.Q, 60))
	s.hop(KindRetr, asker, NodeOrchestrator, "ask.request", trace, "", 1, req.Q)
	s.hop(KindRetr, NodeOrchestrator, NodeRetriever, "graphrag.retrieve", trace, "", 2, req.Q)
	s.sysTouch(NodeRetriever, fmt.Sprintf("%d hits%s", len(hits), personScope(req.Person)))
	s.hop(KindRetr, NodeRetriever, NodeCorpus, "corpus.search", trace, "", 3, req.Q)
	who := map[string]bool{}
	for _, h := range hits {
		if h.Person != "" {
			who[h.Person] = true
		}
	}
	whoList := keys(who)
	sort.Strings(whoList)
	s.hop(KindRetr, NodeRetriever, NodeSynth, "answer.synthesize", trace, "", 4,
		fmt.Sprintf("%d evidence docs from %v", len(hits), whoList))
	answer := synthesize(req.Q, hits, whoList)
	s.sysTouch(NodeSynth, fmt.Sprintf("%d chars, %d people cited", len(answer), len(whoList)))
	s.hop(KindRetr, NodeSynth, asker, "ask.answer", trace, "", 5, answer)
	writeJSON(w, map[string]any{
		"question": req.Q, "answer": answer, "people": whoList, "evidence": hits,
	})
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// personScope labels a retrieval that was restricted to one person's work.
func personScope(p string) string {
	if p == "" {
		return " (org-wide)"
	}
	return " (scoped to " + p + ")"
}
