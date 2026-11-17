package api

import (
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"net/http"

	"ace/internal/amp"
)

// AMP/1 integration: agent-to-agent messages are wrapped in signed AMP
// envelopes (HMAC-SHA256), the same wire protocol as ~/amp. ACE is the hub /
// trust anchor with its OWN fresh secret (persisted in meta), not AMP's DB.

// ampSecret returns ACE's hub signing secret, generating + persisting it once.
func (s *Server) ampSecret() string {
	sec := s.st.GetMeta("amp_secret")
	if sec == "" {
		b := make([]byte, 32)
		rand.Read(b)
		sec = hex.EncodeToString(b)
		s.st.SetMeta("amp_secret", sec)
	}
	return sec
}

func sha1short(s string) string {
	h := sha1.Sum([]byte(s))
	return hex.EncodeToString(h[:])[:10]
}

// ampEnvelope builds + signs an AMP/1 envelope for a chat message and returns a
// JSON-friendly view (including the short sig + verify result).
func (s *Server) ampEnvelope(from, to, typ, intent, id, thread, ts, text string) map[string]any {
	sec := s.ampSecret()
	env := amp.Make(from, to, typ, intent, map[string]any{"text": text}, id, thread, ts, sec)
	return map[string]any{
		"amp": amp.Version, "id": env.ID, "thread": env.Thread, "ts": env.TS,
		"from": env.From, "to": env.To, "type": env.Type, "intent": env.Intent,
		"sig": env.Sig, "sig8": env.Sig8(), "verified": amp.Verify(env, sec),
	}
}

// ampInfo advertises the protocol ACE agents speak.
func (s *Server) ampInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{
		"protocol": "AMP/1", "algo": "HMAC-SHA256", "canonical": "sorted-compact-json",
		"signed_fields":       []string{"amp", "id", "thread", "ts", "from", "to", "type", "intent", "body"},
		"hub_key_fingerprint": sha1short(s.ampSecret()),
	})
}
