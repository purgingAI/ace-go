package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"ace/internal/embed"
)

// The request entry point ("I want to change something in module X", or any
// question that needs several people's agents).
//
// This file only accepts the request and resolves modules/owners from the
// graph. The work itself is driven by the reasoning loop in agentloop.go: the
// Orchestrator decides each next action — ask the Graph, retrieve from the
// corpus, consult a specific person's agent, or report — so different requests
// produce genuinely different traces.
//
// Read-only: every tool reads the graph, asks an agent, or writes the report.
// Nothing outside the session is mutated.

func (s *Server) orchestrate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Request string `json:"request"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	req.Request = strings.TrimSpace(req.Request)
	if req.Request == "" {
		http.Error(w, "request required", 400)
		return
	}
	if bad, _ := isImproper(req.Request); bad {
		s.sysTouch(NodeGuard, "blocked a change request")
		writeJSON(w, map[string]any{"error": "Please keep it professional.", "blocked": true})
		return
	}
	me, _ := s._account(r)
	id := fmt.Sprintf("ch_%d_%s", time.Now().UnixNano(), sha1short(req.Request)[:6])
	sess := &CollabSession{
		ID: id, Kind: "change", Task: req.Request, Trace: "trace_" + sha1short(id),
		Owner: me.Name, Status: "running", ReadOnly: true, Started: now(),
		Phases: []CollabPhase{}, // the orchestrator decides its own steps
	}
	s.collabMu.Lock()
	s.collabs[id] = sess
	s.collabMu.Unlock()

	requester := NodeCore
	if me.AgentID != "" {
		requester = me.AgentID
	}
	go s.runOrchestrated(id, requester) // reasoning loop (agentloop.go)
	writeJSON(w, map[string]any{"session": id, "trace": sess.Trace, "kind": "change"})
}

// moduleUniverse is every module name the graph knows, from the cached
// ownership map (so it costs nothing extra).
func (s *Server) moduleUniverse() map[string][]string {
	owners := map[string][]string{}
	for _, p := range s.ownershipMap(map[string]bool{}) {
		for _, m := range p.Modules {
			k := strings.ToLower(m)
			owners[k] = append(owners[k], p.Name)
		}
	}
	return owners
}

// modulesNamed finds which known modules a request actually names.
func (s *Server) modulesNamed(text string) ([]string, map[string][]string) {
	universe := s.moduleUniverse()
	want := map[string]bool{}
	for _, t := range embed.ContentTokens(text) {
		if len(t) >= 3 {
			want[strings.ToLower(t)] = true
		}
	}
	hit := []string{}
	for m := range universe {
		if want[m] && !noiseModule(m) {
			hit = append(hit, m)
		}
	}
	sort.Strings(hit)
	return hit, universe
}
