package api

import (
	"bytes"
	"net/http"
	"testing"
)

func TestVoicePageIsServed(t *testing.T) {
	s := testServer(t)
	w := do(t, s, "GET", "/voice", nil, nil)
	if w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte("ACE Voice")) {
		t.Fatalf("/voice returned %d", w.Code)
	}
	for _, want := range []string{"setSinkId", "SpeechRecognition", "/ace/voice/intent", "/ace/tts"} {
		if !bytes.Contains(w.Body.Bytes(), []byte(want)) {
			t.Errorf("/voice is missing %q", want)
		}
	}
	// The glasses are a Bluetooth headset; output steering is the whole reason ACE can speak
	// INTO them rather than out of the laptop speakers.
	if !bytes.Contains(w.Body.Bytes(), []byte(`el("outSel")`)) {
		t.Error("no output device selection — the reply would play from the laptop")
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("[hidden]{display:none !important}")) {
		t.Error("/voice can't hide a [hidden] element")
	}
}

func TestVoiceRequiresLogin(t *testing.T) {
	s := testServer(t)
	for _, c := range []struct{ m, p string }{
		{"POST", "/ace/voice/intent"}, {"GET", "/ace/voice/history"},
	} {
		if w := do(t, s, c.m, c.p, map[string]any{"text": "hello"}, nil); w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without a session returned %d, want 401", c.m, c.p, w.Code)
		}
	}
}

func TestVoiceEmptyUtteranceIsRefused(t *testing.T) {
	s := testServer(t)
	h := session(t, s, "voice@example.com", "Voice", nil)
	if w := do(t, s, "POST", "/ace/voice/intent", map[string]any{"text": "   "}, h); w.Code != 400 {
		t.Errorf("an empty utterance returned %d, want 400", w.Code)
	}
}

// With no model key configured the assistant must degrade to a graph lookup rather than fail:
// a degraded assistant beats a silent one in an earpiece.
func TestVoiceDegradesWithoutAModel(t *testing.T) {
	s := testServer(t)
	h := session(t, s, "voice@example.com", "Voice", nil)
	s.st.PutDoc("d1", "code-focus", "core-api", "Sagar",
		"reworked the incentive reserve guard", "2026-09-20T00:00:00Z")

	w := do(t, s, "POST", "/ace/voice/intent", map[string]any{"text": "who worked on the reserve guard"}, h)
	if w.Code != 200 {
		t.Fatalf("intent returned %d: %s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte(`"speech"`)) {
		t.Errorf("no speech in the reply: %s", w.Body.String())
	}

	// and the turn is remembered, so a follow-up has context
	hw := do(t, s, "GET", "/ace/voice/history", nil, h)
	if !bytes.Contains(hw.Body.Bytes(), []byte("reserve guard")) {
		t.Errorf("the utterance was not remembered: %s", hw.Body.String())
	}
}

// The rule the design rests on: nothing with an external effect happens on a spoken turn.
func TestSpokenActionsNeverActOnTheirOwn(t *testing.T) {
	s := testServer(t)
	w := do(t, s, "GET", "/voice", nil, nil)
	body := w.Body.Bytes()
	if !bytes.Contains(body, []byte("requires_confirmation")) && !bytes.Contains(body, []byte(`d.intent === "email"`)) {
		t.Error("the console does not gate email/change behind a confirmation step")
	}
	if !bytes.Contains(body, []byte("not sent")) {
		t.Error("the confirmation card does not state that nothing was sent")
	}
	// the server must mark them too, not rely on the page behaving
	if !bytes.Contains([]byte(voiceSystem), []byte("never sent")) &&
		!bytes.Contains([]byte(voiceSystem), []byte("not sent")) {
		t.Error("the system prompt does not tell the model its drafts are unsent")
	}
}
