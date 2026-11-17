package api

import (
	"encoding/json"
	"net/http"
	"sync/atomic"
	"time"
)

// Admin kill switch — stop everything that costs money.
//
// ACE spends tokens in a lot of places (auto-replies, co-work, the orchestrator
// loop, agent training/refresh, answer synthesis) and the watcher re-ingests on
// a timer. One admin switch pauses all of it: every model call is refused at
// the single choke point (claudeText), the watcher skips its cycle, and the
// agent-refresh loop stands down. Flipping it back on resumes everything.
//
// The state is persisted in meta, so a restart does not silently re-enable
// spending. It is deliberately a hard gate rather than a soft warning.

// paused is read on every model call, so keep it atomic and free.
var paused atomic.Bool

// Paused reports whether spending is currently halted.
func Paused() bool { return paused.Load() }

// llmAvailable is what the flows check before promising an answer, so they can
// say WHY they are not answering instead of failing opaquely.
func llmAvailable() bool { return !paused.Load() && anthropicKey() != "" }

// loadPaused restores the switch at boot.
func (s *Server) loadPaused() {
	paused.Store(s.st.GetMeta("paused") == "1")
}

func (s *Server) killSwitch(w http.ResponseWriter, r *http.Request) {
	acc, ok := s._account(r)
	if !ok || acc.Role != "admin" {
		http.Error(w, "admin only", 403)
		return
	}
	if r.Method == http.MethodGet {
		writeJSON(w, s.pausedState())
		return
	}
	var req struct {
		On *bool `json:"on"` // {"on":true} = PAUSE everything
	}
	json.NewDecoder(r.Body).Decode(&req)
	if req.On == nil {
		http.Error(w, "on required", 400)
		return
	}
	on := *req.On
	paused.Store(on)
	v := "0"
	if on {
		v = "1"
	}
	s.st.SetMeta("paused", v)
	s.st.SetMeta("paused_at", time.Now().Format(time.RFC3339))
	s.st.SetMeta("paused_by", acc.Email)

	intent, status := "admin.resume", "ok"
	if on {
		intent, status = "admin.pause", "blocked"
	}
	s.sysTouch(NodeCore, map[bool]string{true: "PAUSED by " + acc.Name, false: "resumed by " + acc.Name}[on])
	s.emit(MeshEvent{Kind: KindBlocked, From: NodeCore, To: NodeCorpus,
		FromName: "ACE Core", ToName: "Knowledge Graph", Intent: intent, Status: status,
		Cipher: map[bool]string{true: "— all spending halted —", false: "— spending resumed —"}[on]})
	writeJSON(w, s.pausedState())
}

func (s *Server) pausedState() map[string]any {
	return map[string]any{
		"paused": Paused(), "at": s.st.GetMeta("paused_at"), "by": s.st.GetMeta("paused_by"),
		"stops": []string{"every model call (auto-replies, co-work, orchestrator, training, answers)",
			"the watcher's ingest cycle", "the agent-memory refresh loop"},
	}
}
