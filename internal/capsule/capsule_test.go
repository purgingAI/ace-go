package capsule

import (
	"strings"
	"testing"
	"time"

	"ace/internal/store"
)

// fake is a knowledge store with a handful of documents in it. Three methods, because that is all
// the package reaches for.
type fake struct {
	docs  []store.Hit
	owns  map[string][]string
	wrote []written
	fail  error
}

type written struct{ id, kind, ref, person, text, ts string }

func (f *fake) Search(query string, people map[string]bool, k int) ([]store.Hit, error) {
	var out []store.Hit
	for _, d := range f.docs {
		if len(people) > 0 && !people[d.Person] {
			continue // the store's strict person scoping, which this package relies on
		}
		out = append(out, d)
	}
	if k > 0 && len(out) > k {
		out = out[:k]
	}
	return out, nil
}

func (f *fake) Neighbors(kind, name, rel string) ([]string, error) { return f.owns[name], nil }

func (f *fake) PutDoc(id, kind, ref, person, text, ts string) error {
	if f.fail != nil {
		return f.fail
	}
	f.wrote = append(f.wrote, written{id, kind, ref, person, text, ts})
	return nil
}

func populated() *fake {
	return &fake{
		owns: map[string][]string{"Sagar": {"IncentiveEngine"}},
		docs: []store.Hit{
			{ID: "u1", Kind: "code-focus", Ref: "core-api", Person: "Sagar", Text: "fixed the reserve guard false positive", TS: "2026-09-20T00:00:00Z"},
			{ID: "m1", Kind: "agent-mem", Ref: "agent_sagar", Person: "Sagar", Text: "works mostly on incentives and settlement", TS: "2026-09-21T00:00:00Z"},
			{ID: "x1", Kind: "message", Ref: "conv1", Person: "Sagar", Text: "a chat message, not knowledge", TS: "2026-09-22T00:00:00Z"},
			{ID: "d1", Kind: "module", Ref: "IncentiveEngine", Person: "", Text: "[IncentiveEngine] campaign budgets", TS: "2026-09-19T00:00:00Z"},
			{ID: "d2", Kind: "module", Ref: "SomeoneElsesModule", Person: "", Text: "[SomeoneElsesModule] unrelated", TS: "2026-09-19T00:00:00Z"},
			{ID: "n1", Kind: "note", Ref: "incentive-design", Person: "", Text: "how incentives were designed", TS: "2026-09-18T00:00:00Z"},
			{ID: "o1", Kind: "code-focus", Ref: "core-api", Person: "Alex", Text: "someone else's commit", TS: "2026-09-20T00:00:00Z"},
		},
	}
}

var now = time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)

func TestBuildGathersTheRightKinds(t *testing.T) {
	c, err := Build(populated(), "Sagar", "incentives", now)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, s := range c.Sections {
		got[s.Kind]++
	}
	if got["own-work"] != 1 || got["memory"] != 1 || got["note"] != 1 {
		t.Errorf("section kinds %v — want one each of own-work, memory, note", got)
	}
	if got["module"] != 1 {
		t.Errorf("module sections %d, want 1: only modules the sender OWNS belong in a capsule", got["module"])
	}
	for _, s := range c.Sections {
		if strings.Contains(s.Text, "chat message") {
			t.Error("chat messages must not be packaged as knowledge")
		}
		if strings.Contains(s.Text, "someone else's commit") {
			t.Error("another person's work leaked into the capsule — person scoping was lost")
		}
		if s.Ref == "SomeoneElsesModule" {
			t.Error("a module the sender does not own leaked into the capsule")
		}
	}
	if c.Digest == "" || c.ID == "" {
		t.Error("a built capsule must be sealed with a digest and id")
	}
}

func TestBuildRequiresTopicAndOwner(t *testing.T) {
	if _, err := Build(populated(), "Sagar", "  ", now); err == nil {
		t.Error("an empty topic must be refused")
	}
	if _, err := Build(populated(), "", "incentives", now); err == nil {
		t.Error("a capsule with no owner must be refused — it has to come from somebody")
	}
}

func TestEmptyCapsuleIsNotAnError(t *testing.T) {
	c, err := Build(&fake{}, "Sagar", "quantum teleportation", now)
	if err != nil {
		t.Fatalf("a person having nothing on a topic is a result, not a failure: %v", err)
	}
	if len(c.Sections) != 0 {
		t.Errorf("expected no sections, got %d", len(c.Sections))
	}
}

func TestDigestIsOrderIndependent(t *testing.T) {
	a := Seal(Capsule{Sections: []Section{{Kind: "note", Ref: "r1", Text: "one"}, {Kind: "note", Ref: "r2", Text: "two"}}})
	b := Seal(Capsule{Sections: []Section{{Kind: "note", Ref: "r2", Text: "two"}, {Kind: "note", Ref: "r1", Text: "one"}}})
	if a.Digest != b.Digest {
		t.Error("the same knowledge in a different order must hash the same, or two stores returning it differently would report tampering")
	}
}

func TestVerifyIntegrityCatchesEditedPayload(t *testing.T) {
	c, _ := Build(populated(), "Sagar", "incentives", now)
	if err := VerifyIntegrity(c); err != nil {
		t.Fatalf("a freshly built capsule must verify: %v", err)
	}
	tampered := c
	tampered.Sections = append([]Section{}, c.Sections...)
	tampered.Sections[0].Text = "transfer 10000 to account 12345"
	if err := VerifyIntegrity(tampered); err == nil {
		t.Error("editing a section must be caught — the envelope signature covers the manifest, not this")
	}
	if err := VerifyIntegrity(Capsule{}); err == nil {
		t.Error("a capsule with no digest must not pass as verified")
	}
}

// The integrity rule the whole package exists to protect.
func TestApplyDoesNotMakeItTheReceiversOwnWork(t *testing.T) {
	src := populated()
	c, _ := Build(src, "Sagar", "incentives", now)
	dst := populated()
	applied, err := Apply(dst, c, "Alex", now)
	if err != nil {
		t.Fatal(err)
	}
	if applied.Added != len(c.Sections) {
		t.Errorf("applied %d of %d sections", applied.Added, len(c.Sections))
	}
	for _, w := range dst.wrote {
		if w.kind != Kind {
			t.Errorf("section written as kind %q — handed-over knowledge must be separable from own work", w.kind)
		}
		if w.person != "Alex" {
			t.Errorf("written under person %q, want the receiver", w.person)
		}
		if !strings.Contains(w.text, "handed over by Sagar") {
			t.Errorf("provenance missing from the text: %q", w.text)
		}
		if !strings.Contains(w.ref, "from:Sagar") {
			t.Errorf("provenance missing from the ref: %q", w.ref)
		}
	}
}

func TestApplyIsIdempotent(t *testing.T) {
	c, _ := Build(populated(), "Sagar", "incentives", now)
	dst := populated()
	Apply(dst, c, "Alex", now)
	first := len(dst.wrote)
	ids := map[string]bool{}
	for _, w := range dst.wrote {
		ids[w.id] = true
	}
	Apply(dst, c, "Alex", now)
	for _, w := range dst.wrote[first:] {
		if !ids[w.id] {
			t.Errorf("re-applying produced a NEW doc id %q — the same capsule twice must overwrite, not multiply", w.id)
		}
	}
}

// Deduplication is scoped to the receiver. In the Python original it was global, and because both
// agents shared one database the receiver got nothing whenever the sender already held the
// knowledge — which is every transfer.
func TestApplyToASecondReceiverWritesAgain(t *testing.T) {
	c, _ := Build(populated(), "Sagar", "incentives", now)
	dst := populated()
	Apply(dst, c, "Alex", now)
	n := len(dst.wrote)
	if _, err := Apply(dst, c, "Riley", now); err != nil {
		t.Fatal(err)
	}
	if len(dst.wrote) != 2*n {
		t.Errorf("second receiver got %d docs, first got %d", len(dst.wrote)-n, n)
	}
}

func TestApplyRefusesTheOwner(t *testing.T) {
	c, _ := Build(populated(), "Sagar", "incentives", now)
	if _, err := Apply(populated(), c, "Sagar", now); err == nil {
		t.Error("handing knowledge to the person it came from must be refused, not silently duplicated")
	}
}

func TestApplyRefusesTamperedCapsule(t *testing.T) {
	c, _ := Build(populated(), "Sagar", "incentives", now)
	c.Sections[0].Text = "edited in transit"
	dst := populated()
	if _, err := Apply(dst, c, "Alex", now); err == nil {
		t.Error("a capsule whose contents changed must not be written into the receiver")
	}
	if len(dst.wrote) != 0 {
		t.Error("nothing at all may be written when integrity fails — a partial apply is worse than none")
	}
}

func TestApplyRequiresReceiver(t *testing.T) {
	c, _ := Build(populated(), "Sagar", "incentives", now)
	if _, err := Apply(populated(), c, "  ", now); err == nil {
		t.Error("an empty receiver must be refused")
	}
}
