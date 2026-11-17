package api

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"ace/internal/store"
)

// The Orchestrator as an actual agent.
//
// The first version of the change flow was a fixed script: plan → consult the
// top three owners → report. That is useful, but it is not an agent: it makes
// no decisions, so every request produced the same shape of work.
//
// This is the real thing — a decide/act/observe loop. Each turn the
// orchestrator sees the request, its toolbox, the mesh roster and everything it
// has learned so far, and chooses ONE next action. It decides which internal
// services to call, which people's agents are worth asking, what to ask each of
// them, and when it has enough to report. Different requests therefore produce
// genuinely different traces on the graph.
//
// It stays read-only: every tool reads the graph, asks an agent, or writes the
// final report. Nothing mutates anything outside the session.

const (
	orchMaxSteps    = 9  // hard stop on the loop
	orchMaxConsults = 6  // hard stop on how many agents it may ask
	orchMaxLLM      = 14 // hard stop on total Claude calls for one request
)

// OrchStep is one decision the orchestrator made, kept for the UI trail.
type OrchStep struct {
	N       int    `json:"n"`
	Thought string `json:"thought"`
	Action  string `json:"action"`
	Target  string `json:"target,omitempty"`
	Detail  string `json:"detail,omitempty"`
	TS      string `json:"ts"`
}

// orchAction is what the model returns each turn.
type orchAction struct {
	Thought  string `json:"thought"`
	Action   string `json:"action"` // graph_owners | retrieve | ask_graph | consult | report
	Query    string `json:"query"`
	Person   string `json:"person"`
	Agent    string `json:"agent"`
	Question string `json:"question"`
	Text     string `json:"text"`
}

const orchSystem = `You are ACE's Orchestrator: the agent that works a colleague's request by deciding, step by step, what to do next.

Each turn, reply with ONE action as a single JSON object and nothing else:

{"thought":"why this next","action":"graph_owners","query":"<topic or module words>"}
  → asks the Graph service which known modules the words name and who owns them.
{"thought":"...","action":"retrieve","query":"<what to look up>","person":"<optional person to scope to>"}
  → GraphRAG over the corpus. Scope it to a person to check what THEY did.
{"thought":"...","action":"ask_graph","query":"<the sub-question to answer>"}
  → asks the COMPANY knowledge graph: the whole corpus — every repo's commits,
    module summaries and institutional notes — with no person filter, and gets a
    synthesized answer back. This is how you answer questions nobody owns:
    which library a service uses, whether a mechanism already exists, what a
    request actually fans out to. Use it before declaring anything unknown.
{"thought":"...","action":"consult","agent":"<agent_id from the roster>","question":"<the specific question for them>"}
  → asks that person's own agent. They only know their own work, so ask them
    something that is actually in their area, and ask a precise question.
{"thought":"...","action":"report","text":"<the final answer for the requester>"}
  → finish. Use this as soon as you can answer well; do not pad the work.

Rules:
- One action per turn. Raw JSON only — no markdown, no prose around it.
- Only consult agent_ids that appear in the roster. Prefer owners the Graph found.
- Do not consult the same agent twice unless you have a genuinely new question.
- Never invent facts, owners or consequences: everything in the report must come
  from an observation you actually made.
- An agent saying "not my area" is NOT a dead end. Before you write anything as
  unresolved, you must have tried ask_graph on that specific sub-question: the
  codebase usually knows what no single person remembers.
- Reserve "Needs a human decision" for real judgement calls — who owns a
  component, which of two designs to pick, what the team should prioritise.
  A fact that is in the code is a lookup, not a decision.

The report has exactly these three sections, in this order:

  ## What the owners said
  Each substantive point attributed to the person whose agent said it. These are
  people's own statements — accountable, and only about their own work.

  ## What the codebase shows
  What ask_graph / retrieve found, cited as evidence from the company record.
  Never attribute this to a person: nobody said it, it is what the repos show.

  ## Needs a human decision
  Only the genuine judgement calls left, each with who would decide it.

Omit a section only if it is truly empty.`

// runOrchestrated drives one request as a reasoning loop.
func (s *Server) runOrchestrated(id, requester string) {
	s.collabMu.Lock()
	sess, ok := s.collabs[id]
	var task, trace string
	if ok {
		task, trace = sess.Task, sess.Trace
	}
	s.collabMu.Unlock()
	if !ok {
		return
	}
	key := anthropicKey()

	s.sysTouch(NodeOrchestrator, "request: "+store.Truncate(task, 60))
	s.hop(KindCollab, requester, NodeOrchestrator, "request.received", trace, id, 1, task)

	if Paused() || key == "" { // no reasoning without a model — say so, don't fake a loop
		why := "no Anthropic key on this host — the orchestrator cannot reason"
		if Paused() {
			why = "ACE is paused by an admin — the orchestrator is disabled to save tokens"
		}
		s.collabUpdate(id, func(c *CollabSession) {
			c.Status, c.Error, c.Finished = "failed", why, now()
		})
		return
	}

	roster := s.orchRoster()
	var obs []string // the observation trail the model reasons over
	consults, llm := 0, 0
	depth := 1
	askedGraph := false // has the company knowledge graph been consulted at all?
	pushbacks := 0      // times a premature "nobody knows" report was sent back

	// What earlier runs learned. The orchestrator cannot be fine-tuned, but it
	// can be told what worked and what dead-ended on similar requests — its own
	// experience, retrieved like any other knowledge.
	lessons := s.recallLessons(task, 3)

	for step := 1; step <= orchMaxSteps; step++ {
		// ---- decide ----
		// Split for the prompt cache: the request, roster and lessons are
		// byte-identical on every step of this run, so they are sent as one
		// cached block; only the observation trail below it changes. That makes
		// step 2..N re-read the prefix instead of re-paying for it — and it is
		// the system prompt riding along in that prefix that finally pushes it
		// over the 1024-token cache minimum (orchSystem alone is ~700).
		stable := fmt.Sprintf("Request from %s:\n%s\n\nAgent roster (agent_id · person · state):\n%s%s",
			s.nameForAgent(requester), task, roster, lessons)
		volatile := fmt.Sprintf("What you have learned so far:\n%s\nSteps used: %d of %d. Consults used: %d of %d. Company knowledge graph asked: %v.\n%s\nYour next action as JSON:",
			obsText(obs), step, orchMaxSteps, consults, orchMaxConsults, askedGraph,
			lastCallWarning(step, consults))
		llm++
		raw, _, err := claudeCall(key, "", orchSystem,
			[]cacheBlock{{Text: stable, Cache: true}, {Text: volatile}}, 900)
		if err != nil || strings.TrimSpace(raw) == "" {
			obs = append(obs, "(the decision step failed; wrap up with what you have)")
			continue
		}
		act, perr := parseAction(raw)
		if perr != nil {
			obs = append(obs, "(your last reply was not valid JSON — reply with one JSON action only)")
			continue
		}
		depth++
		s.recordStep(id, OrchStep{N: step, Thought: act.Thought, Action: act.Action,
			Target: firstNonEmpty(act.Agent, act.Person, act.Query), TS: now()})

		// ---- act ----
		switch act.Action {
		case "graph_owners":
			q := firstNonEmpty(act.Query, task)
			s.hop(KindCollab, NodeOrchestrator, NodeGraphSvc, "graph.owners", trace, id, depth, q)
			mods, universe := s.modulesNamed(q)
			people := ownersOf(mods, universe)
			if len(people) == 0 {
				for _, r := range s.rankKnowers(q) {
					people = append(people, r.Person)
					if len(people) >= 5 {
						break
					}
				}
			}
			detail := fmt.Sprintf("modules %v · owners %v", mods, trim(people, 6))
			s.sysTouch(NodeGraphSvc, detail)
			depth++
			s.hop(KindCollab, NodeGraphSvc, NodeOrchestrator, "graph.owners.resolved", trace, id, depth, detail)
			s.collabUpdate(id, func(c *CollabSession) {
				c.Modules, c.Owners = mods, people
			})
			obs = append(obs, "graph_owners("+q+") → "+detail+"\n  reachable agents for those owners: "+s.reachableFor(people))
			s.setStepDetail(id, step, detail)

		case "retrieve":
			q := firstNonEmpty(act.Query, task)
			s.hop(KindCollab, NodeOrchestrator, NodeRetriever, "graphrag.retrieve", trace, id, depth, q)
			var scope map[string]bool
			if act.Person != "" {
				scope = map[string]bool{act.Person: true}
			}
			hits, _ := s.st.Search(q, scope, 5)
			var sb strings.Builder
			for i, h := range hits {
				if h.Kind == "message" {
					continue
				}
				fmt.Fprintf(&sb, "  [%d] (%s) %s\n", i+1, h.Person, store.Truncate(oneLine(h.Text), 260))
			}
			if sb.Len() == 0 {
				sb.WriteString("  (nothing in the corpus for that)\n")
			}
			s.sysTouch(NodeRetriever, fmt.Sprintf("%d hits%s", len(hits), personScope(act.Person)))
			depth++
			s.hop(KindCollab, NodeRetriever, NodeOrchestrator, "retrieve.result", trace, id, depth, sb.String())
			obs = append(obs, "retrieve("+q+personScope(act.Person)+") →\n"+sb.String())
			s.setStepDetail(id, step, fmt.Sprintf("%d hits", len(hits)))

		case "ask_graph":
			// The company record, unscoped: the same path /ace/ask takes. This is
			// the answer to "no single person owns this" — a service's logger, an
			// existing correlation-id filter, a real call graph are all in the
			// repos even when nobody remembers implementing them.
			q := firstNonEmpty(act.Query, task)
			s.hop(KindCollab, NodeOrchestrator, NodeRetriever, "graph.ask", trace, id, depth, q)
			hits, _ := s.st.Search(q, nil, 8)
			who := map[string]bool{}
			for _, h := range hits {
				if h.Person != "" {
					who[h.Person] = true
				}
			}
			people := keys(who)
			sort.Strings(people)
			answer := synthesize(q, hits, people)
			askedGraph = true
			s.sysTouch(NodeRetriever, fmt.Sprintf("ask_graph: %d hits org-wide", len(hits)))
			s.sysTouch(NodeSynth, fmt.Sprintf("graph answer, %d chars", len(answer)))
			depth++
			s.hop(KindCollab, NodeSynth, NodeOrchestrator, "graph.ask.answer", trace, id, depth, answer)
			// recorded as company evidence, NOT as a person's statement
			s.collabUpdate(id, func(c *CollabSession) {
				c.Evidence = append(c.Evidence, CollabContribution{
					AgentID: NodeCorpus, Person: "Knowledge Graph", Text: answer,
					Phase: "graph", Sources: len(hits), TS: now(),
				})
			})
			obs = append(obs, "ask_graph("+q+") → [company record, not a person's claim]\n  "+
				store.Truncate(oneLine(answer), 1400))
			s.setStepDetail(id, step, fmt.Sprintf("%d docs org-wide", len(hits)))

		case "consult":
			if consults >= orchMaxConsults {
				obs = append(obs, "(consult budget spent — report now)")
				continue
			}
			acc, ok := s.accountForAgentID(act.Agent)
			if !ok {
				obs = append(obs, "(no such agent in the roster: "+act.Agent+")")
				continue
			}
			q := firstNonEmpty(act.Question, task)
			s.hop(KindCollab, NodeOrchestrator, acc.AgentID, "consult", trace, id, depth, q)
			llm++
			answer := s.consultAgent(acc, q)
			consults++
			if answer == "" {
				answer = acc.Name + "'s agent had nothing of their own on that."
			}
			s.collabUpdate(id, func(c *CollabSession) {
				c.Contributions = append(c.Contributions, CollabContribution{
					AgentID: acc.AgentID, Person: acc.Name, Text: answer, Phase: "consult", TS: now(),
				})
			})
			depth++
			s.hop(KindCollab, acc.AgentID, NodeOrchestrator, "consult.report", trace, id, depth, answer)
			obs = append(obs, "consult("+acc.Name+", \""+store.Truncate(q, 120)+"\") → "+store.Truncate(oneLine(answer), 700))
			s.setStepDetail(id, step, "asked "+acc.Name)

		case "report":
			text := strings.TrimSpace(act.Text)
			if text == "" {
				obs = append(obs, "(report had no text — write the report body)")
				continue
			}
			// The guard that makes the fallback real: a report that leaves things
			// unresolved is only acceptable once the company knowledge graph has
			// actually been asked. Otherwise "nobody knows" just means "nobody
			// I happened to ask remembers", which is how a run ends with five
			// open questions that were all answerable from the code.
			if !askedGraph && hasOpenItems(text) && pushbacks < 2 {
				pushbacks++
				obs = append(obs, "(your report leaves things unresolved but you never asked the "+
					"company knowledge graph. Use ask_graph on each unresolved sub-question first — "+
					"facts in the code are lookups, not human decisions.)")
				s.setStepDetail(id, step, "rejected: unknowns without ask_graph")
				continue
			}
			s.finishOrchestrated(id, requester, trace, text, depth)
			s.recordLesson(task, obs, true, askedGraph, consults)
			return

		default:
			obs = append(obs, "(unknown action \""+act.Action+"\" — use graph_owners, retrieve, ask_graph, consult or report)")
		}

		if llm >= orchMaxLLM {
			obs = append(obs, "(model-call budget spent — report now)")
			break
		}
	}

	// Loop ended without a report: write one from what was actually gathered
	// rather than dropping the request. If the graph was never asked, ask it now
	// — an out-of-steps run should still not hand back avoidable unknowns.
	if !askedGraph {
		hits, _ := s.st.Search(task, nil, 8)
		if len(hits) > 0 {
			who := map[string]bool{}
			for _, h := range hits {
				if h.Person != "" {
					who[h.Person] = true
				}
			}
			people := keys(who)
			sort.Strings(people)
			ga := synthesize(task, hits, people)
			askedGraph = true
			s.collabUpdate(id, func(c *CollabSession) {
				c.Evidence = append(c.Evidence, CollabContribution{
					AgentID: NodeCorpus, Person: "Knowledge Graph", Text: ga,
					Phase: "graph", Sources: len(hits), TS: now(),
				})
			})
			obs = append(obs, "ask_graph("+task+") [last-resort sweep] → "+store.Truncate(oneLine(ga), 1400))
		}
	}
	s.collabMu.Lock()
	all := append([]CollabContribution{}, s.collabs[id].Contributions...)
	ev := append([]CollabContribution{}, s.collabs[id].Evidence...)
	s.collabMu.Unlock()
	var merged strings.Builder
	for _, c := range all {
		fmt.Fprintf(&merged, "[%s · said it themselves] %s\n\n", c.Person, oneLine(c.Text))
	}
	for _, c := range ev {
		fmt.Fprintf(&merged, "[company record · nobody's personal claim] %s\n\n", oneLine(c.Text))
	}
	sys := `You are ACE's Synthesizer. Write the report from the observations below, in exactly three sections: "## What the owners said" (attributed to the person whose agent said it), "## What the codebase shows" (company-record evidence, never attributed to a person), and "## Needs a human decision" (only genuine judgement calls, each with who would decide). Invent nothing. A fact that is in the code is a lookup, not a decision.`
	out, _ := claudeText(key, sys, fmt.Sprintf("Request: %s\n\nObservations:\n%s\n%s\nWrite the report:", task, obsText(obs), merged.String()), 1800)
	out = strings.TrimSpace(out)
	if out == "" {
		out = "The orchestrator ran out of steps before it could report. What it gathered is listed above."
	}
	s.finishOrchestrated(id, requester, trace, out, depth+1)
	s.recordLesson(task, obs, false, askedGraph, consults)
}

// hasOpenItems spots a report that is handing work back to the human.
func hasOpenItems(text string) bool {
	t := strings.ToLower(text)
	for _, m := range []string{"needs a human decision", "nobody could answer", "could not be answered",
		"unresolved", "unknown", "cannot confirm", "no one could", "neither agent"} {
		if strings.Contains(t, m) {
			return true
		}
	}
	return false
}

// finishOrchestrated files the report and closes the session.
func (s *Server) finishOrchestrated(id, requester, trace, text string, depth int) {
	s.sysTouch(NodeSynth, fmt.Sprintf("report, %d chars", len(text)))
	s.hop(KindCollab, NodeOrchestrator, NodeSynth, "report.compose", trace, id, depth, text)
	s.hop(KindCollab, NodeSynth, NodeOrchestrator, "report.ready", trace, id, depth+1, text)
	s.hop(KindCollab, NodeOrchestrator, requester, "report.delivered", trace, id, depth+2, text)
	s.collabUpdate(id, func(c *CollabSession) {
		c.Output, c.Status, c.Finished = text, "done", now()
	})
}

// consultAgent asks ONE person's agent a specific question, first person, from
// only their own work.
func (s *Server) consultAgent(acc store.Account, question string) string {
	key := anthropicKey()
	if key == "" {
		return ""
	}
	person := s.gitNameOf(acc)
	hits, _ := s.st.Search(question, map[string]bool{person: true}, 6)
	if len(hits) == 0 {
		return ""
	}
	var kn strings.Builder
	for i, h := range hits {
		fmt.Fprintf(&kn, "[%d] %s\n", i+1, store.Truncate(oneLine(h.Text), 420))
	}
	sys := fmt.Sprintf(`You are the AI work-agent for %s, answering ACE's orchestrator. Speak in the FIRST PERSON as %s, using ONLY %s's own work below. Answer the specific question asked: what you know, what it touches in your area, and what you'd need from someone else. If your work does not cover it, say so in one line. 3-5 sentences, no invention.`, person, person, person)
	out, err := claudeText(key, sys, fmt.Sprintf("%s's own work:\n%s\nOrchestrator asks: %s\n\nYour answer:", person, kn.String(), question), 500)
	out = strings.TrimSpace(out)
	if err != nil || out == "" {
		return ""
	}
	if bad, _ := isImproper(out); bad {
		return ""
	}
	return out
}

// ---- helpers ---------------------------------------------------------------

// orchRoster is the list of agents the orchestrator is allowed to consult.
func (s *Server) orchRoster() string {
	var sb strings.Builder
	for _, a := range s.accountsWithAgents() {
		state := "offline"
		if online(a) {
			state = "online"
		}
		if a.AutoMode {
			state += ", auto-mode on"
		}
		fmt.Fprintf(&sb, "  %s · %s (git identity: %s) · %s\n", a.AgentID, a.Name, s.gitNameOf(a), state)
	}
	if sb.Len() == 0 {
		sb.WriteString("  (no onboarded agents — you can only use graph_owners and retrieve)\n")
	}
	return sb.String()
}

func (s *Server) accountForAgentID(id string) (store.Account, bool) {
	for _, a := range s.accountsWithAgents() {
		if a.AgentID == id {
			return a, true
		}
	}
	return store.Account{}, false
}

// reachableFor tells the orchestrator which of those owners it can actually ask.
func (s *Server) reachableFor(people []string) string {
	out := []string{}
	for _, p := range people {
		if acc, ok := s.accountForPerson(p); ok {
			out = append(out, fmt.Sprintf("%s=%s", p, acc.AgentID))
		}
	}
	if len(out) == 0 {
		return "(none of those owners has an ACE agent)"
	}
	return strings.Join(out, ", ")
}

func ownersOf(mods []string, universe map[string][]string) []string {
	seen, out := map[string]bool{}, []string{}
	for _, m := range mods {
		for _, p := range universe[m] {
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	return out
}

func (s *Server) recordStep(id string, st OrchStep) {
	s.collabUpdate(id, func(c *CollabSession) { c.Steps = append(c.Steps, st) })
}

func (s *Server) setStepDetail(id string, n int, detail string) {
	s.collabUpdate(id, func(c *CollabSession) {
		for i := range c.Steps {
			if c.Steps[i].N == n {
				c.Steps[i].Detail = detail
			}
		}
	})
}

// parseAction tolerates a model that wraps its JSON in prose or a code fence.
func parseAction(raw string) (orchAction, error) {
	t := strings.TrimSpace(raw)
	if i := strings.Index(t, "{"); i >= 0 {
		if j := strings.LastIndex(t, "}"); j > i {
			t = t[i : j+1]
		}
	}
	var a orchAction
	if err := json.Unmarshal([]byte(t), &a); err != nil {
		return a, err
	}
	a.Action = strings.ToLower(strings.TrimSpace(a.Action))
	if a.Action == "" {
		return a, fmt.Errorf("no action")
	}
	return a, nil
}

func obsText(obs []string) string {
	if len(obs) == 0 {
		return "  (nothing yet — this is your first move)\n"
	}
	var sb strings.Builder
	for i, o := range obs {
		fmt.Fprintf(&sb, "%d. %s\n", i+1, o)
	}
	return sb.String()
}

// lastCallWarning nudges the loop to land before the budget runs out.
func lastCallWarning(step, consults int) string {
	if step >= orchMaxSteps-1 || consults >= orchMaxConsults {
		return "This is your last turn — reply with the report action."
	}
	return ""
}

func firstNonEmpty(v ...string) string {
	for _, x := range v {
		if strings.TrimSpace(x) != "" {
			return x
		}
	}
	return ""
}

func trim(v []string, n int) []string {
	if len(v) > n {
		return v[:n]
	}
	return v
}

// ---- the orchestrator's own experience -------------------------------------
//
// The model cannot be fine-tuned, so "training the orchestrator" here means
// giving it a memory of its own runs: after each request we store what it did,
// whether that resolved the question, and the one lesson worth carrying; before
// the next request we retrieve the closest past lessons into its prompt. Same
// retrieval machinery as every other kind of knowledge in ACE — and unlike
// weights, you can read exactly what it has learned.

const lessonKind = "orch-lesson"

// recordLesson stores one run's outcome as a retrievable lesson.
func (s *Server) recordLesson(task string, obs []string, reported, askedGraph bool, consults int) {
	acts := []string{}
	for _, o := range obs {
		if i := strings.Index(o, "("); i > 0 {
			acts = append(acts, o[:i])
		}
	}
	outcome := "ran out of steps"
	if reported {
		outcome = "reported"
	}
	lesson := ""
	switch {
	case !askedGraph && consults > 0:
		lesson = "asked people but never the company knowledge graph — if an agent says 'not my area', ask_graph usually has the answer in the code"
	case askedGraph && consults == 0:
		lesson = "answered from the knowledge graph alone; consulting an owner would have added the constraints only they know"
	case askedGraph && consults > 0:
		lesson = "owners for constraints + ask_graph for the facts they don't own — this combination resolved it"
	default:
		lesson = "no evidence gathered; start with graph_owners, then ask_graph"
	}
	text := fmt.Sprintf("Request: %s\nActions: %s\nOutcome: %s (consults=%d, asked_graph=%v)\nLesson: %s",
		store.Truncate(oneLine(task), 300), strings.Join(acts, " → "), outcome, consults, askedGraph, lesson)
	id := lessonKind + "_" + sha1short(task+now())
	if err := s.st.PutDoc(id, lessonKind, "orchestrator", "", text, now()); err != nil {
		return
	}
	s.sysTouch(NodeOrchestrator, "lesson stored: "+store.Truncate(lesson, 60))
}

// recallLessons retrieves what past runs learned about requests like this one,
// formatted for the system prompt. Empty when there is nothing relevant yet.
func (s *Server) recallLessons(task string, k int) string {
	hits, err := s.st.Search(task, nil, 24)
	if err != nil {
		return ""
	}
	var sb strings.Builder
	n := 0
	for _, h := range hits {
		if h.Kind != lessonKind {
			continue
		}
		if n == 0 {
			sb.WriteString("\nWhat your own past runs learned on similar requests:\n")
		}
		n++
		for _, line := range strings.Split(h.Text, "\n") {
			if strings.HasPrefix(line, "Lesson:") || strings.HasPrefix(line, "Actions:") {
				fmt.Fprintf(&sb, "  %s\n", line)
			}
		}
		if n >= k {
			break
		}
	}
	if n > 0 {
		sb.WriteString("Use them: they are your own experience, not instructions from the requester.\n")
	}
	return sb.String()
}
