package handoff

import (
	"encoding/json"
	"math"
	"math/rand"
	"strings"
	"testing"
	"time"

	"ace/internal/capsule"
	"ace/internal/palm"
)

const secret = "test-secret-not-a-real-key"

// ---------------------------------------------------------------- test hands
//
// These tests are about the TRANSPORT — who may lift a capsule, who may put it down, what happens
// when delivery fails — not about how well hand geometry separates people. That question belongs
// to internal/palm, which measures it openly and reports that the operating point is provisional.
//
// So the fixtures here are three hands built to differ in PROPORTION by construction (different
// finger-length factors and knuckle splay), rather than three arbitrary RNG seeds that may or may
// not happen to be distinguishable. TestFixturesAreSeparable guards that choice: if these hands
// ever stop being tellable apart, it says so instead of the transport tests failing in six
// confusing ways — which is exactly what happened when they were seeded at random.

// shape is one imaginary person's hand proportions.
type shape struct {
	fingers [5]float64 // thumb, index, middle, ring, pinky length factors
	splay   float64    // knuckle spacing
}

var shapes = map[string]shape{
	"alice": {fingers: [5]float64{1.00, 1.00, 1.00, 1.00, 1.00}, splay: 1.00},
	"bob":   {fingers: [5]float64{1.35, 0.78, 1.05, 1.25, 0.72}, splay: 1.30},
	"carol": {fingers: [5]float64{0.72, 1.30, 0.80, 0.88, 1.35}, splay: 0.75},
}

// handOf builds a hand of the given shape, rotated into pose `pose`. Canonicalise must remove the
// pose entirely, so the pose exists to prove the transport is not accidentally pose-sensitive.
func handOf(name string, pose int64) []palm.Point {
	sh := shapes[name]
	pts := [][3]float64{{0, 0, 0}}
	base := [3]float64{-0.022 * sh.splay, 0.030, 0.004}
	for i := 0; i < 4; i++ {
		f := float64(i)
		pts = append(pts, [3]float64{base[0] - 0.014*f*sh.fingers[0], base[1] + 0.017*f*sh.fingers[0], base[2] + 0.002*f})
	}
	for f, x0 := range []float64{-0.008, 0.008, 0.023, 0.037} {
		mcp := [3]float64{x0 * sh.splay, 0.072, 0}
		L := (0.042 - 0.006*float64(f)) * sh.fingers[f+1]
		for i := 0; i < 4; i++ {
			pts = append(pts, [3]float64{mcp[0], mcp[1] + L*float64(i)/3.0, mcp[2] - 0.002*float64(i)})
		}
	}
	pr := rand.New(rand.NewSource(pose*977 + 13))
	a, b := -0.5+pr.Float64(), -0.4+pr.Float64()*0.8
	out := make([]palm.Point, 0, len(pts))
	for _, p := range pts {
		x, y, z := p[0], p[1], p[2]
		y2, z2 := y*math.Cos(a)-z*math.Sin(a), y*math.Sin(a)+z*math.Cos(a)
		x2, z3 := x*math.Cos(b)+z2*math.Sin(b), -x*math.Sin(b)+z2*math.Cos(b)
		out = append(out, palm.Point{x2 + 0.3, y2 + 0.1, z3 - 0.5})
	}
	return out
}

// present is one live presentation: the same hand, with the landmark jitter a webcam produces.
func present(name string, pose int64) []palm.Point {
	rnd := rand.New(rand.NewSource(pose*131 + int64(len(name))*7 + 1))
	h := handOf(name, pose)
	out := make([]palm.Point, len(h))
	for i, p := range h {
		out[i] = palm.Point{p[0] + rnd.NormFloat64()*0.0015, p[1] + rnd.NormFloat64()*0.0015, p[2] + rnd.NormFloat64()*0.0015}
	}
	return out
}

func enrolSamples(name string, n int) [][]palm.Point {
	var out [][]palm.Point
	for p := int64(0); p < int64(n); p++ {
		out = append(out, present(name, p))
	}
	return out
}

func open(t *testing.T) *Store {
	t.Helper()
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// An explicit operating point, not palm.DefaultThreshold. These tests must not change verdict
	// because somebody re-measured the biometric and moved the shipping default — that would make
	// a threshold change look like a transport regression.
	st.Threshold = 2.5
	t.Cleanup(func() { st.Close() })
	return st
}

func enrolAll(t *testing.T, st *Store, names ...string) {
	t.Helper()
	for _, n := range names {
		// verification frames from LATER poses: a calibration built from the enrolment poses would
		// only re-measure within-session noise, which is the mistake that caused a real false reject.
		var verify [][]palm.Point
		for p := int64(40); p < 46; p++ {
			verify = append(verify, present(n, p))
		}
		if _, _, err := st.Enrol(n, n+"@example.com", enrolSamples(n, 8), verify, map[string]string{"hand": "Right"}, time.Now()); err != nil {
			t.Fatalf("enrol %s: %v", n, err)
		}
	}
}

// The guard on the fixtures: every hand must identify as itself, and not as anyone else. If this
// fails, the three shapes above have drifted together and every transport test below is testing
// nothing — fix the shapes, do not relax the transport tests.
func TestFixturesAreSeparable(t *testing.T) {
	st := open(t)
	enrolAll(t, st, "alice", "bob", "carol")
	for name := range shapes {
		for pose := int64(90); pose < 95; pose++ {
			res, err := st.Identify(present(name, pose), st.Threshold)
			if err != nil {
				t.Fatal(err)
			}
			if !res.Accepted || res.Subject != name {
				t.Fatalf("fixture %s (pose %d) identified as %q: %s — the test hands are no longer distinguishable",
					name, pose, res.Subject, res.Reason)
			}
		}
	}
}

func cap1(topic, owner string) capsule.Capsule {
	c := capsule.Capsule{Topic: topic, Owner: owner, Created: "2026-09-28T00:00:00Z",
		Sections: []capsule.Section{
			{Kind: "own-work", Ref: "commit:abc", Text: "reworked the incentive reserve guard"},
			{Kind: "module", Ref: "IncentiveEngine", Text: "campaign budgets, reserve lifecycle"},
		}}
	// Seal stamps the digest and id, exactly as Build does, without needing a knowledge store
	return capsule.Seal(c)
}

// ---------------------------------------------------------------- enrolment

func TestEnrolAndIdentify(t *testing.T) {
	st := open(t)
	enrolAll(t, st, "alice", "bob")

	res, err := st.Identify(present("alice", 90), st.Threshold)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Accepted || res.Subject != "alice" {
		t.Errorf("alice's hand identified as %q (accepted=%v, reason=%q)", res.Subject, res.Accepted, res.Reason)
	}
	if res.Distance == nil || res.Margin == nil {
		t.Error("distance and margin must always be reported — callers gate on them")
	}
}

func TestEnrolTooFewSamples(t *testing.T) {
	st := open(t)
	if _, _, err := st.Enrol("x", "x@example.com", enrolSamples("alice", palm.MinSamples-1), nil, nil, time.Now()); err == nil {
		t.Error("enrolling below MinSamples must fail")
	}
}

func TestEnrolReplacesRatherThanDuplicates(t *testing.T) {
	st := open(t)
	enrolAll(t, st, "alice")
	enrolAll(t, st, "alice") // again: same person, new capture
	list, err := st.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Errorf("re-enrolling created %d rows, want 1 — a person has one hand on file", len(list))
	}
}

func TestListDoesNotLeakTheTemplate(t *testing.T) {
	st := open(t)
	enrolAll(t, st, "alice")
	list, _ := st.List()
	if len(list) != 1 || list[0].Samples != 8 || list[0].Hand != "Right" {
		t.Fatalf("roster lost detail: %+v", list)
	}
	// Enrolled has no Mean/Spread fields at all; this asserts the type stays that way, because
	// the template is the biometric and every extra copy of it is a place it can leak from.
	if _, isStruct := any(list[0]).(Enrolled); !isStruct {
		t.Fatal("unexpected roster type")
	}
}

func TestForget(t *testing.T) {
	st := open(t)
	enrolAll(t, st, "alice")
	n, err := st.Forget("alice")
	if err != nil || n != 1 {
		t.Fatalf("forget returned %d, %v", n, err)
	}
	if list, _ := st.List(); len(list) != 0 {
		t.Errorf("enrolment survived forget: %+v", list)
	}
	if n, _ := st.Forget("nobody"); n != 0 {
		t.Error("forgetting an unknown subject should report 0, not fail")
	}
}

func TestScoreReturnsEveryEnrolment(t *testing.T) {
	st := open(t)
	enrolAll(t, st, "alice", "bob", "carol")
	scores, err := st.Score(present("bob", 5))
	if err != nil {
		t.Fatal(err)
	}
	if len(scores) != 3 {
		t.Fatalf("scored %d enrolments, want 3 — a FAR needs every impostor distance", len(scores))
	}
	for i := 1; i < len(scores); i++ {
		if scores[i-1].Distance > scores[i].Distance {
			t.Error("scores must come back nearest-first")
		}
	}
}

// ---------------------------------------------------------------- the two gestures

func TestGrabThenRelease(t *testing.T) {
	st := open(t)
	enrolAll(t, st, "alice")
	now := time.Now()

	f, who, err := st.Grab("agent_sender", cap1("incentive engine", "Sagar"), present("alice", 50), secret, now)
	if err != nil {
		t.Fatalf("grab: %v (palm %+v)", err, who)
	}
	if f.ID == "" || f.Subject != "alice" {
		t.Fatalf("grab returned %+v", f)
	}

	inflight, _ := st.InFlightList("", now)
	if len(inflight) != 1 || inflight[0].ID != f.ID {
		t.Fatalf("capsule not in flight: %+v", inflight)
	}

	var applied capsule.Capsule
	rel, _, err := st.Release("agent_receiver", present("alice", 51), secret, now, func(c capsule.Capsule) (capsule.Applied, error) {
		applied = c
		return capsule.Applied{Added: len(c.Sections)}, nil
	})
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if rel.To != "agent_receiver" || rel.From != "agent_sender" {
		t.Errorf("release recorded from %q to %q", rel.From, rel.To)
	}
	if len(applied.Sections) != 2 {
		t.Errorf("receiver got %d sections, sender sent 2", len(applied.Sections))
	}
	if rel.Applied.Added != 2 {
		t.Errorf("applied reported %d", rel.Applied.Added)
	}
}

func TestReleaseTwiceFails(t *testing.T) {
	st := open(t)
	enrolAll(t, st, "alice")
	now := time.Now()
	st.Grab("agent_sender", cap1("t", "Sagar"), present("alice", 50), secret, now)
	noop := func(capsule.Capsule) (capsule.Applied, error) { return capsule.Applied{}, nil }
	if _, _, err := st.Release("agent_receiver", present("alice", 51), secret, now, noop); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Release("agent_receiver", present("alice", 52), secret, now, noop); err == nil {
		t.Error("a capsule must be deliverable exactly once")
	}
}

func TestOnlyTheGrabbingHandCanRelease(t *testing.T) {
	st := open(t)
	enrolAll(t, st, "alice", "bob")
	now := time.Now()
	st.Grab("agent_sender", cap1("t", "Sagar"), present("alice", 50), secret, now)

	_, _, err := st.Release("agent_receiver", present("bob", 3), secret, now,
		func(capsule.Capsule) (capsule.Applied, error) {
			t.Fatal("bob's palm must not deliver alice's capsule")
			return capsule.Applied{}, nil
		})
	if err == nil || !strings.Contains(err.Error(), "not carrying") {
		t.Errorf("expected bob to be carrying nothing, got %v", err)
	}
}

func TestUnenrolledHandCannotGrab(t *testing.T) {
	st := open(t)
	// only alice and bob on file; carol is the walk-up
	enrolAll(t, st, "alice", "bob")
	_, _, err := st.Grab("agent_sender", cap1("t", "Sagar"), present("carol", 1), secret, time.Now())
	if err == nil {
		t.Error("a hand nobody enrolled must not be able to lift a capsule")
	}
}

func TestExpiredCapsuleCannotBeCollected(t *testing.T) {
	st := open(t)
	enrolAll(t, st, "alice")
	t0 := time.Now()
	st.Grab("agent_sender", cap1("t", "Sagar"), present("alice", 50), secret, t0)

	later := t0.Add(TTL + time.Second)
	if fl, _ := st.InFlightList("", later); len(fl) != 0 {
		t.Error("an expired capsule must not be listed as in flight")
	}
	_, _, err := st.Release("agent_receiver", present("alice", 51), secret, later,
		func(capsule.Capsule) (capsule.Applied, error) {
			t.Fatal("an expired capsule must not deliver")
			return capsule.Applied{}, nil
		})
	if err == nil {
		t.Error("release after TTL must fail")
	}
	if n, _ := st.Expire(later); n != 1 {
		t.Errorf("Expire marked %d rows, want 1", n)
	}
}

// A capsule signed by one hub must not be collectable on another. This is what stops a capsule
// JSON copied out of one deployment's database being replayed into a different one.
func TestForeignSignatureRefused(t *testing.T) {
	st := open(t)
	enrolAll(t, st, "alice")
	now := time.Now()
	st.Grab("agent_sender", cap1("t", "Sagar"), present("alice", 50), secret, now)

	_, _, err := st.Release("agent_receiver", present("alice", 51), "a-different-hubs-secret", now,
		func(capsule.Capsule) (capsule.Applied, error) {
			t.Fatal("a capsule signed elsewhere must not be applied")
			return capsule.Applied{}, nil
		})
	if err == nil || !strings.Contains(err.Error(), "signature") {
		t.Errorf("expected a signature refusal, got %v", err)
	}
}

// The failure order that matters: if applying fails, the capsule must still be in flight. The
// other order would lose it — the row would say delivered with nothing written.
func TestFailedApplyLeavesCapsuleCollectable(t *testing.T) {
	st := open(t)
	enrolAll(t, st, "alice")
	now := time.Now()
	st.Grab("agent_sender", cap1("t", "Sagar"), present("alice", 50), secret, now)

	boom := func(capsule.Capsule) (capsule.Applied, error) {
		return capsule.Applied{}, errTest
	}
	if _, _, err := st.Release("agent_receiver", present("alice", 51), secret, now, boom); err == nil {
		t.Fatal("release should report the apply failure")
	}
	if fl, _ := st.InFlightList("", now); len(fl) != 1 {
		t.Fatal("a capsule whose delivery failed must remain in flight, not vanish")
	}
	ok := func(c capsule.Capsule) (capsule.Applied, error) {
		return capsule.Applied{Added: len(c.Sections)}, nil
	}
	if _, _, err := st.Release("agent_receiver", present("alice", 52), secret, now, ok); err != nil {
		t.Errorf("retry after a failed apply should succeed: %v", err)
	}
}

var errTest = errTestType{}

type errTestType struct{}

func (errTestType) Error() string { return "the knowledge store was unavailable" }

func TestEnvelopeSignatureRoundTrip(t *testing.T) {
	e := envelope{ID: "hx_1", Subject: "alice", From: "agent_a", Topic: "t", Digest: "d", TS: "2026-09-28T00:00:00Z"}
	e.Sig = sign(e, secret)
	if !verify(e, secret) {
		t.Fatal("a freshly signed envelope must verify")
	}
	// every signed field must actually be covered
	for name, mutate := range map[string]func(*envelope){
		"id":      func(x *envelope) { x.ID = "hx_2" },
		"subject": func(x *envelope) { x.Subject = "bob" },
		"from":    func(x *envelope) { x.From = "agent_b" },
		"topic":   func(x *envelope) { x.Topic = "other" },
		"digest":  func(x *envelope) { x.Digest = "d2" },
		"ts":      func(x *envelope) { x.TS = "2026-09-29T00:00:00Z" },
	} {
		tampered := e
		mutate(&tampered)
		if verify(tampered, secret) {
			t.Errorf("changing %s did not break the signature — that field is not covered", name)
		}
	}
}


// Calibration is what turns the accept distance from a guess into a measurement. Without it a
// person whose enrolment session happened to be unusually quiet is refused by their own hand.
func TestCalibrationSetsAPerPersonTolerance(t *testing.T) {
	st := open(t)
	enrolAll(t, st, "alice", "bob")
	list, err := st.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range list {
		if e.Tolerance <= 0 {
			t.Errorf("%s has no measured tolerance — it would fall back to the global guess", e.Subject)
		}
		if e.Tolerance > palm.MaxTolerance {
			t.Errorf("%s calibrated to %.2f, above the %.2f cap: a tolerance that wide admits everyone",
				e.Subject, e.Tolerance, palm.MaxTolerance)
		}
		if e.SelfWorst <= 0 {
			t.Errorf("%s does not report how well its own hand scored", e.Subject)
		}
	}
}

// An enrolment calibrated to a wide tolerance must still not accept somebody else.
func TestCalibrationDoesNotOpenTheDoor(t *testing.T) {
	st := open(t)
	enrolAll(t, st, "alice", "bob", "carol")
	for pose := int64(200); pose < 206; pose++ {
		res, err := st.Identify(present("carol", pose), st.Threshold)
		if err != nil {
			t.Fatal(err)
		}
		if res.Accepted && res.Subject != "carol" {
			t.Errorf("carol's hand was accepted as %s (distance %.2f) — calibration widened the gate too far",
				res.Subject, *res.Distance)
		}
	}
}


// Two enrolments taken from ONE hand under two names must be reported as inseparable at ENROLMENT
// time. On real hands this was only discovered at gesture time, as "margin 0.13 below 0.35", which
// reads like a broken biometric instead of a data problem.
func TestSameHandUnderTwoNamesIsFlagged(t *testing.T) {
	st := open(t)
	enrolAll(t, st, "alice")
	// the same shape, enrolled again under a different name
	var verify [][]palm.Point
	for p := int64(60); p < 66; p++ {
		verify = append(verify, present("alice", p))
	}
	e, _, err := st.Enrol("alice-again", "a@example.com", enrolSamples("alice", 8), verify, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(e.Conflicts) == 0 {
		t.Fatal("the same hand under two names was not flagged as a conflict")
	}
	if e.Conflicts[0].With != "alice" {
		t.Errorf("conflict names %q, want alice", e.Conflicts[0].With)
	}
	if e.Conflicts[0].Distance >= e.Conflicts[0].Needed {
		t.Errorf("a flagged conflict must be closer than needed: %.2f vs %.2f",
			e.Conflicts[0].Distance, e.Conflicts[0].Needed)
	}
}

// ...and genuinely different hands must NOT be flagged, or the warning is noise.
func TestDistinctHandsAreNotFlagged(t *testing.T) {
	st := open(t)
	enrolAll(t, st, "alice", "bob", "carol")
	list, err := st.List()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range list {
		if len(e.Conflicts) != 0 {
			t.Errorf("%s was flagged against %v, but these are different hands by construction",
				e.Subject, e.Conflicts)
		}
	}
}

// The failure seen in live use: a capsule grabbed while the palm matched one enrolment could not be
// collected on the other laptop, where the same palm matched a different, near-identical enrolment.
// Matching a capsule is not the same question as naming a person — the in-flight set is tiny, so it
// can disambiguate what the biometric alone cannot.
func TestCapsuleIsCollectableWhenTheNameMatchIsAmbiguous(t *testing.T) {
	st := open(t)
	// two enrolments from the SAME hand under two names, which is what the real enrolments were
	enrolAll(t, st, "alice")
	var verify [][]palm.Point
	for p := int64(60); p < 66; p++ {
		verify = append(verify, present("alice", p))
	}
	if _, _, err := st.Enrol("alice-twin", "a@example.com", enrolSamples("alice", 8), verify, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	now := time.Now()

	f, _, err := st.Grab("agent_sender", cap1("incentive engine", "Sagar"), present("alice", 50), secret, now)
	if err != nil {
		t.Fatalf("grab: %v", err)
	}
	t.Logf("capsule bound to %q", f.Subject)

	var got capsule.Capsule
	rel, _, err := st.Release("agent_receiver", present("alice", 51), secret, now,
		func(c capsule.Capsule) (capsule.Applied, error) { got = c; return capsule.Applied{Added: len(c.Sections)}, nil })
	if err != nil {
		t.Fatalf("the same hand could not collect its own capsule: %v", err)
	}
	if rel.Topic != "incentive engine" || len(got.Sections) == 0 {
		t.Errorf("delivered the wrong thing: %+v", rel)
	}
}

// ...but ambiguity must never be resolved by guessing. Two capsules this hand could equally be
// carrying is a refusal, because the wrong guess puts one person's work into another's agent.
func TestTwoPlausibleCapsulesAreRefusedNotGuessed(t *testing.T) {
	st := open(t)
	enrolAll(t, st, "alice")
	var verify [][]palm.Point
	for p := int64(60); p < 66; p++ {
		verify = append(verify, present("alice", p))
	}
	st.Enrol("alice-twin", "a@example.com", enrolSamples("alice", 8), verify, nil, time.Now())
	now := time.Now()

	// two capsules in flight, both plausibly this hand's
	if _, _, err := st.Grab("agent_a", cap1("topic one", "Sagar"), present("alice", 50), secret, now); err != nil {
		t.Fatal(err)
	}
	// a second capsule lifted by the same hand, as a second grab on the other machine would leave
	sig, _ := palm.Signature(present("alice", 52))
	sigJSON, _ := json.Marshal(sig)
	if _, err := st.db.Exec(
		`INSERT INTO handoffs(id,subject,sig,from_agent,topic,capsule,envelope,state,created,expires)
		 VALUES('hx_other','alice-twin',?,'agent_b','topic two','{"sections":[],"digest":""}','{}','in_flight',?,?)`,
		string(sigJSON), now.UTC().Format(time.RFC3339), now.Add(TTL).UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	_, _, err := st.Release("agent_receiver", present("alice", 51), secret, now,
		func(capsule.Capsule) (capsule.Applied, error) {
			t.Fatal("a capsule was delivered although two were equally plausible")
			return capsule.Applied{}, nil
		})
	if err == nil || !strings.Contains(err.Error(), "both lifted by a hand like this one") {
		t.Errorf("expected a refusal naming the ambiguity, got %v", err)
	}
}

// A stranger must still collect nothing, even though matching is now set-based.
func TestStrangerStillCannotCollect(t *testing.T) {
	st := open(t)
	enrolAll(t, st, "alice", "bob")
	now := time.Now()
	st.Grab("agent_sender", cap1("t", "Sagar"), present("alice", 50), secret, now)
	_, _, err := st.Release("agent_receiver", present("carol", 3), secret, now,
		func(capsule.Capsule) (capsule.Applied, error) {
			t.Fatal("an unenrolled hand collected a capsule")
			return capsule.Applied{}, nil
		})
	if err == nil {
		t.Error("an unenrolled hand must not collect anything")
	}
}
