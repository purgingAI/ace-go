package api

import (
	"fmt"
	"sync"
	"time"
)

// ACE's own machinery, as nodes on the mesh.
//
// The graph used to show only per-person agents and one lump called "ACE Core",
// which hid the parts that do most of the work: the watcher that pulls every
// source into the knowledge graph, the retriever that runs GraphRAG, the
// planner that breaks a request down, the moderation guard, the synthesizer
// that writes the answer, and the orchestrator that drives all of them.
//
// Each node below corresponds to a real code path that really runs and really
// reports — nothing here is decoration. sysStat carries what that part has
// actually done (calls, last activity, a live detail line) so the node can be
// inspected during a demo.
const (
	NodeOrchestrator = "ace.orchestrator" // the reasoning agent that drives a request
	NodeRetriever    = "ace.retriever"    // GraphRAG retrieval over the corpus
	NodeGraphSvc     = "ace.graph"        // graph traversal: ownership, modules
	NodeSynth        = "ace.synth"        // writes the grounded answer
	NodeWatcher      = "ace.watcher"      // ingests every source into the graph
	NodeGuard        = "ace.guard"        // language/moderation gate
)

type sysStat struct {
	Calls  int
	Last   time.Time
	Detail string
}

var sysOnce sync.Once

// sysNode describes one internal node for the graph payload.
//
// Class is the honest answer to "is this an agent?":
//
//	agent   — reasons: chooses its own next action in a loop (Orchestrator), or
//	          speaks for a person from their own knowledge (a person's agent)
//	llm     — one prompted model call, no autonomy (Synthesizer)
//	service — deterministic code (Retriever, Graph, Guard)
//	job     — a scheduled loop (Watcher)
//	store   — data, not behaviour (Knowledge Graph)
//	system  — a container for the above (ACE Core)
type sysNode struct {
	ID, Name, Kind, Class, Role string
}

// systemNodes is the fixed roster of ACE's internal agents, in the order the
// UI should lay them out around the core.
func systemNodes() []sysNode {
	return []sysNode{
		{NodeCore, "ACE Core", "core", "system", "holds the graph and the agents; not itself a decision-maker"},
		{NodeOrchestrator, "Orchestrator", "orchestrator", "agent", "REASONS: picks its own next action each turn — ask the graph, retrieve, consult a person's agent, or report"},
		{NodeRetriever, "Retriever", "retriever", "service", "GraphRAG: vector + lexical retrieval. Deterministic, no model"},
		{NodeGraphSvc, "Graph", "graph", "service", "ownership traversal: module → who owns it. Deterministic, no model"},
		{NodeSynth, "Synthesizer", "synth", "llm", "one prompted model call that writes the report. No autonomy"},
		{NodeWatcher, "Watcher", "watcher", "job", "scheduled loop: ingests every source into the knowledge graph. No model"},
		{NodeGuard, "Guard", "guard", "service", "string/pattern moderation gate on every message. No model"},
		{NodeCorpus, "Knowledge Graph", "corpus", "store", "people · projects · modules · embedded docs. Data, not behaviour"},
	}
}

// sysTouch records that an internal node just did something.
func (s *Server) sysTouch(id, detail string) {
	s.meshMu.Lock()
	if s.sysStats == nil {
		s.sysStats = map[string]*sysStat{}
	}
	st, ok := s.sysStats[id]
	if !ok {
		st = &sysStat{}
		s.sysStats[id] = st
	}
	st.Calls++
	st.Last = time.Now()
	if detail != "" {
		st.Detail = detail
	}
	s.meshMu.Unlock()
}

// sysSnapshot returns the live counters for the graph payload.
func (s *Server) sysSnapshot(id string) (int, string, string) {
	s.meshMu.Lock()
	defer s.meshMu.Unlock()
	st, ok := s.sysStats[id]
	if !ok {
		return 0, "", ""
	}
	last := ""
	if !st.Last.IsZero() {
		last = st.Last.UTC().Format(time.RFC3339)
	}
	return st.Calls, st.Detail, last
}

// hop is the terse emit used all over the internal pipeline: one line per real
// step, with the capsule that step actually carried.
func (s *Server) hop(kind, from, to, intent, trace, thread string, depth int, payload string) MeshEvent {
	cap, _ := s.capsule(payload, trace, []string{from, to})
	return s.emit(MeshEvent{
		Kind: kind, From: from, To: to,
		FromName: s.nameForAgent(from), ToName: s.nameForAgent(to),
		Intent: intent, Trace: trace, Thread: thread, Hops: depth,
		Cipher: cap.Gibberish(5), Digest: cap.Short(), Bytes: len(cap.Blob),
	})
}

// StartPoller is the watcher loop: it re-ingests every source into the
// knowledge graph and REPORTS each sync on the mesh, so the graph shows where
// its data comes from. (It lives here rather than in main so it can emit.)
func (s *Server) StartPoller(src string, activeDays int, every time.Duration) {
	if every <= 0 {
		return
	}
	run := func() {
		if Paused() { // kill switch: skip the cycle entirely
			s.sysTouch(NodeWatcher, "paused by admin — ingest skipped")
			return
		}
		start := time.Now()
		st, err := s.ingest(src, activeDays)
		if err != nil {
			s.sysTouch(NodeWatcher, "sync failed: "+err.Error())
			s.emit(MeshEvent{Kind: KindRetr, From: NodeWatcher, To: NodeCorpus,
				FromName: "Watcher", ToName: "Knowledge Graph",
				Intent: "ingest.sync.failed", Status: "blocked", Cipher: "— source unreachable —"})
			return
		}
		s.st.SetMeta("last_poll", time.Now().Format(time.RFC3339))
		detail := fmt.Sprintf("%d active · %d docs · %d own-edges · %s",
			st.Active, st.Docs, st.OwnEdges, time.Since(start).Round(time.Millisecond))
		s.sysTouch(NodeWatcher, detail)
		s.sysTouch(NodeCorpus, detail)
		s.hop(KindRetr, NodeWatcher, NodeCorpus, "ingest.sync", "sync_"+sha1short(detail), "", 1, detail)
	}
	go func() {
		run()
		t := time.NewTicker(every)
		defer t.Stop()
		for range t.C {
			run()
		}
	}()
}
