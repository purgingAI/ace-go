package api

import (
	"encoding/json"
	"time"
)

// Live presence.
//
// The graph used to learn about people only when you reloaded the tab: the node
// roster came from one /ace/mesh/graph fetch, while the SSE stream carried only
// traffic. So someone logging in, going offline or flipping auto-mode was
// invisible until a refresh.
//
// Presence now rides the same stream as the hops. Two sources feed it:
//
//   - the actions themselves (login, logout, auto-mode toggle) announce
//     immediately, so the change lands in under a second;
//   - a sweep every few seconds catches what no action can announce — a
//     heartbeat that simply stopped (closed tab, slept laptop), which turns
//     someone offline only once their last_seen ages out.
//
// The frame is sent as SSE `event: presence`, so the UI adds a brand-new agent
// node or updates an existing one without touching the hop log.

const presenceSweep = 5 * time.Second

// PresenceFrame is one agent's live state.
type PresenceFrame struct {
	AgentID    string `json:"agent_id"`
	Name       string `json:"name"`
	Person     string `json:"person"`
	Online     bool   `json:"online"`
	Auto       bool   `json:"auto_mode"`
	Trained    bool   `json:"trained"`
	Department string `json:"department"`
	Gone       bool   `json:"gone,omitempty"` // access revoked / no longer in the mesh
	TS         string `json:"ts"`
}

// announcePresence publishes one agent's state to every watcher immediately.
func (s *Server) announcePresence(email string) {
	acc, ok, err := s.st.GetAccount(email)
	if err != nil || !ok || acc.AgentID == "" {
		return
	}
	f := PresenceFrame{
		AgentID: acc.AgentID, Name: acc.Name, Person: s.gitNameOf(acc),
		Online: online(acc), Auto: acc.AutoMode, Trained: acc.Trained,
		Department: acc.Department, TS: time.Now().UTC().Format(time.RFC3339),
		Gone: !acc.Approved || !techDept(acc.Department),
	}
	s.pushPresence(f)
}

// pushPresence records the state we last broadcast and fans the frame out.
func (s *Server) pushPresence(f PresenceFrame) {
	s.meshMu.Lock()
	if s.presState == nil {
		s.presState = map[string]PresenceFrame{}
	}
	prev, had := s.presState[f.AgentID]
	if had && prev.Online == f.Online && prev.Auto == f.Auto &&
		prev.Trained == f.Trained && prev.Gone == f.Gone && prev.Name == f.Name {
		s.meshMu.Unlock()
		return // nothing actually changed; don't spam the stream
	}
	s.presState[f.AgentID] = f
	subs := make([]presSub, 0, len(s.presSubs))
	for _, sub := range s.presSubs {
		subs = append(subs, sub)
	}
	s.meshMu.Unlock()

	for _, sub := range subs {
		select {
		case sub.ch <- f:
		default: // slow watcher: it will catch up on the next snapshot
		}
	}
}

// presenceSubscribe hands out a channel of presence frames.
func (s *Server) presenceSubscribe() (chan PresenceFrame, func()) {
	ch := make(chan PresenceFrame, meshFanBuf)
	s.meshMu.Lock()
	s.meshSubID++
	id := s.meshSubID
	if s.presSubs == nil {
		s.presSubs = map[int]presSub{}
	}
	s.presSubs[id] = presSub{id: id, ch: ch}
	s.meshMu.Unlock()
	return ch, func() {
		s.meshMu.Lock()
		delete(s.presSubs, id)
		s.meshMu.Unlock()
		close(ch)
	}
}

// StartPresenceSweep detects state that no request can announce — mainly a
// heartbeat that stopped, which only becomes "offline" once it ages out.
func (s *Server) StartPresenceSweep() {
	go func() {
		t := time.NewTicker(presenceSweep)
		defer t.Stop()
		for range t.C {
			accs, err := s.st.ListAccounts()
			if err != nil {
				continue
			}
			for _, a := range accs {
				if a.AgentID == "" {
					continue
				}
				s.pushPresence(PresenceFrame{
					AgentID: a.AgentID, Name: a.Name, Person: s.gitNameOf(a),
					Online: online(a), Auto: a.AutoMode, Trained: a.Trained,
					Department: a.Department, Gone: !a.Approved || !techDept(a.Department),
					TS: time.Now().UTC().Format(time.RFC3339),
				})
			}
		}
	}()
}

// presenceJSON is the SSE payload.
func presenceJSON(f PresenceFrame) []byte {
	b, _ := json.Marshal(f)
	return b
}
