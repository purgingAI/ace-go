// Package amp is a faithful Go port of the AMP/1 protocol (Agent Message
// Protocol) used across the ACE family — the same envelope + canonical HMAC-
// SHA256 signing as ~/amp/app/protocol.py, so ACE's agent-to-agent messages are
// AMP/1-compatible. ACE uses a FRESH hub secret (its own trust anchor); it does
// NOT reuse AMP's database — only the wire protocol.
package amp

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"
)

const Version = "1"

// Signed fields, in the exact order AMP canonicalizes them (sorted at encode
// time). token+sig are NOT signed.
var signedKeys = []string{"amp", "id", "thread", "ts", "from", "to", "type", "intent", "body"}

// Envelope is an AMP/1 message.
type Envelope struct {
	AMP    string         `json:"amp"`
	ID     string         `json:"id"`
	Thread string         `json:"thread"`
	TS     string         `json:"ts"`
	From   string         `json:"from"`
	To     string         `json:"to"`
	Type   string         `json:"type"`   // REQUEST | RESPONSE | EVENT | ACK | ERROR
	Intent string         `json:"intent"` // e.g. chat.message
	Body   map[string]any `json:"body"`
	Sig    string         `json:"sig"`
}

func NowISO() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05Z")
}

// canonical produces the deterministic signing string: sorted keys, compact
// separators, and HTML escaping DISABLED (to match Python's json.dumps).
func canonical(e *Envelope) string {
	m := map[string]any{
		"amp": e.AMP, "id": e.ID, "thread": e.Thread, "ts": e.TS,
		"from": e.From, "to": e.To, "type": e.Type, "intent": e.Intent, "body": e.Body,
	}
	// only the signed keys (defensive; all already present)
	only := map[string]any{}
	for _, k := range signedKeys {
		only[k] = m[k]
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // match Python json.dumps (no < escaping)
	enc.Encode(only)         // Go sorts map keys; compact by default
	return string(bytes.TrimRight(buf.Bytes(), "\n"))
}

// Sign returns the hex HMAC-SHA256 of the canonical envelope under secret.
func Sign(e *Envelope, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(canonical(e)))
	return hex.EncodeToString(mac.Sum(nil))
}

// Verify checks the envelope's signature.
func Verify(e *Envelope, secret string) bool {
	return hmac.Equal([]byte(e.Sig), []byte(Sign(e, secret)))
}

// Make builds and signs an envelope.
func Make(from, to, typ, intent string, body map[string]any, id, thread, ts, secret string) *Envelope {
	if body == nil {
		body = map[string]any{}
	}
	e := &Envelope{
		AMP: Version, ID: id, Thread: thread, TS: ts,
		From: from, To: to, Type: typ, Intent: intent, Body: body,
	}
	e.Sig = Sign(e, secret)
	return e
}

// Sig8 is a short integrity hint (first 8 hex of the signature).
func (e *Envelope) Sig8() string {
	if len(e.Sig) < 8 {
		return e.Sig
	}
	return e.Sig[:8]
}
