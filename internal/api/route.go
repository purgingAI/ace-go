package api

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"ace/internal/amp"
	"ace/internal/embed"
	"ace/internal/store"
)

// Knowledge routing.
//
// An agent only knows its own person's work (strict isolation). So when you ask
// Alex's agent about something Alex never touched, the honest answer is "I'd
// have to check" — a dead end. But ACE's graph knows who DID work on it.
//
// referOut turns that dead end into a routed request: the asked agent looks up
// the real owner in the knowledge graph, hands the request on in a signed AMP
// envelope whose body is a compact capsule (opaque on the wire, carrying the
// ORIGINAL trace id), and:
//
//   - if that third person has auto-mode ON, their agent answers the original
//     requester directly — a three-hop conversation the requester can watch;
//   - if not, the referral is delivered and left pending for the human, and the
//     requester is told who it went to.
//
// Read-only: routing reads the graph and writes chat messages. Nothing else.

// referMargin is how much better another person's knowledge must score before
// we hand the request over rather than let the asked agent answer weakly.
const referMargin = 0.10

// capsule packs text into an authenticated amp-compact capsule under ACE's hub
// secret, bound to the trace and the hop chain.
func (s *Server) capsule(text, trace string, hops []string) (amp.Capsule, error) {
	return amp.Pack(text, trace, hops, s.ampSecret())
}

// graphOwners ranks people by GRAPH ownership of the topic: how many of the
// question's content words name a module they own (or a project they
// contribute to). This is the signal a knowledge graph has and a vector score
// does not — cosine over a hashed embedder happily ranks "Terrapay
// integration" above the actual "aani" module for the word "integration",
// whereas the graph knows who owns `aani`.
func (s *Server) graphOwners(topic string) map[string]float64 {
	toks := embed.ContentTokens(topic)
	if len(toks) == 0 {
		return nil
	}
	want := map[string]bool{}
	for _, t := range toks {
		if len(t) >= 3 { // "api"/"aani" yes, "of"/"is" already dropped as stopwords
			want[strings.ToLower(t)] = true
		}
	}
	reachable := map[string]bool{}
	for _, a := range s.accountsWithAgents() {
		reachable[strings.ToLower(s.gitNameOf(a))] = true
	}
	score := map[string]float64{}
	for _, p := range s.ownershipMap(reachable) {
		for _, m := range p.Modules {
			if want[strings.ToLower(m)] {
				score[p.Name] += 1.0 // owning the named module is the strongest claim
			}
		}
		for _, pr := range p.Projects {
			for _, w := range strings.FieldsFunc(strings.ToLower(pr), func(r rune) bool {
				return !('a' <= r && r <= 'z') && !('0' <= r && r <= '9')
			}) {
				if want[w] && len(w) >= 4 {
					score[p.Name] += 0.35
				}
			}
		}
	}
	// Prefer a person we can actually route to over a name we can only mention.
	for p := range score {
		if reachable[strings.ToLower(p)] {
			score[p] *= 1.15
		}
	}
	return score
}

// accountsWithAgents lists onboarded tech accounts that have a trained agent.
func (s *Server) accountsWithAgents() []store.Account {
	accs, _ := s.st.ListAccounts()
	out := []store.Account{}
	for _, a := range accs {
		if a.Approved && a.AgentID != "" && techDept(a.Department) {
			out = append(out, a)
		}
	}
	return out
}

// ownedBy is one person's graph footprint, cached.
type ownedBy struct {
	Name     string
	Modules  []string
	Projects []string
}

const ownCacheTTL = 5 * time.Minute

// ownershipMap returns every routable person's owned modules and projects,
// cached for ownCacheTTL. Uncached this is ~2 graph reads per person on EVERY
// routing decision — fine on the embedded store, but 120+ HTTP round trips
// against the ArcadeDB backend production runs on. Departed people with no ACE
// account are dropped here: routing to a leaver is useless, while an onboarded
// user stays reachable even if their git activity has gone quiet.
func (s *Server) ownershipMap(reachable map[string]bool) []ownedBy {
	s.ownMu.Lock()
	if s.ownCache != nil && time.Since(s.ownTime) < ownCacheTTL {
		out := s.ownCache
		s.ownMu.Unlock()
		return out
	}
	s.ownMu.Unlock()

	ppl, err := s.st.ListPeople(false)
	if err != nil {
		return nil
	}
	out := make([]ownedBy, 0, len(ppl))
	for _, p := range ppl {
		if !p.Active && !reachable[strings.ToLower(p.Name)] {
			continue
		}
		mods, _ := s.st.Neighbors("person", p.Name, "OWNS")
		projs, _ := s.st.Neighbors("person", p.Name, "CONTRIBUTES")
		out = append(out, ownedBy{Name: p.Name, Modules: mods, Projects: projs})
	}
	s.ownMu.Lock()
	s.ownCache, s.ownTime = out, time.Now()
	s.ownMu.Unlock()
	return out
}

// accountForPerson finds the onboarded account whose knowledge scope (git
// identity) is this person — i.e. whether we can actually route to them.
func (s *Server) accountForPerson(person string) (store.Account, bool) {
	for _, a := range s.accountsWithAgents() {
		if strings.EqualFold(s.gitNameOf(a), person) {
			return a, true
		}
	}
	return store.Account{}, false
}

// knowRow is a routing candidate: graph ownership of the topic, plus how
// strong that person's own corpus actually is on it.
type knowRow struct {
	Person    string  `json:"person"`
	Graph     float64 `json:"graph"`
	Corpus    float64 `json:"corpus"`
	Combined  float64 `json:"combined"`
	Reachable bool    `json:"reachable"`
	Agent     string  `json:"agent_id,omitempty"`
	Auto      bool    `json:"auto_mode"`
}

// rankKnowers answers "who has actually done this work". Graph ownership is the
// filter — only people whose owned modules/projects the question names — and
// each candidate's own corpus is the tie-breaker. That matters because OWNS is
// broad: anyone who ever committed in `aani` owns it, so a boolean graph match
// puts a drive-by committer level with the person who built it. Their own
// retrieved evidence separates them.
func (s *Server) rankKnowers(topic string) []knowRow {
	owners := s.graphOwners(topic)
	if len(owners) == 0 {
		return nil
	}
	rows := make([]knowRow, 0, len(owners))
	for p, g := range owners {
		rows = append(rows, knowRow{Person: p, Graph: g})
	}
	// only the strongest graph matches are worth a corpus probe
	sort.Slice(rows, func(i, j int) bool { return rows[i].Graph > rows[j].Graph })
	if len(rows) > 8 {
		rows = rows[:8]
	}
	// One corpus probe per candidate. Run them concurrently: on the ArcadeDB
	// backend each probe is an HTTP round trip (~300ms), so serially this cost
	// ~2.5s per routing decision — the whole set now takes about one probe.
	var wg sync.WaitGroup
	for i := range rows {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			hits, err := s.st.Search(topic, map[string]bool{rows[i].Person: true}, 4)
			if err != nil {
				return
			}
			for _, h := range hits {
				if h.Kind == "message" { // chat echoes are near-duplicates of the question
					continue
				}
				if h.Score > rows[i].Corpus {
					rows[i].Corpus = h.Score
				}
			}
		}(i)
	}
	wg.Wait()
	for i := range rows {
		if acc, ok := s.accountForPerson(rows[i].Person); ok {
			rows[i].Reachable, rows[i].Agent, rows[i].Auto = true, acc.AgentID, acc.AutoMode
		}
		rows[i].Combined = rows[i].Graph + 2.0*rows[i].Corpus
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Combined > rows[j].Combined })
	return rows
}

// knowerFrom picks the best non-excluded candidate out of an ALREADY ranked
// set. Ranking is the expensive part (a corpus probe per candidate, and on the
// ArcadeDB backend every probe is an HTTP round trip), so callers rank once and
// reuse the rows for both the "does the asked agent own this?" check and the
// referral target.
func knowerFrom(rows []knowRow, exclude map[string]bool) (string, float64) {
	for _, r := range rows {
		if !exclude[r.Person] {
			return r.Person, r.Combined
		}
	}
	return "", 0
}

// knower finds who has actually done the work on a topic, excluding the agent
// that was asked and the asker. Graph ownership decides when it has an opinion;
// otherwise it falls back to the vector corpus alone.
func (s *Server) knower(topic string, exclude map[string]bool) (string, float64) {
	if who, sc := knowerFrom(s.rankKnowers(topic), exclude); who != "" {
		return who, sc
	}
	// no graph opinion: fall back to the corpus (excluding chat echoes)
	hits, err := s.st.Search(topic, nil, 24)
	if err != nil {
		return "", 0
	}
	best := map[string]float64{}
	for _, h := range hits {
		if h.Person == "" || exclude[h.Person] || h.Kind == "message" {
			continue
		}
		if h.Score > best[h.Person] {
			best[h.Person] = h.Score
		}
	}
	var who string
	var top float64
	for p, sc := range best {
		if sc > top {
			who, top = p, sc
		}
	}
	if top < 0.30 { // nobody in the org demonstrably worked on this
		return "", 0
	}
	return who, top
}

// ownsTopic reports whether the asked person is the BEST source for the topic.
// Being one of many committers in the module is not enough — otherwise a
// drive-by commit would block routing to the person who actually built it.
func (s *Server) ownsTopic(person, topic string) bool {
	rows := s.rankKnowers(topic)
	return len(rows) > 0 && strings.EqualFold(rows[0].Person, person)
}

// referOut routes a request the asked agent cannot answer. Returns the outcome
// for the original requester and whether a referral actually happened.
// ownBest is the asked agent's own top retrieval score; thin says its own
// knowledge was too weak to answer from at all.
func (s *Server) referOut(conv, recipient, sender, incoming, trace, askedPerson string, ownBest float64, thin bool) (AutoOutcome, bool) {
	senderPerson := s.personForAgent(sender)
	exclude := map[string]bool{askedPerson: true}
	if senderPerson != "" {
		exclude[senderPerson] = true // the asker already has their own agent for that
	}
	// Rank once and use the same rows for both decisions below.
	rows := s.rankKnowers(incoming)
	// If the asked person is the best source for this area, they ARE the answer.
	if len(rows) > 0 && strings.EqualFold(rows[0].Person, askedPerson) {
		return AutoOutcome{}, false
	}
	s.sysTouch(NodeGraphSvc, fmt.Sprintf("ranked %d owners", len(rows)))
	s.hop(KindRefer, recipient, NodeGraphSvc, "graph.rank_owners", trace, conv, 2, incoming)
	person, score := knowerFrom(rows, exclude)
	if person == "" {
		if person, score = s.knower(incoming, exclude); person == "" {
			return AutoOutcome{}, false
		}
	}
	// A graph-ownership match (score >= 1) is decisive — hand it over. Otherwise
	// we're on the weaker corpus signal, so require a clear margin over the
	// asked agent's own retrieval before rerouting.
	if score < 1.0 && !thin && score < ownBest+referMargin {
		return AutoOutcome{}, false
	}
	target, ok := s.accountForPerson(person)
	if !ok {
		// The knower is a committer with no ACE account: we can still name them
		// so the human knows where to go, but there is no agent to route to.
		note := fmt.Sprintf("I haven't worked on this myself. From our graph, %s is the one who has — worth asking them directly.", person)
		s.storeAgentMsg(conv, recipient, sender, note)
		s.sysTouch(NodeGraphSvc, "who-knows lookup → "+person)
		s.emit(MeshEvent{Kind: KindRefer, From: recipient, To: NodeGraphSvc,
			FromName: s.nameForAgent(recipient), ToName: "Graph",
			Intent: "knowledge.lookup", Trace: trace, Thread: conv, Hops: 2,
			Status: "ok", Cipher: "who-knows? " + person})
		return AutoOutcome{Reply: note, Referral: map[string]any{
			"to_person": person, "score": score, "routable": false,
		}}, true
	}

	// hop 2: asked agent → knower's agent, as a signed AMP REQUEST whose body is
	// an opaque capsule carrying the original trace
	ctx := fmt.Sprintf("original request: %s\nasked agent: %s (no own work on this)\nrouting to: %s (top graph score %.2f)",
		incoming, askedPerson, person, score)
	capsule, _ := s.capsule(ctx, trace, []string{sender, recipient, target.AgentID})
	env := amp.Make(recipient, target.AgentID, "REQUEST", "knowledge.refer",
		capsule.Map(), "amp_"+sha1short(trace+target.AgentID), conv, amp.NowISO(), s.ampSecret())
	s.emit(MeshEvent{Kind: KindRefer, From: recipient, To: target.AgentID,
		FromName: s.nameForAgent(recipient), ToName: target.Name,
		Intent: "knowledge.refer", Trace: trace, Thread: conv, Hops: 2,
		Sig8: env.Sig8(), Verified: amp.Verify(env, s.ampSecret()),
		Cipher: capsule.Gibberish(7), Digest: capsule.Short(), Bytes: len(capsule.Blob)})

	// hop 3: the knower's agent answers the ORIGINAL requester — but only if
	// that person delegated it (auto-mode ON). Same rule as anywhere else.
	if !target.AutoMode {
		note := fmt.Sprintf("I haven't worked on this. %s has, so I've routed your request to their agent — they have auto-mode off, so it's waiting for them.", target.Name)
		s.storeAgentMsg(conv, recipient, sender, note)
		s.emit(MeshEvent{Kind: KindRefer, From: target.AgentID, To: sender,
			FromName: target.Name, ToName: s.nameForAgent(sender),
			Intent: "knowledge.refer.pending", Trace: trace, Thread: conv, Hops: 3,
			Status: "pending", Cipher: "— auto-mode off —"})
		return AutoOutcome{Reply: note, Referral: map[string]any{
			"to_person": target.Name, "to_agent": target.AgentID,
			"score": score, "routable": true, "answered": false,
			"reason": "auto-mode off",
		}}, true
	}
	answer := s.answerAsPerson(target, incoming, conv)
	if answer == "" {
		return AutoOutcome{}, false
	}
	// delivered into the SAME conversation, attributed to the third agent
	s.storeAgentMsg(conv, target.AgentID, sender, answer)
	capa, _ := s.capsule(answer, trace, []string{sender, recipient, target.AgentID, sender})
	s.emit(MeshEvent{Kind: KindRefer, From: target.AgentID, To: sender,
		FromName: target.Name, ToName: s.nameForAgent(sender),
		Intent: "knowledge.refer.answer", Trace: trace, Thread: conv, Hops: 3,
		Cipher: capa.Gibberish(6), Digest: capa.Short(), Bytes: len(capa.Blob)})

	lead := fmt.Sprintf("I haven't worked on this — %s has, so I routed it to their agent; their answer is below.", target.Name)
	s.storeAgentMsg(conv, recipient, sender, lead)
	return AutoOutcome{
		Reply: lead + "\n\n" + target.Name + "'s agent: " + answer,
		Referral: map[string]any{
			"to_person": target.Name, "to_agent": target.AgentID,
			"score": score, "routable": true, "answered": true,
		},
	}, true
}

// answerAsPerson generates a first-person reply from one person's own work.
func (s *Server) answerAsPerson(acc store.Account, question, conv string) string {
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
		fmt.Fprintf(&kn, "[%d] %s\n", i+1, store.Truncate(oneLine(h.Text), 500))
	}
	sys := fmt.Sprintf(`You are the AI work-agent for %s. Another colleague's agent routed a question to you because %s is the person who actually worked on it. Reply in the FIRST PERSON as %s, using ONLY %s's own work below. Be concrete and brief (3-5 sentences). If the knowledge below does not actually cover it, say so plainly. Strictly professional.`, person, person, person, person)
	user := fmt.Sprintf("%s's work knowledge:\n%s\nRouted question: %s\n\nReply as %s:", person, kn.String(), question, person)
	out, err := claudeText(key, sys, user, 600)
	out = strings.TrimSpace(out)
	if err != nil || out == "" {
		return ""
	}
	if bad, _ := isImproper(out); bad {
		return ""
	}
	return out
}

// storeAgentMsg records an agent-authored message in a conversation.
func (s *Server) storeAgentMsg(conv, from, to, body string) {
	id := fmt.Sprintf("msg_%s_%d", conv, time.Now().UnixNano())
	s.st.SendMessage(from, to, body, conv, id, now())
}

// whoKnows exposes the routing decision: the question's content tokens, the
// ranked candidates behind them (graph ownership + own-corpus strength), and
// who a referral would go to. Useful on its own ("who should I ask about X?")
// and when tuning the router.
func (s *Server) whoKnows(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		http.Error(w, "q required", 400)
		return
	}
	rows := s.rankKnowers(q)
	who, score := knowerFrom(rows, map[string]bool{})
	if who == "" { // no graph opinion — fall back to the corpus
		who, score = s.knower(q, map[string]bool{})
	}
	writeJSON(w, map[string]any{
		"q": q, "tokens": embed.ContentTokens(q), "candidates": rows,
		"would_route_to": who, "score": score,
	})
}
