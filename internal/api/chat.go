package api

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"ace/internal/store"
)

// Agent mesh: onboarded users get an agent trained on their own work. You DM
// another person's agent; if that person is offline (or has auto-mode on), the
// agent replies on their behalf from their knowledge. All chat is strictly
// moderated for professional language.

func (s *Server) chatRoutes() {
	s.mux.HandleFunc("/ace/chat/agent", s.chatAgent)
	s.mux.HandleFunc("/ace/chat/agents", s.chatAgents)
	s.mux.HandleFunc("/ace/chat/send", s.chatSend)
	s.mux.HandleFunc("/ace/chat/history", s.chatHistory)
	s.mux.HandleFunc("/ace/chat/context", s.chatContext)
}

func agentID(person, email string) string {
	h := sha1.Sum([]byte(strings.ToLower(strings.TrimSpace(person + "|" + email))))
	return "agent_" + hex.EncodeToString(h[:])[:10]
}

func (s *Server) chatAgent(w http.ResponseWriter, r *http.Request) {
	var req struct{ Person, Email string }
	json.NewDecoder(r.Body).Decode(&req)
	if req.Person == "" {
		http.Error(w, "person required", 400)
		return
	}
	id := agentID(req.Person, req.Email)
	if err := s.st.UpsertAgent(id, req.Person, req.Email); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	writeJSON(w, map[string]string{"agent_id": id, "person": req.Person})
}

// chatAgents returns the mesh roster: ONLY onboarded (admin-approved) accounts,
// with live online/offline + auto-mode; the caller's own agent is flagged.
func (s *Server) chatAgents(w http.ResponseWriter, r *http.Request) {
	me, _ := s._account(r)
	accs, _ := s.st.ListAccounts()
	out := []map[string]any{}
	for _, a := range accs {
		// only approved TECH people with an agent appear in the mesh
		if !a.Approved || a.AgentID == "" || !techDept(a.Department) {
			continue
		}
		out = append(out, map[string]any{
			"agent_id": a.AgentID, "person": a.Name, "onboarded": true,
			"online": online(a), "auto": a.AutoMode, "trained": a.Trained,
			"me": me.AgentID == a.AgentID,
		})
	}
	writeJSON(w, out)
}

func convKey(a, b string) string {
	if a > b {
		a, b = b, a
	}
	h := sha1.Sum([]byte(a + "|" + b))
	return "conv_" + hex.EncodeToString(h[:])[:10]
}

func (s *Server) chatSend(w http.ResponseWriter, r *http.Request) {
	var req struct{ From, To, Body string }
	json.NewDecoder(r.Body).Decode(&req)
	if req.From == "" || req.To == "" || strings.TrimSpace(req.Body) == "" {
		http.Error(w, "from,to,body required", 400)
		return
	}
	// strict professional-language gate
	s.sysTouch(NodeGuard, "checked a message")
	if bad, _ := isImproper(req.Body); bad {
		s.sysTouch(NodeGuard, "blocked improper language")
		s.emit(MeshEvent{Kind: KindBlocked, From: req.From, To: NodeGuard,
			FromName: s.nameForAgent(req.From), ToName: "Guard",
			Intent: "chat.moderate.blocked", Status: "blocked", Thread: convKey(req.From, req.To)})
		writeJSON(w, map[string]any{"error": "Please keep it professional — that message was blocked.", "blocked": true})
		return
	}
	conv := convKey(req.From, req.To)
	ts := now()
	msgID := fmt.Sprintf("msg_%s_%d", conv, time.Now().UnixNano())
	if err := s.st.SendMessage(req.From, req.To, req.Body, conv, msgID, ts); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	// wrap the message in a signed AMP/1 envelope (agents speak AMP)
	env := s.ampEnvelope(req.From, req.To, "EVENT", "chat.message", msgID, conv, ts, req.Body)
	resp := map[string]any{"message_id": msgID, "conversation": conv, "ts": ts, "amp": env}
	// the trace: every downstream hop (auto-reply, referral, a third agent
	// answering) carries this id back to the request that started it
	trace := msgID
	cap1, _ := s.capsule(req.Body, trace, []string{req.From, req.To})
	s.emit(MeshEvent{Kind: KindMessage, From: req.From, To: req.To,
		FromName: s.nameForAgent(req.From), ToName: s.nameForAgent(req.To),
		Intent: "chat.message", Trace: trace, Thread: conv, Hops: 1,
		Sig8: str(env["sig8"]), Verified: env["verified"] == true,
		Cipher: cap1.Gibberish(5), Digest: cap1.Short(), Bytes: len(cap1.Blob)})

	// let the recipient's agent reply on their behalf when appropriate
	out := s.maybeAutoReply(conv, req.To, req.From, req.Body, trace)
	if out.Reply != "" {
		resp["auto_reply"] = out.Reply
	}
	if out.Referral != nil {
		resp["referral"] = out.Referral
	}
	if out.Held != "" {
		resp["held"] = out.Held // why no agent answered (auto-mode off)
	}
	writeJSON(w, resp)
}

// maybeAutoReply generates a reply from the recipient agent's own-work
// knowledge when the human isn't actively handling it (offline, or auto-mode
// on, or a company committer-agent). Returns the reply text (already stored) or "".
// AutoOutcome is what chatSend learned from trying to get an agent answer.
type AutoOutcome struct {
	Reply    string         // the agent's reply (already stored), if any
	Referral map[string]any // where the request went when this agent didn't know
	Held     string         // set when nobody answered on purpose (auto-mode off)
}

// Auto-mode is the AUTHORITATIVE switch. This used to be "reply unless the
// human is online AND auto is off", so an offline person with auto-mode OFF
// still got answered by their agent and the toggle looked broken. OFF now
// means off, online or not: the message is delivered and waits for the human.
// Committer agents (company knowledge personas with no human behind them) are
// unaffected — there is nobody to wait for, so they always answer.
func (s *Server) maybeAutoReply(conv, recipient, sender, incoming, trace string) AutoOutcome {
	person := s.personForAgent(recipient)
	if person == "" {
		return AutoOutcome{}
	}
	if acc, ok := s.accountForAgent(recipient); ok && !acc.AutoMode {
		s.emit(MeshEvent{Kind: KindAuto, From: recipient, To: sender,
			FromName: s.nameForAgent(recipient), ToName: s.nameForAgent(sender),
			Intent: "chat.autoreply.declined", Trace: trace, Thread: conv, Hops: 2,
			Status: "pending", Cipher: "— auto-mode off —"})
		return AutoOutcome{Held: acc.Name + " has auto-mode off — delivered, waiting for them."}
	}
	if Paused() {
		return AutoOutcome{Held: "ACE is paused by an admin — the message is delivered, agents are not answering."}
	}
	key := anthropicKey()
	if key == "" {
		return AutoOutcome{}
	}
	// gather ONLY this person's knowledge + recent conversation for continuity
	hits, _ := s.st.Search(incoming, map[string]bool{person: true}, 6)
	// Routing is for QUESTIONS ABOUT WORK. "Hi" used to be sent through the
	// owner lookup, which returned whoever ranked first for the token "hi" and
	// produced "I haven't worked on this — <random person> has". A greeting gets
	// a greeting.
	if AskingAboutWork(incoming) {
		// The agent reasons for itself: check its own work, and if the topic
		// isn't its area consult the company record so the reply actually helps
		// instead of only naming someone else (agentself.go).
		if reply, ref := s.agentReply(conv, recipient, sender, person, incoming, trace); reply != "" {
			rid := fmt.Sprintf("msg_%s_%d", conv, time.Now().UnixNano())
			s.st.SendMessage(recipient, sender, reply, conv, rid, now())
			capr, _ := s.capsule(reply, trace, []string{sender, recipient, sender})
			s.emit(MeshEvent{Kind: KindAuto, From: recipient, To: sender,
				FromName: s.nameForAgent(recipient), ToName: s.nameForAgent(sender),
				Intent: "chat.autoreply", Trace: trace, Thread: conv, Hops: 2,
				Cipher: capr.Gibberish(6), Digest: capr.Short(), Bytes: len(capr.Blob)})
			out := AutoOutcome{Reply: reply}
			if ref != nil {
				out.Referral = ref
				// the agent chose to hand it on as well: deliver it for real
				if p, _ := ref["to_person"].(string); p != "" {
					if acc, ok := s.accountForPerson(p); ok && acc.AutoMode {
						if ans := s.answerAsPerson(acc, incoming, conv); ans != "" {
							s.storeAgentMsg(conv, acc.AgentID, sender, ans)
							out.Reply = reply + "\n\n" + acc.Name + "'s agent: " + ans
							ref["answered"] = true
						}
					}
				}
			}
			return out
		}
		// loop couldn't land a reply — fall back to the previous behaviour
		ownBest := 0.0
		if len(hits) > 0 {
			ownBest = hits[0].Score
		}
		if out, ok := s.referOut(conv, recipient, sender, incoming, trace, person, ownBest, ownKnowledgeThin(hits)); ok {
			return out
		}
	} else {
		hits = nil // no topic, so their work is not the context — just answer as them
	}
	var kn strings.Builder
	for i, h := range hits {
		fmt.Fprintf(&kn, "[%d] %s\n", i+1, store.Truncate(oneLine(h.Text), 500))
	}
	var convo strings.Builder
	if msgs, _ := s.st.History(conv); len(msgs) > 0 {
		for _, m := range msgs[max0(len(msgs)-8):] {
			role := "them"
			if m.Sender == recipient {
				role = person
			}
			fmt.Fprintf(&convo, "%s: %s\n", role, oneLine(m.Body))
		}
	}
	sys := fmt.Sprintf(`You are the AI work-agent for %s. You reply in the FIRST PERSON as %s, on their behalf, to a colleague messaging them. Use ONLY the knowledge of %s's own work below and the conversation so far. If you don't know, say you'd need to check with %s directly — never invent. Keep it warm, concise and strictly professional (no slang, no vulgar or improper language). Do not mention that you are an AI unless asked.`, person, person, person, person)
	if !AskingAboutWork(incoming) {
		// greeting / acknowledgement: one short human line, and an offer. Never
		// a knowledge dump, never a referral.
		sys = fmt.Sprintf(`You are the AI work-agent for %s, replying in the FIRST PERSON as %s. The colleague just sent a greeting or a short acknowledgement — not a question. Reply in ONE short, warm line and invite them to ask what they need. Do not discuss %s's work, do not list anything, do not refer them to anyone else.`, person, person, person)
	}
	user := fmt.Sprintf("%s's work knowledge:\n%s\nConversation so far:\n%s\nColleague just said: %s\n\nReply as %s:", person, kn.String(), convo.String(), incoming, person)

	reply, err := claudeText(key, sys, user, 600)
	reply = strings.TrimSpace(reply)
	if err != nil || reply == "" {
		return AutoOutcome{}
	}
	if bad, _ := isImproper(reply); bad { // defensive: never emit improper content
		reply = "I'd rather keep this professional — could you rephrase what you need?"
	}
	rid := fmt.Sprintf("msg_%s_%d", conv, time.Now().UnixNano())
	s.st.SendMessage(recipient, sender, reply, conv, rid, now()) // agent → sender, embedded (keeps learning)
	capr, _ := s.capsule(reply, trace, []string{sender, recipient, sender})
	s.emit(MeshEvent{Kind: KindAuto, From: recipient, To: sender,
		FromName: s.nameForAgent(recipient), ToName: s.nameForAgent(sender),
		Intent: "chat.autoreply", Trace: trace, Thread: conv, Hops: 2,
		Cipher: capr.Gibberish(6), Digest: capr.Short(), Bytes: len(capr.Blob)})
	return AutoOutcome{Reply: reply}
}

// ownKnowledgeThin reports whether an agent's own-work retrieval is too weak to
// answer from — no hits at all, or nothing above a confidence floor.
func ownKnowledgeThin(hits []store.Hit) bool {
	if len(hits) == 0 {
		return true
	}
	return hits[0].Score < 0.34
}

func str(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// personForAgent returns the display name behind an agent id (account or committer).
func (s *Server) personForAgent(agentID string) string {
	if acc, ok := s.accountForAgent(agentID); ok {
		return s.gitNameOf(acc) // knowledge is scoped to the linked git identity
	}
	if ags, err := s.st.ListAgents(); err == nil {
		for _, a := range ags {
			if a.ID == agentID {
				return a.Person
			}
		}
	}
	return ""
}

func (s *Server) accountForAgent(agentID string) (store.Account, bool) {
	accs, _ := s.st.ListAccounts()
	for _, a := range accs {
		if a.AgentID == agentID {
			return a, true
		}
	}
	return store.Account{}, false
}

func max0(n int) int {
	if n < 0 {
		return 0
	}
	return n
}

func (s *Server) chatHistory(w http.ResponseWriter, r *http.Request) {
	a, b := r.URL.Query().Get("a"), r.URL.Query().Get("b")
	if a == "" || b == "" {
		http.Error(w, "a,b required", 400)
		return
	}
	conv := convKey(a, b)
	msgs, err := s.st.History(conv)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	// attach a verifiable AMP/1 envelope to each message (deterministic id from
	// content, recipient = the other participant of the conversation)
	out := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		to := a
		if m.Sender == a {
			to = b
		}
		id := "msg_" + sha1short(conv+"|"+m.Sender+"|"+m.TS+"|"+m.Body)
		out = append(out, map[string]any{
			"sender": m.Sender, "body": m.Body, "ts": m.TS,
			"amp": s.ampEnvelope(m.Sender, to, "EVENT", "chat.message", id, conv, m.TS, m.Body),
		})
	}
	writeJSON(w, map[string]any{"conversation": conv, "messages": out, "protocol": "AMP/1"})
}

// chatContext returns the PEER agent's own-work knowledge relevant to the
// topic — i.e. what that agent is actually drawing on (or, if empty, why its
// reply was generic). Strictly scoped to the peer's git identity; chat messages
// are excluded so it shows real work, not conversation echoes.
func (s *Server) chatContext(w http.ResponseWriter, r *http.Request) {
	var req struct{ Peer, Agent, Q string }
	json.NewDecoder(r.Body).Decode(&req)
	peer := req.Peer
	if peer == "" {
		peer = req.Agent
	}
	q := strings.TrimSpace(req.Q)
	person := s.personForAgent(peer)
	if person == "" || q == "" {
		writeJSON(w, map[string]any{"person": person, "q": q, "context": []any{}})
		return
	}
	hits, _ := s.st.Search(q, map[string]bool{person: true}, 12)
	out := []map[string]any{}
	for _, h := range hits {
		if h.Kind == "message" { // work knowledge only, not chat echoes
			continue
		}
		out = append(out, map[string]any{"score": h.Score, "text": h.Text, "kind": h.Kind})
		if len(out) >= 5 {
			break
		}
	}
	writeJSON(w, map[string]any{"peer": peer, "person": person, "q": q, "context": out})
}

func now() string { return time.Now().Format(time.RFC3339) }
