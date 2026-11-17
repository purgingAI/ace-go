package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"ace/internal/store"
)

// Voice: talk to ACE, out loud, through whatever headset you are wearing.
//
// ── What the glasses actually are, and are not ────────────────────────────────
// Meta Ray-Ban Gen 1 have no third-party SDK. Nothing can run on them, "Hey Meta"
// goes to Meta's own assistant, and there is no API to intercept it. Anyone claiming a
// Jarvis "integration" with them is describing something else.
//
// What they DO expose is Bluetooth HFP/A2DP: paired to the laptop they are simply a
// microphone and a pair of speakers. That is enough, and it is the whole design here —
// the browser captures from the glasses' mic, ACE answers, and the reply is played back
// to the glasses' speakers. No Meta API, nothing to reverse engineer, and it works
// identically with AirPods or any headset. The glasses are the audio path; ACE is the
// assistant.
//
// ── What this endpoint does ───────────────────────────────────────────────────
// The browser does speech-to-text and text-to-speech (both already available: Web Speech
// for capture, /ace/tts for the voice). This endpoint is the part that has to think:
// it takes a transcript and decides what was ASKED, then answers from the knowledge
// graph, drafts the email, or describes the change.
//
// ── The rule that shapes it ───────────────────────────────────────────────────
// Speech is a lossy channel. "Send it" heard through a noisy room is not consent to email
// somebody, so NOTHING with an external effect happens on a spoken turn alone. Asking is
// immediate; acting is always a proposal that comes back for confirmation. The intent
// carries `requires_confirmation` and the console will not act without a second,
// deliberate step.

type voiceTurn struct {
	Role string `json:"role"` // "you" | "ace"
	Text string `json:"text"`
	At   string `json:"at"`
}

var (
	voiceMu   sync.Mutex
	voiceHist = map[string][]voiceTurn{} // account email -> recent turns
)

const voiceHistoryDepth = 12

func rememberTurn(email, role, text string) []voiceTurn {
	voiceMu.Lock()
	defer voiceMu.Unlock()
	h := append(voiceHist[email], voiceTurn{Role: role, Text: text, At: time.Now().UTC().Format(time.RFC3339)})
	if len(h) > voiceHistoryDepth {
		h = h[len(h)-voiceHistoryDepth:]
	}
	voiceHist[email] = h
	out := make([]voiceTurn, len(h))
	copy(out, h)
	return out
}

func voiceContext(email string) string {
	voiceMu.Lock()
	defer voiceMu.Unlock()
	var b strings.Builder
	for _, t := range voiceHist[email] {
		fmt.Fprintf(&b, "%s: %s\n", t.Role, t.Text)
	}
	return b.String()
}

const voiceSystem = `You are ACE, answering out loud through someone's earpiece. You are their company's
knowledge system: you know who works on what, what shipped, what every module does.

Classify what they said and reply with ONE JSON object, nothing else:

{"intent":"ask","query":"<what to look up>","speech":"<what to say while looking it up, max 8 words>"}
  → a question about people, code, projects, decisions. The default.
{"intent":"email","to":"<name or address, or empty>","subject":"<subject>","body":"<full email>","speech":"<read the gist back, 1 sentence>"}
  → they want to write to someone. WRITE THE DRAFT. It is not sent; they confirm on screen.
{"intent":"change","target":"<what>","detail":"<what to change>","speech":"<read it back as a question>"}
  → they want something altered. Describe it precisely; it is never applied automatically.
{"intent":"chat","speech":"<your reply>"}
  → greeting, thanks, small talk, or something you can answer without a lookup.

Rules:
- Speech is HEARD, not read. No markdown, no lists, no URLs, no code. Say numbers as words
  where it reads better. Two or three sentences at most unless they asked for detail.
- Dictation is imperfect. If a name or instruction is ambiguous, ask ONE short question
  rather than guessing — you cannot un-send an email.
- Never claim you have done something. You draft and describe; they confirm.
- Warm, quick, dry. You are a colleague with a very good memory, not a butler.`

type voiceIntent struct {
	Intent  string `json:"intent"`
	Query   string `json:"query,omitempty"`
	To      string `json:"to,omitempty"`
	Subject string `json:"subject,omitempty"`
	Body    string `json:"body,omitempty"`
	Target  string `json:"target,omitempty"`
	Detail  string `json:"detail,omitempty"`
	Speech  string `json:"speech"`
}

func (s *Server) voiceUI(w http.ResponseWriter, r *http.Request) { servePage(w, voicePage) }

var voicePage = stampBuild(voiceHTML)

func (s *Server) voiceIntent(w http.ResponseWriter, r *http.Request) {
	acc, ok := s.palmGate(w, r)
	if !ok {
		return
	}
	var req struct {
		Text string `json:"text"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	said := strings.TrimSpace(req.Text)
	if said == "" {
		http.Error(w, "nothing was heard", 400)
		return
	}
	rememberTurn(acc.Email, "you", said)

	key := anthropicKey()
	if key == "" || Paused() {
		// No model: still useful. Treat everything as a question and let the graph answer,
		// rather than refusing — a degraded assistant beats a silent one.
		ans := s.voiceAnswer(acc, said)
		rememberTurn(acc.Email, "ace", ans)
		writeJSON(w, map[string]any{"intent": "ask", "speech": ans, "answer": ans, "degraded": true})
		return
	}

	prompt := fmt.Sprintf("Recent conversation:\n%s\nThey just said: %s\n\nYour JSON:",
		voiceContext(acc.Email), said)
	raw, _, err := claudeCall(key, agentModel(), voiceSystem,
		[]cacheBlock{{Text: voiceSystem, Cache: true}, {Text: prompt}}, 900)
	if err != nil {
		ans := s.voiceAnswer(acc, said)
		rememberTurn(acc.Email, "ace", ans)
		writeJSON(w, map[string]any{"intent": "ask", "speech": ans, "answer": ans, "degraded": true})
		return
	}

	var in voiceIntent
	if e := json.Unmarshal([]byte(extractJSON(raw)), &in); e != nil || in.Intent == "" {
		// The model didn't produce JSON. Its prose is still a fine spoken answer.
		spoken := strings.TrimSpace(raw)
		rememberTurn(acc.Email, "ace", spoken)
		writeJSON(w, map[string]any{"intent": "chat", "speech": spoken})
		return
	}

	out := map[string]any{"intent": in.Intent, "speech": in.Speech}
	switch in.Intent {
	case "ask":
		q := in.Query
		if q == "" {
			q = said
		}
		ans := s.voiceAnswer(acc, q)
		out["answer"] = ans
		out["speech"] = ans // the lookup IS the answer; the holding phrase is spoken separately
		rememberTurn(acc.Email, "ace", ans)
	case "email":
		out["to"], out["subject"], out["body"] = in.To, in.Subject, in.Body
		out["requires_confirmation"] = true
		rememberTurn(acc.Email, "ace", "drafted an email: "+in.Subject)
	case "change":
		out["target"], out["detail"] = in.Target, in.Detail
		out["requires_confirmation"] = true
		rememberTurn(acc.Email, "ace", "proposed a change: "+in.Detail)
	default:
		rememberTurn(acc.Email, "ace", in.Speech)
	}
	s.hop(KindAuto, acc.AgentID, NodeCore, "voice."+in.Intent, "", "", 1, said)
	writeJSON(w, out)
}

// voiceAnswer asks the knowledge graph and returns something meant to be HEARD.
func (s *Server) voiceAnswer(acc accountish, q string) string {
	hits, err := s.st.Search(q, nil, 6)
	if err != nil || len(hits) == 0 {
		return "I don't have anything on that in our records."
	}
	key := anthropicKey()
	if key == "" || Paused() {
		// Read the single best hit rather than nothing.
		return store.Truncate(oneLine(hits[0].Text), 260)
	}
	var b strings.Builder
	for i, h := range hits {
		fmt.Fprintf(&b, "[%d] (%s) %s\n", i+1, h.Person, store.Truncate(oneLine(h.Text), 420))
	}
	sys := `Answer from the company records below, to be spoken aloud through an earpiece.
Two or three sentences. No markdown, no lists, no URLs. Name the people involved. If the records
do not answer it, say so plainly rather than guessing.`
	raw, _, err := claudeCall(key, agentModel(), sys,
		[]cacheBlock{{Text: "Records:\n" + b.String(), Cache: true}, {Text: "Question: " + q}}, 500)
	if err != nil || strings.TrimSpace(raw) == "" {
		return store.Truncate(oneLine(hits[0].Text), 260)
	}
	return strings.TrimSpace(raw)
}

// voiceHistory lets the console restore the conversation after a reload.
func (s *Server) voiceHistory(w http.ResponseWriter, r *http.Request) {
	acc, ok := s.palmGate(w, r)
	if !ok {
		return
	}
	voiceMu.Lock()
	h := append([]voiceTurn(nil), voiceHist[acc.Email]...)
	voiceMu.Unlock()
	writeJSON(w, map[string]any{"turns": h, "tts": elevenKey() != ""})
}

// extractJSON pulls the first {...} out of a model reply that may be wrapped in prose or fences.
func extractJSON(s string) string {
	i, j := strings.Index(s, "{"), strings.LastIndex(s, "}")
	if i < 0 || j <= i {
		return s
	}
	return s[i : j+1]
}
