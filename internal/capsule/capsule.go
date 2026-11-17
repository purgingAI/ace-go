// Package capsule packages one agent's knowledge on a topic so another agent can carry it away.
//
// Where the content comes from, in ACE's own store:
//
//	own-work   docs of kind code-focus  — what that person actually did
//	memory     docs of kind agent-mem   — what their agent was trained to know about them
//	module     docs of kind module      — summaries of modules that person OWNS
//	note       docs of kind note        — institutional write-ups (org-wide, not personal)
//
// The integrity rule that shapes the whole package: a capsule applied to the RECEIVER must never
// become the receiver's own work. The store's Search deliberately scopes an agent to its own
// person's docs so "an agent can never answer from another person's — or shared — work", and
// writing a sender's commits under the receiver's name would quietly break exactly that: their
// agent would start saying "I did this" about somebody else's work.
//
// So Apply writes every section as kind "handoff", carrying the origin person in the doc's ref
// and a provenance line in its text. The agent loop excludes that kind from own_work and reads it
// through a separate action that is required to attribute it. Received knowledge is usable
// without being claimable.
package capsule

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"ace/internal/store"
)

// Knowledge is the slice of the knowledge store this package touches.
//
// A narrow interface rather than store.Store: this package reads three kinds of document and
// writes one, and naming that is both honest about its reach and the only way it can be tested
// without standing up a whole graph. store.Store satisfies it as-is.
type Knowledge interface {
	Search(query string, people map[string]bool, k int) ([]store.Hit, error)
	Neighbors(kind, name, rel string) ([]string, error)
	PutDoc(id, kind, ref, person, text, ts string) error
}

// Kind is the doc kind applied sections are written under. Nothing else in ACE writes this kind,
// so "knowledge this person was handed" is always separable from "knowledge this person built".
const Kind = "handoff"

// Section is one piece of transferred knowledge.
type Section struct {
	Kind string `json:"kind"` // own-work | memory | module | note
	Ref  string `json:"ref"`
	Text string `json:"text"`
	TS   string `json:"ts,omitempty"`
}

// Capsule is what travels on the palm.
type Capsule struct {
	ID       string    `json:"id"`
	Topic    string    `json:"topic"`
	Owner    string    `json:"owner"` // the sending person (git identity), not the ACE email
	Created  string    `json:"created"`
	Sections []Section `json:"sections"`
	Digest   string    `json:"digest"`
}

// perKind caps how much of each kind a capsule carries. A capsule is a hand-off of what matters
// on one topic, not a clone of a person: unbounded, it would be dominated by whichever kind the
// store happens to hold most of.
const perKind = 6

// Build gathers what `owner` knows about `topic`.
//
// A capsule with no sections is a legitimate outcome — the person may simply not have worked on
// that topic — and is returned as such rather than as an error, so the caller can tell the user
// "there is nothing of yours on that" instead of "the transfer failed".
func Build(st Knowledge, owner, topic string, now time.Time) (Capsule, error) {
	topic = strings.TrimSpace(topic)
	if topic == "" {
		return Capsule{}, fmt.Errorf("topic required")
	}
	if strings.TrimSpace(owner) == "" {
		return Capsule{}, fmt.Errorf("owner required: a capsule has to come from somebody")
	}

	c := Capsule{Topic: topic, Owner: owner, Created: now.UTC().Format(time.RFC3339)}

	// the sender's own work and their agent's trained memory, scoped strictly to them
	mine, err := st.Search(topic, map[string]bool{owner: true}, 40)
	if err != nil {
		return Capsule{}, err
	}
	took := map[string]int{}
	for _, h := range mine {
		var kind string
		switch h.Kind {
		case "code-focus":
			kind = "own-work"
		case "agent-mem":
			kind = "memory"
		default:
			continue // messages, lessons and anything else stay put
		}
		if took[kind] >= perKind {
			continue
		}
		took[kind]++
		c.Sections = append(c.Sections, Section{Kind: kind, Ref: h.Ref, Text: h.Text, TS: h.TS})
	}

	// module summaries for modules this person owns, and org-wide notes
	org, err := st.Search(topic, nil, 60)
	if err != nil {
		return Capsule{}, err
	}
	owned := map[string]bool{}
	if mods, err := st.Neighbors("person", owner, "OWNS"); err == nil {
		for _, m := range mods {
			owned[m] = true
		}
	}
	for _, h := range org {
		switch h.Kind {
		case "module":
			// Only modules this person OWNS. Every module summary in the company would match a
			// broad topic, and a capsule full of code nobody in the exchange has touched is noise
			// wearing the shape of knowledge.
			if !owned[h.Ref] || took["module"] >= perKind {
				continue
			}
			took["module"]++
			c.Sections = append(c.Sections, Section{Kind: "module", Ref: h.Ref, Text: h.Text, TS: h.TS})
		case "note":
			if took["note"] >= perKind {
				continue
			}
			took["note"]++
			c.Sections = append(c.Sections, Section{Kind: "note", Ref: h.Ref, Text: h.Text, TS: h.TS})
		}
	}

	return Seal(c), nil
}

// Seal stamps a capsule with the content hash of its sections and the id derived from it.
//
// Exported because a capsule is also assembled by hand — in tests, and by anything that builds
// one from a source other than the knowledge store. Leaving the hashing private would mean each
// of those reimplementing it, and a digest computed two slightly different ways is a capsule that
// reports tampering for no reason.
func Seal(c Capsule) Capsule {
	c.Digest = digest(c.Sections)
	c.ID = "cap_" + c.Digest[:12]
	return c
}

// digest is a content hash over the sections, order-independent.
//
// Order-independent on purpose: two stores can return the same knowledge in a different order,
// and a digest that changed with ordering would report tampering where there was none.
func digest(sections []Section) string {
	lines := make([]string, 0, len(sections))
	for _, s := range sections {
		lines = append(lines, s.Kind+"\x00"+s.Ref+"\x00"+s.Text)
	}
	sort.Strings(lines)
	h := sha256.Sum256([]byte(strings.Join(lines, "\x1e")))
	return hex.EncodeToString(h[:])
}

// VerifyIntegrity recomputes the digest over the payload.
//
// This is NOT the same check as verifying the envelope signature. The signature covers the
// manifest — who grabbed what, when — so a capsule whose sections were edited in transit still
// carries a perfectly valid signature. Only recomputing the content hash catches that, which is
// why both are checked before anything is written into the receiver.
func VerifyIntegrity(c Capsule) error {
	if c.Digest == "" {
		return fmt.Errorf("capsule carries no digest")
	}
	if got := digest(c.Sections); got != c.Digest {
		return fmt.Errorf("capsule contents do not match its digest (%s vs %s): altered in transit",
			got[:12], c.Digest[:12])
	}
	return nil
}

// Applied reports what landing a capsule changed.
type Applied struct {
	Added   int      `json:"added"`
	Skipped int      `json:"skipped"`
	Refs    []string `json:"refs,omitempty"`
}

// Apply writes a capsule's sections into the receiver's knowledge.
//
// Idempotent by construction: the doc id is derived from the capsule digest, the section's origin
// and its ref, so re-applying the same capsule to the same receiver rewrites the same rows instead
// of multiplying them. Deduplication is scoped to the RECEIVER — in the Python original it was
// global, and because both agents shared one database the receiver got nothing at all when the
// sender already held the knowledge, which is the entire point of a transfer.
func Apply(st Knowledge, c Capsule, receiver string, now time.Time) (Applied, error) {
	if strings.TrimSpace(receiver) == "" {
		return Applied{}, fmt.Errorf("receiver required")
	}
	if err := VerifyIntegrity(c); err != nil {
		return Applied{}, err
	}
	if receiver == c.Owner {
		return Applied{}, fmt.Errorf("%s already owns this knowledge: a capsule has to cross between people", receiver)
	}
	ts := now.UTC().Format(time.RFC3339)
	var out Applied
	for i, s := range c.Sections {
		id := fmt.Sprintf("handoff:%s:%s:%d", c.Digest[:12], slug(receiver), i)
		// Provenance in the text itself, not only in a column: whatever reads this doc later —
		// the agent loop, a search result, a human — sees whose work it is without having to
		// know the schema.
		text := fmt.Sprintf("[handed over by %s on %s — their work, on %q]\n%s",
			c.Owner, ts[:10], c.Topic, s.Text)
		ref := fmt.Sprintf("%s|from:%s|%s", s.Kind, c.Owner, s.Ref)
		if err := st.PutDoc(id, Kind, ref, receiver, text, ts); err != nil {
			return out, err
		}
		out.Added++
		out.Refs = append(out.Refs, s.Ref)
	}
	return out, nil
}

func slug(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// JSON is the wire form, used for the signed envelope and for storage while in flight.
func (c Capsule) JSON() []byte {
	b, _ := json.Marshal(c)
	return b
}

// Summary is what a UI shows without unpacking everything.
func (c Capsule) Summary() map[string]any {
	byKind := map[string]int{}
	for _, s := range c.Sections {
		byKind[s.Kind]++
	}
	return map[string]any{"id": c.ID, "topic": c.Topic, "owner": c.Owner,
		"sections": len(c.Sections), "by_kind": byKind, "digest": c.Digest[:12]}
}
