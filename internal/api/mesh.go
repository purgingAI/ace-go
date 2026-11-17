package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"time"
)

// Live Agent Mesh telemetry.
//
// Every agent-to-agent hop in ACE — a DM, an auto-reply, a knowledge referral,
// a co-work exchange, a GraphRAG retrieval — is published here as a MeshEvent.
// Two surfaces consume it:
//
//	GET /ace/mesh/graph   snapshot: nodes (agents + the ACE core + knowledge),
//	                      edges (who called whom, with counts) and recent events
//	GET /ace/mesh/stream  server-sent events, one JSON MeshEvent per line
//
// The wire payload an agent actually ships is an AMP compact capsule (see
// internal/amp/compact.go), so what a spectator sees on the graph is the
// capsule's gibberish rendering — the flow is legible, the content is not.

const (
	meshRing    = 600 // events kept for replay / snapshot
	meshFanBuf  = 64  // per-subscriber buffer before we drop
	NodeCore    = "ace.core"
	NodeCorpus  = "ace.knowledge"
	KindMessage = "message"
	KindAuto    = "auto_reply"
	KindRefer   = "referral"
	KindCollab  = "collab"
	KindRetr    = "retrieval"
	KindBlocked = "blocked"
)

// MeshEvent is one hop of agent traffic.
type MeshEvent struct {
	Seq      int64  `json:"seq"`
	ID       string `json:"id"`
	TS       string `json:"ts"`
	Kind     string `json:"kind"`
	From     string `json:"from"`      // agent id / NodeCore / NodeCorpus
	To       string `json:"to"`        // agent id / NodeCore / NodeCorpus
	FromName string `json:"from_name"` // display label for the graph
	ToName   string `json:"to_name"`
	Intent   string `json:"intent"` // AMP intent, e.g. chat.message, knowledge.refer
	Trace    string `json:"trace"`  // ORIGINAL request id this hop descends from
	Thread   string `json:"thread"` // conversation / collab session
	Sig8     string `json:"sig8"`   // AMP signature hint
	Cipher   string `json:"cipher"` // capsule gibberish — what spectators see
	Digest   string `json:"digest"` // sha256 of the real context (first 12)
	Hops     int    `json:"hops"`   // depth in the trace
	Bytes    int    `json:"bytes"`  // capsule size
	Status   string `json:"status"` // ok | pending | blocked
	Verified bool   `json:"verified"`
}

type meshSub struct {
	id int
	ch chan MeshEvent
}

type meshEdgeStat struct {
	Count int    `json:"count"`
	Last  string `json:"last"`
	Kind  string `json:"kind"`
}

// emit publishes an event to the ring buffer and every live subscriber.
// Never blocks: a slow subscriber loses events rather than stalling an agent.
func (s *Server) emit(ev MeshEvent) MeshEvent {
	s.meshMu.Lock()
	s.meshSeq++
	ev.Seq = s.meshSeq
	if ev.TS == "" {
		ev.TS = time.Now().UTC().Format(time.RFC3339)
	}
	if ev.ID == "" {
		ev.ID = fmt.Sprintf("hop_%d_%s", ev.Seq, sha1short(ev.From + ev.To + ev.TS)[:6])
	}
	if ev.Status == "" {
		ev.Status = "ok"
	}
	s.meshLog = append(s.meshLog, ev)
	if len(s.meshLog) > meshRing {
		s.meshLog = s.meshLog[len(s.meshLog)-meshRing:]
	}
	if s.meshEdges == nil {
		s.meshEdges = map[string]*meshEdgeStat{}
	}
	k := ev.From + "\x00" + ev.To
	st, ok := s.meshEdges[k]
	if !ok {
		st = &meshEdgeStat{}
		s.meshEdges[k] = st
	}
	st.Count++
	st.Last = ev.TS
	st.Kind = ev.Kind
	subs := make([]meshSub, 0, len(s.meshSubs))
	for _, sub := range s.meshSubs {
		subs = append(subs, sub)
	}
	s.meshMu.Unlock()

	for _, sub := range subs {
		select {
		case sub.ch <- ev:
		default: // drop for this subscriber; the graph self-heals on next snapshot
		}
	}
	return ev
}

func (s *Server) meshSubscribe() (chan MeshEvent, func()) {
	ch := make(chan MeshEvent, meshFanBuf)
	s.meshMu.Lock()
	s.meshSubID++
	id := s.meshSubID
	if s.meshSubs == nil {
		s.meshSubs = map[int]meshSub{}
	}
	s.meshSubs[id] = meshSub{id: id, ch: ch}
	s.meshMu.Unlock()
	return ch, func() {
		s.meshMu.Lock()
		delete(s.meshSubs, id)
		s.meshMu.Unlock()
		close(ch)
	}
}

func (s *Server) meshRoutes() {
	s.mux.HandleFunc("/ace/mesh/graph", s.meshGraph)
	s.mux.HandleFunc("/ace/mesh/stream", s.meshStream)
	s.mux.HandleFunc("/ace/mesh/who", s.whoKnows) // routing diagnostic / "who should I ask?"
}

// meshGraph is the snapshot the UI paints: every agent node (with live
// online/auto state), the call edges between them, and recent hops.
func (s *Server) meshGraph(w http.ResponseWriter, r *http.Request) {
	me, _ := s._account(r)
	accs, _ := s.st.ListAccounts()

	// ACE's own machinery first (core, orchestrator, planner, retriever, graph,
	// synthesizer, watcher, guard, corpus) with what each has actually done...
	nodes := []map[string]any{}
	for _, sn := range systemNodes() {
		calls, detail, last := s.sysSnapshot(sn.ID)
		nodes = append(nodes, map[string]any{
			"id": sn.ID, "name": sn.Name, "kind": sn.Kind, "class": sn.Class, "role": sn.Role,
			"internal": true, "online": true, "calls": calls, "detail": detail, "last": last,
		})
	}
	// ...then one node per person's agent.
	for _, a := range accs {
		if !a.Approved || a.AgentID == "" || !techDept(a.Department) {
			continue
		}
		nodes = append(nodes, map[string]any{
			"id": a.AgentID, "name": a.Name, "kind": "agent", "class": "agent", "internal": false,
			"person": s.gitNameOf(a), "online": online(a), "auto": a.AutoMode,
			"trained": a.Trained, "me": me.AgentID == a.AgentID,
			"department": a.Department,
		})
	}

	s.meshMu.Lock()
	edges := make([]map[string]any, 0, len(s.meshEdges))
	for k, st := range s.meshEdges {
		from, to := splitEdgeKey(k)
		edges = append(edges, map[string]any{
			"from": from, "to": to, "count": st.Count, "last": st.Last, "kind": st.Kind,
		})
	}
	recent := make([]MeshEvent, len(s.meshLog))
	copy(recent, s.meshLog)
	seq := s.meshSeq
	s.meshMu.Unlock()

	sort.Slice(edges, func(i, j int) bool {
		return edges[i]["count"].(int) > edges[j]["count"].(int)
	})
	if len(recent) > 80 {
		recent = recent[len(recent)-80:]
	}
	// newest first for the ticker
	for i, j := 0, len(recent)-1; i < j; i, j = i+1, j-1 {
		recent[i], recent[j] = recent[j], recent[i]
	}
	writeJSON(w, map[string]any{
		"nodes": nodes, "edges": edges, "events": recent, "seq": seq,
		"protocol": "AMP/1 + amp-compact/1",
	})
}

// meshStream is the live feed (SSE). Each hop arrives as `data: {MeshEvent}`.
func (s *Server) meshStream(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", 500)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // don't let a proxy buffer the stream

	ch, cancel := s.meshSubscribe()
	defer cancel()
	pch, pcancel := s.presenceSubscribe()
	defer pcancel()

	fmt.Fprintf(w, ": mesh stream open\n\n")
	fl.Flush()

	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-ch: // traffic: one hop
			b, _ := json.Marshal(ev)
			fmt.Fprintf(w, "data: %s\n\n", b)
			fl.Flush()
		case f := <-pch: // presence: someone came online / went offline / toggled auto
			fmt.Fprintf(w, "event: presence\ndata: %s\n\n", presenceJSON(f))
			fl.Flush()
		case <-ping.C:
			fmt.Fprintf(w, ": ping\n\n") // keep intermediaries from closing us
			fl.Flush()
		}
	}
}

func splitEdgeKey(k string) (string, string) {
	for i := 0; i < len(k); i++ {
		if k[i] == 0 {
			return k[:i], k[i+1:]
		}
	}
	return k, ""
}

// nameForAgent is the label the graph shows for an agent id.
func (s *Server) nameForAgent(id string) string {
	for _, sn := range systemNodes() { // ACE's own agents have display names
		if sn.ID == id {
			return sn.Name
		}
	}
	if acc, ok := s.accountForAgent(id); ok {
		return acc.Name
	}
	if p := s.personForAgent(id); p != "" {
		return p
	}
	return id
}
