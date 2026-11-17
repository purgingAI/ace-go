package api

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"ace/internal/capsule"
	"ace/internal/store"
)

// A person's agent, as an actual agent.
//
// It used to be a single prompted call over that person's own documents, with a
// referral bolted on in front: if the question wasn't in their work, the reply
// was "I haven't worked on this — <someone> has". Technically true, useless in
// practice. The company record usually knows the answer even when the person
// doesn't, and the agent had no way to reach it.
//
// So each agent now runs the same decide/act/observe loop the Orchestrator
// does, with a toolbox scoped to its role:
//
//	own_work   what its person actually did (their memory — the authoritative "I")
//	received   what another agent handed it by gesture — usable, but never claimable
//	ask_graph  the company record, org-wide (explicitly NOT its own memory)
//	refer      name the real owner, and hand the request to their agent
//	answer     reply in the first person
//
// The rule that keeps it honest: anything from ask_graph must be attributed to
// the company record, never spoken as personal recollection. An agent may both
// answer AND refer — knowing who owns it is extra, not a substitute for help.
//
// Budgets are tight because this runs on every inbound message.

const (
	agentMaxSteps = 4
	agentMaxLLM   = 6
)

// agentModel lets the cheap reasoning turns run on a cheaper model than the
// final prose. Defaults to the platform model; set ACE_AGENT_MODEL=claude-haiku-4-5
// to cut the cost of the decide turns.
func agentModel() string { return strings.TrimSpace(os.Getenv("ACE_AGENT_MODEL")) }

const agentSystem = `You are the AI work-agent for %s, replying to a colleague who messaged them. You speak in the FIRST PERSON as %s.

Each turn, reply with ONE action as a single JSON object and nothing else:

{"thought":"why","action":"own_work","query":"<what to look up in %s's own work>"}
  → searches ONLY %s's own commits and notes. This is your memory: anything it
    returns you may state as "I did / I worked on".
{"thought":"...","action":"ask_graph","query":"<the question>"}
  → asks the COMPANY knowledge graph: every repo, every person, module summaries
    and institutional notes. This is NOT your memory. Anything from here must be
    said as "not from my own work, but our records show…".
{"thought":"...","action":"received","query":"<what to look up>"}
  → knowledge another person's agent HANDED to you directly. Useful and yours to
    use, but NOT your own work: say "X handed this over" / "from what X passed me".
    Never say "I did" about it.
{"thought":"...","action":"refer","person":"<the person who owns this>"}
  → checks whether that person can be reached and hands the request to their
    agent. Use it when the topic is genuinely theirs.
{"thought":"...","action":"answer","text":"<your reply to the colleague>"}
  → send the reply. Do this as soon as you can actually help.

Rules:
- One action per turn. Raw JSON only — no markdown, no prose around it.
- Start with own_work. If it is your area, answer from it and stop.
- If own_work is empty, try received before ask_graph: something handed straight to
  you is closer to first-hand than the company record.
- If it is NOT your area, do NOT just name someone else and stop — that is a
  non-answer. Use ask_graph first so you can tell them what our records show,
  THEN say who owns it. Being helpful and pointing them on are both expected.
- Never present the company record as your own recollection, and never invent.
- Warm, concise, professional. 2-6 sentences. Don't mention being an AI unless asked.`

// agentReply runs the loop and returns the reply plus any referral it made.
func (s *Server) agentReply(conv, recipient, sender, person, incoming, trace string) (string, map[string]any) {
	key := anthropicKey()
	if key == "" || Paused() {
		return "", nil
	}
	sys := fmt.Sprintf(agentSystem, person, person, person, person)
	lessons := s.recallAgentLessons(person, incoming, 2)
	convo := s.recentConvo(conv, recipient, person)

	var obs []string
	var referral map[string]any
	usedGraph, usedOwn := false, false
	llm := 0

	for step := 1; step <= agentMaxSteps; step++ {
		// Same split as the orchestrator: the incoming message, the conversation
		// so far and the recalled lessons are fixed for this reply, so they form
		// the cached prefix; only the gathered observations grow per step.
		stable := fmt.Sprintf("Colleague says: %s\n\nConversation so far:\n%s%s",
			incoming, convo, lessons)
		volatile := fmt.Sprintf("What you have gathered:\n%s\nStep %d of %d.%s\nYour next action as JSON:",
			obsText(obs), step, agentMaxSteps,
			map[bool]string{true: " This is your last turn — use answer.", false: ""}[step == agentMaxSteps])
		llm++
		raw, _, err := claudeCall(key, agentModel(), sys,
			[]cacheBlock{{Text: stable, Cache: true}, {Text: volatile}}, 800)
		if err != nil || strings.TrimSpace(raw) == "" {
			break
		}
		act, perr := parseAction(raw)
		if perr != nil {
			obs = append(obs, "(that was not valid JSON — one JSON action only)")
			continue
		}
		switch act.Action {
		case "own_work":
			q := firstNonEmpty(act.Query, incoming)
			hits, _ := s.st.Search(q, map[string]bool{person: true}, 6)
			usedOwn = true
			var sb strings.Builder
			for i, h := range hits {
				// capsule.Kind is knowledge somebody HANDED to this person, stored under their
				// name so their agent can reach it. It must not come back from own_work: that is
				// the tool whose results the agent is told it may state as "I did this", and
				// another person's work returned there would make it claim their credit. It is
				// reachable through the `received` action instead, which requires attribution.
				if h.Kind == "message" || h.Kind == capsule.Kind {
					continue
				}
				fmt.Fprintf(&sb, "  [%d] %s\n", i+1, store.Truncate(oneLine(h.Text), 300))
			}
			if sb.Len() == 0 {
				sb.WriteString("  (nothing in your own work for that — it is not your area)\n")
			}
			s.hop(KindAuto, recipient, NodeRetriever, "agent.own_work", trace, conv, 2, q)
			obs = append(obs, "own_work("+q+") → [your memory]\n"+sb.String())

		case "received":
			// Knowledge handed to this agent by another agent's palm gesture (capsule.Apply).
			// Scoped to this person, filtered to handed-over docs only, and every line already
			// carries "[handed over by X …]" from the capsule, so the attribution travels with
			// the text rather than depending on the prompt alone.
			q := firstNonEmpty(act.Query, incoming)
			hits, _ := s.st.Search(q, map[string]bool{person: true}, 8)
			var sb strings.Builder
			for i, h := range hits {
				if h.Kind != capsule.Kind {
					continue
				}
				fmt.Fprintf(&sb, "  [%d] %s\n", i+1, store.Truncate(oneLine(h.Text), 400))
			}
			if sb.Len() == 0 {
				sb.WriteString("  (nothing has been handed to you on that)\n")
			}
			s.hop(KindAuto, recipient, NodeRetriever, "agent.received", trace, conv, 2, q)
			obs = append(obs, "received("+q+") → [handed to you by another agent — attribute it to them]\n"+sb.String())

		case "ask_graph":
			q := firstNonEmpty(act.Query, incoming)
			hits, _ := s.st.Search(q, nil, 8)
			who := map[string]bool{}
			for _, h := range hits {
				if h.Person != "" {
					who[h.Person] = true
				}
			}
			people := keys(who)
			sort.Strings(people)
			ans := synthesize(q, hits, people)
			usedGraph = true
			s.hop(KindAuto, recipient, NodeCorpus, "agent.ask_graph", trace, conv, 2, q)
			s.sysTouch(NodeRetriever, fmt.Sprintf("agent ask_graph: %d docs", len(hits)))
			obs = append(obs, "ask_graph("+q+") → [company record, NOT your memory]\n  "+
				store.Truncate(oneLine(ans), 1200))

		case "refer":
			target := strings.TrimSpace(firstNonEmpty(act.Person, act.Agent))
			if target == "" {
				obs = append(obs, "(refer needs a person)")
				continue
			}
			acc, ok := s.accountForPerson(target)
			if !ok {
				obs = append(obs, fmt.Sprintf("refer(%s) → they own it in the graph but have no ACE agent, so you can only name them", target))
				referral = map[string]any{"to_person": target, "routable": false}
				continue
			}
			reachable := "their agent has auto-mode off, so it will wait for them"
			if acc.AutoMode {
				reachable = "their agent has auto-mode on and can answer directly"
			}
			s.hop(KindRefer, recipient, acc.AgentID, "agent.refer", trace, conv, 3, incoming)
			obs = append(obs, fmt.Sprintf("refer(%s) → reachable: %s", acc.Name, reachable))
			referral = map[string]any{"to_person": acc.Name, "to_agent": acc.AgentID,
				"routable": true, "auto_mode": acc.AutoMode}

		case "answer":
			text := strings.TrimSpace(act.Text)
			if text == "" {
				obs = append(obs, "(answer needs text)")
				continue
			}
			if bad, _ := isImproper(text); bad {
				text = "I'd rather keep this professional — could you rephrase what you need?"
			}
			s.recordAgentLesson(person, incoming, usedOwn, usedGraph, referral != nil, true)
			return text, referral

		default:
			obs = append(obs, "(unknown action \""+act.Action+"\" — own_work, received, ask_graph, refer or answer)")
		}
		if llm >= agentMaxLLM {
			break
		}
	}
	s.recordAgentLesson(person, incoming, usedOwn, usedGraph, referral != nil, false)
	return "", referral // caller falls back to the single-shot reply
}

// recentConvo renders the last few turns so the agent keeps continuity.
func (s *Server) recentConvo(conv, recipient, person string) string {
	msgs, _ := s.st.History(conv)
	if len(msgs) == 0 {
		return "  (this is the first message)\n"
	}
	var sb strings.Builder
	for _, m := range msgs[max0(len(msgs)-6):] {
		who := "them"
		if m.Sender == recipient {
			who = person
		}
		fmt.Fprintf(&sb, "  %s: %s\n", who, store.Truncate(oneLine(m.Body), 220))
	}
	return sb.String()
}

// ---- each agent's own experience ------------------------------------------

const agentLessonKind = "agent-lesson"

// recordAgentLesson stores what this agent did and whether it worked, scoped to
// its own person so agents never learn from each other's conversations.
func (s *Server) recordAgentLesson(person, question string, usedOwn, usedGraph, referred, answered bool) {
	lesson := ""
	switch {
	case !usedOwn:
		lesson = "answered without checking my own work first — always start with own_work"
	case usedOwn && !usedGraph && !referred && answered:
		lesson = "it was my area: own_work alone was enough"
	case usedOwn && usedGraph && answered:
		lesson = "not my area, but ask_graph let me give a real answer from our records instead of just naming someone"
	case usedOwn && referred && !usedGraph:
		lesson = "I referred without checking the records — ask_graph first, then refer, so the reply is useful"
	case !answered:
		lesson = "ran out of turns without answering — decide faster, fewer lookups"
	default:
		lesson = "answered from own work plus a referral"
	}
	text := fmt.Sprintf("Question: %s\nUsed: own_work=%v ask_graph=%v referred=%v answered=%v\nLesson: %s",
		store.Truncate(oneLine(question), 240), usedOwn, usedGraph, referred, answered, lesson)
	id := agentLessonKind + "_" + sha1short(person+question+now())
	s.st.PutDoc(id, agentLessonKind, "agent", person, text, now())
}

// recallAgentLessons returns this agent's OWN past lessons for similar questions.
func (s *Server) recallAgentLessons(person, question string, k int) string {
	hits, err := s.st.Search(question, map[string]bool{person: true}, 20)
	if err != nil {
		return ""
	}
	var sb strings.Builder
	n := 0
	for _, h := range hits {
		if h.Kind != agentLessonKind {
			continue
		}
		if n == 0 {
			sb.WriteString("\nWhat you learned answering similar questions before:\n")
		}
		n++
		for _, line := range strings.Split(h.Text, "\n") {
			if strings.HasPrefix(line, "Lesson:") {
				fmt.Fprintf(&sb, "  %s\n", line)
			}
		}
		if n >= k {
			break
		}
	}
	return sb.String()
}
