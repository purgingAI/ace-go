// Package handoff moves a knowledge capsule from one agent to another by hand.
//
// Two gestures, two calls:
//
//	Grab     pinch and pull — lift a topic out of the sending agent and hold it on the palm
//	Release  open palm on the other machine — deliver it to the agent signed in there
//
// The palm says WHO is presenting; the ACE session says which agent is signed in on this
// machine. Both are required, and the order matters: a capsule is bound to the hand that grabbed
// it, so only that hand can release it, but WHERE it lands is decided by the session on the
// receiving laptop, not by the biometric. That split is deliberate — hand geometry's measured
// false-accept rate is far too loose to be the only thing standing between two agents' memories
// (see palm.DefaultThreshold), whereas it is quite good enough to answer "is this the same hand
// that picked it up".
//
// Capsules expire. A capsule held on a palm that never reaches a second machine is a capsule
// nobody is watching, so it dies after TTL rather than waiting to be collected by whoever
// happens to present a similar hand later.
package handoff

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"ace/internal/capsule"
	"ace/internal/palm"

	_ "modernc.org/sqlite"
)

// TTL is how long a grabbed capsule stays collectable.
const TTL = 180 * time.Second

// SameHandLimit is how far a presented hand may sit from the hand that grabbed a capsule and still
// count as the same hand.
//
// Measured against a person's OWN enrolment spread, so it is in the same units as everything else:
// a hand typically scores well under 1 against its own enrolment between sessions, and two
// different people sit far above that. This is deliberately looser than an identification
// threshold, because the alternative to delivering here is not "deliver to the wrong person" — the
// candidate set is the handful of capsules currently in flight — it is "refuse a real handover".
const SameHandLimit = 2.0

// MinMargin is how much closer the winning hand must be than the runner-up.
//
// Absolute distance is not enough. Two colleagues with similar hands both score well against
// each other's enrolment, and accepting the nearest of two near-ties is a coin flip dressed as
// an identification. A hand that fits two people about equally well has identified nobody.
const MinMargin = 0.35

// ErrNotRecognised separates "the biometric said no" from "something broke", because the UI says
// very different things for the two and a caller that cannot tell them apart says the wrong one.
var ErrNotRecognised = errors.New("hand not recognised")

const schema = `
CREATE TABLE IF NOT EXISTS palm_enrolments (
    subject  TEXT PRIMARY KEY,
    account  TEXT NOT NULL,
    payload  TEXT NOT NULL,
    updated  TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS handoffs (
    id         TEXT PRIMARY KEY,
    subject    TEXT NOT NULL,
    sig        TEXT NOT NULL DEFAULT '',
    from_agent TEXT NOT NULL,
    to_agent   TEXT,
    topic      TEXT,
    capsule    TEXT NOT NULL,
    envelope   TEXT NOT NULL,
    state      TEXT NOT NULL,
    created    TEXT NOT NULL,
    expires    TEXT NOT NULL,
    consumed   TEXT
);`

// Store holds enrolments and in-flight capsules in its own SQLite file.
//
// Threshold is a field rather than a constant because palm.DefaultThreshold is explicitly
// provisional: the same maths scores FAR 7% on one synthetic population and 38% on another, so
// the number that counts has to be measured on real hands, per deployment, in that room's
// lighting. A threshold compiled in could only be changed by rebuilding — which is the opposite
// of what "measure it locally" requires.
//
// Its own file, not the knowledge graph: enrolments are biometric templates and capsules are
// transient, neither belongs in a store that is rebuilt from git history on every poll — an
// ingest would wipe them. Keeping it out of store.Store also means the ArcadeDB and embedded
// backends do not each need their own implementation of something neither has any use for.
type Store struct {
	db *sql.DB

	// Threshold is the accept distance. Set from ACE_PALM_THRESHOLD, else palm.DefaultThreshold.
	Threshold float64
}

// Open prepares the handoff database under dir.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "handoff.db")
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(8000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		return nil, err
	}
	// Older databases predate the signature column. Rows here live 180 seconds, so there is
	// nothing worth migrating — but the column has to exist before the first insert.
	var hasSig bool
	if rows, err := db.Query(`PRAGMA table_info(handoffs)`); err == nil {
		for rows.Next() {
			var cid int
			var name, typ string
			var notnull, pk int
			var dflt any
			rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk)
			if name == "sig" {
				hasSig = true
			}
		}
		rows.Close()
	}
	if !hasSig {
		db.Exec(`ALTER TABLE handoffs ADD COLUMN sig TEXT NOT NULL DEFAULT ''`)
	}
	th := palm.DefaultThreshold
	if v := strings.TrimSpace(os.Getenv("ACE_PALM_THRESHOLD")); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
			th = f
		}
	}
	return &Store{db: db, Threshold: th}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// ---------------------------------------------------------------- enrolment

// Conflict is another enrolment this one is too close to.
//
// It exists because the failure it describes is invisible until gesture time, and then it surfaces
// as "hand not recognised: margin 0.13 below 0.35", which sounds like a broken biometric rather
// than what it is: two enrolments that no measurement can separate. Measured on real hands, two
// enrolments taken from ONE person under two names scored 0.61 and 0.79 against each other, while
// that person's own hand varied by 0.51 — the gap between the people was smaller than the
// variation within one of them.
type Conflict struct {
	With     string  `json:"with"`
	Distance float64 `json:"distance"` // how far apart the two enrolled hands are
	Needed   float64 `json:"needed"`   // how far apart they would have to be to be told apart
}

// Enrolled is one person's enrolment, without the template.
//
// Deliberately without: the mean and spread ARE the biometric template. A caller that wants to
// know who is enrolled does not need it, and the fewer places it is copied to the better.
type Enrolled struct {
	Subject string `json:"subject"`
	Account string `json:"account"`
	Samples int    `json:"samples"`
	Hand    string `json:"hand,omitempty"`
	Updated string `json:"updated"`
	// Tolerance is this person's measured accept distance; 0 means never calibrated, so the
	// global threshold applies. SelfWorst is how badly their own hand scored during calibration —
	// the roster's answer to "is this enrolment any good".
	Tolerance float64    `json:"tolerance,omitempty"`
	SelfWorst float64    `json:"self_worst,omitempty"`
	Conflicts []Conflict `json:"conflicts,omitempty"`
}

// Enrol records what one person's hand looks like, from several frames.
//
// `verification` are frames of the SAME hand captured afterwards in a deliberately different pose
// and at a different distance. They set this person's accept distance by measurement instead of
// assumption — without them the enrolment falls back to the global threshold, which is a guess.
func (s *Store) Enrol(subject, account string, samples, verification [][]palm.Point, meta map[string]string, now time.Time) (Enrolled, palm.Calibration, error) {
	var cal palm.Calibration
	subject = strings.TrimSpace(subject)
	if subject == "" {
		return Enrolled{}, cal, fmt.Errorf("subject required")
	}
	e, err := palm.Enrol(subject, samples, meta, float64(now.Unix()))
	if err != nil {
		return Enrolled{}, cal, err
	}
	if len(verification) > 0 {
		e, cal, err = palm.Calibrate(e, verification)
		if err != nil {
			return Enrolled{}, cal, err
		}
	}
	payload, err := json.Marshal(e)
	if err != nil {
		return Enrolled{}, cal, err
	}
	ts := now.UTC().Format(time.RFC3339)
	if _, err := s.db.Exec(
		`INSERT INTO palm_enrolments(subject,account,payload,updated) VALUES(?,?,?,?)
		 ON CONFLICT(subject) DO UPDATE SET account=excluded.account,
		   payload=excluded.payload, updated=excluded.updated`,
		subject, account, string(payload), ts); err != nil {
		return Enrolled{}, cal, err
	}
	out := Enrolled{Subject: subject, Account: account, Samples: e.Samples,
		Hand: meta["hand"], Updated: ts, Tolerance: e.Tolerance, SelfWorst: e.SelfWorst}
	out.Conflicts, _ = s.conflictsFor(e)
	return out, cal, nil
}

// conflictsFor reports which existing enrolments this one is too close to.
//
// Distance is measured BOTH ways and the smaller taken, because the metric is not symmetric: it
// divides by the spread of whichever enrolment is being scored against, so A can look far from B
// while B looks close to A. The nearer reading is the one that decides a verdict.
func (s *Store) conflictsFor(e palm.Enrolment) ([]Conflict, error) {
	others, err := s.enrolments()
	if err != nil {
		return nil, err
	}
	// To be separable, another hand has to sit further away than this hand's own variation plus
	// the margin the identification rule demands. Anything closer and the two are a coin flip.
	self := e.SelfWorst
	if self <= 0 {
		self = palm.DefaultThreshold / 2
	}
	needed := self + MinMargin
	var out []Conflict
	for _, o := range others {
		if o.Subject == e.Subject {
			continue
		}
		a, err1 := palm.Distance(o, e.Mean)
		b, err2 := palm.Distance(e, o.Mean)
		if err1 != nil || err2 != nil {
			continue
		}
		d := math.Min(a, b)
		if d < needed {
			out = append(out, Conflict{With: o.Subject, Distance: d, Needed: needed})
		}
	}
	return out, nil
}

// Forget drops one person's enrolment. Re-enrolling is the normal fix for a bad capture.
func (s *Store) Forget(subject string) (int, error) {
	r, err := s.db.Exec(`DELETE FROM palm_enrolments WHERE subject=?`, subject)
	if err != nil {
		return 0, err
	}
	n, _ := r.RowsAffected()
	return int(n), nil
}

func (s *Store) enrolments() ([]palm.Enrolment, error) {
	rows, err := s.db.Query(`SELECT payload FROM palm_enrolments`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []palm.Enrolment
	for rows.Next() {
		var payload string
		if err := rows.Scan(&payload); err != nil {
			return nil, err
		}
		var e palm.Enrolment
		if err := json.Unmarshal([]byte(payload), &e); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// List is who is enrolled, for a roster.
func (s *Store) List() ([]Enrolled, error) {
	rows, err := s.db.Query(`SELECT subject,account,payload,updated FROM palm_enrolments ORDER BY subject`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Enrolled
	for rows.Next() {
		var e Enrolled
		var payload string
		if err := rows.Scan(&e.Subject, &e.Account, &payload, &e.Updated); err != nil {
			return nil, err
		}
		var en palm.Enrolment
		if json.Unmarshal([]byte(payload), &en) == nil {
			e.Samples = en.Samples
			e.Hand = en.Meta["hand"]
			e.Tolerance = en.Tolerance
			e.SelfWorst = en.SelfWorst
			e.Conflicts, _ = s.conflictsFor(en)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------- identification

// Identify answers who this hand is, and applies the margin rule on top of the threshold.
func (s *Store) Identify(landmarks []palm.Point, threshold float64) (palm.Result, error) {
	es, err := s.enrolments()
	if err != nil {
		return palm.Result{}, err
	}
	res, err := palm.Match(es, landmarks, threshold)
	if err != nil {
		return palm.Result{}, err
	}
	if res.Accepted && res.Margin != nil && *res.Margin < MinMargin {
		res.Accepted = false
		res.Subject = ""
		res.Reason = fmt.Sprintf("margin %.2f below %.2f: this hand fits more than one enrolled person about equally well",
			*res.Margin, MinMargin)
	}
	return res, nil
}

// authorise answers "is this hand somebody we enrolled", which is a weaker and much more reliable
// question than "who is this".
//
// It deliberately skips the margin rule. The margin exists to stop the system NAMING one of two
// people it cannot tell apart — a real risk when a name decides where knowledge lands. It is the
// wrong test for a gesture that only needs to know the hand belongs to someone enrolled at all,
// and applying it there meant two similar enrolments stopped either person from using their hands.
func (s *Store) authorise(landmarks []palm.Point) (palm.Result, error) {
	res, err := s.Identify(landmarks, s.Threshold)
	if err != nil {
		return res, err
	}
	if res.Accepted {
		return res, nil
	}
	// Refused only for the margin: the hand IS within someone's tolerance, we simply cannot say
	// whose. Good enough to lift a capsule; the capsule itself remembers the hand.
	if res.Distance != nil && strings.Contains(res.Reason, "margin") {
		best, err := s.Score(landmarks)
		if err == nil && len(best) > 0 {
			res.Accepted = true
			res.Subject = best[0].Subject
			res.Reason = "recognised as an enrolled hand (too close to " +
				strings.Join(subjectsWithin(best, s.Threshold, best[0].Subject), ", ") + " to name)"
			return res, nil
		}
	}
	return res, fmt.Errorf("%w: %s", ErrNotRecognised, res.Reason)
}

func subjectsWithin(scores []palm.Scored, limit float64, except string) []string {
	var out []string
	for _, sc := range scores {
		if sc.Subject != except && sc.Distance <= limit {
			out = append(out, sc.Subject)
		}
	}
	if len(out) == 0 {
		out = []string{"another enrolment"}
	}
	return out
}

// Score is the distance to every enrolment — what a FAR/FRR measurement needs.
func (s *Store) Score(landmarks []palm.Point) ([]palm.Scored, error) {
	es, err := s.enrolments()
	if err != nil {
		return nil, err
	}
	if len(es) == 0 {
		return nil, nil
	}
	return palm.ScoreAll(es, landmarks)
}

// ---------------------------------------------------------------- the envelope

// envelope is the signed manifest of one transfer.
type envelope struct {
	ID      string `json:"id"`
	Subject string `json:"subject"`
	From    string `json:"from"`
	Topic   string `json:"topic"`
	Digest  string `json:"digest"`
	TS      string `json:"ts"`
	Sig     string `json:"sig"`
}

// canonical is the exact byte string that gets signed. Field order is fixed here rather than
// left to a JSON encoder: the Python original rebuilt the envelope from database columns to
// verify it, where `ts` was a float in the column and an ISO string in the signed form, so the
// canonical string never matched and every release was refused as tampered. Nothing is
// reconstructed now — the signed envelope is stored verbatim — and this function exists in one
// place so signing and verifying cannot drift apart.
func (e envelope) canonical() string {
	return strings.Join([]string{e.ID, e.Subject, e.From, e.Topic, e.Digest, e.TS}, "\x1f")
}

func sign(e envelope, secret string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(e.canonical()))
	return hex.EncodeToString(m.Sum(nil))
}

func verify(e envelope, secret string) bool {
	return hmac.Equal([]byte(e.Sig), []byte(sign(e, secret)))
}

// ---------------------------------------------------------------- the two gestures

// InFlight is a capsule currently held on a palm.
type InFlight struct {
	ID      string         `json:"id"`
	Subject string         `json:"subject"`
	From    string         `json:"from_agent"`
	Topic   string         `json:"topic"`
	Created string         `json:"created"`
	Expires string         `json:"expires"`
	Summary map[string]any `json:"summary,omitempty"`
}

// Grab lifts a capsule out of the sending agent and binds it to the presented hand.
func (s *Store) Grab(fromAgent string, c capsule.Capsule, landmarks []palm.Point, secret string, now time.Time) (InFlight, palm.Result, error) {
	// A capsule is bound to the HAND that lifted it, not to a name.
	//
	// Naming was the original design and it failed in use twice over. Identify applies a margin
	// rule so it refuses to name a person whose enrolment is close to someone else's — correct for
	// "who is this", but it meant a hand could not pick anything up at all once two enrolments were
	// similar. And when it did name someone, the other laptop often named the OTHER person for the
	// same hand, so the capsule could not be collected.
	//
	// "Is this the same hand that picked it up" is a far easier question than "who is this", and it
	// is the only question a handover actually needs. Enrolment still gates the gesture — you must
	// be somebody we know — but continuity is proved hand to hand.
	who, err := s.authorise(landmarks)
	if err != nil {
		return InFlight{}, who, err
	}
	vec, err := palm.Signature(landmarks)
	if err != nil {
		return InFlight{}, who, err
	}
	sigJSON, _ := json.Marshal(vec)

	ts := now.UTC().Format(time.RFC3339)
	env := envelope{ID: "hx_" + c.Digest[:10], Subject: who.Subject, From: fromAgent,
		Topic: c.Topic, Digest: c.Digest, TS: ts}
	env.Sig = sign(env, secret)
	envJSON, _ := json.Marshal(env)

	expires := now.Add(TTL).UTC().Format(time.RFC3339)
	if _, err := s.db.Exec(
		`INSERT INTO handoffs(id,subject,sig,from_agent,topic,capsule,envelope,state,created,expires)
		 VALUES(?,?,?,?,?,?,?, 'in_flight', ?,?)
		 ON CONFLICT(id) DO UPDATE SET subject=excluded.subject, sig=excluded.sig,
		   from_agent=excluded.from_agent, capsule=excluded.capsule, envelope=excluded.envelope,
		   state='in_flight', created=excluded.created, expires=excluded.expires,
		   to_agent=NULL, consumed=NULL`,
		env.ID, who.Subject, string(sigJSON), fromAgent, c.Topic, string(c.JSON()), string(envJSON), ts, expires); err != nil {
		return InFlight{}, who, err
	}
	return InFlight{ID: env.ID, Subject: who.Subject, From: fromAgent, Topic: c.Topic,
		Created: ts, Expires: expires, Summary: c.Summary()}, who, nil
}

// Released reports a completed transfer.
type Released struct {
	ID      string           `json:"id"`
	Subject string           `json:"subject"`
	From    string           `json:"from_agent"`
	To      string           `json:"to_agent"`
	Topic   string           `json:"topic"`
	Capsule capsule.Capsule  `json:"capsule"`
	Applied capsule.Applied  `json:"applied"`
}

// Release delivers the capsule the presented hand is carrying to toAgent.
//
// apply is passed in rather than called here so this package stays free of the knowledge store:
// the transport decides nothing about what landing a capsule means.
func (s *Store) Release(toAgent string, landmarks []palm.Point, secret string, now time.Time,
	apply func(capsule.Capsule) (capsule.Applied, error)) (Released, palm.Result, error) {

	who, err := s.authorise(landmarks)
	if err != nil {
		return Released{}, who, err
	}

	// Matching a capsule is NOT the same question as naming a person, and treating them as one
	// broke the demo. The first version looked up capsules by the single name Identify returned,
	// so a capsule grabbed while the palm matched "Sagar" could not be collected on the other
	// laptop when the same palm happened to match "Alex" — and with two enrolments 0.61 apart and
	// a hand that varies by 0.51, which name wins is close to a coin toss on each machine.
	//
	// So: score the hand against everyone, then ask which of the FEW capsules actually in flight
	// this hand could plausibly be carrying. The palm narrows the candidates; the in-flight set
	// does the rest, and it is usually a set of one. If it genuinely cannot be narrowed to one,
	// the transfer is refused and says why — never guessed.
	vec, err := palm.Signature(landmarks)
	if err != nil {
		return Released{}, who, err
	}
	enrolled, err := s.enrolments()
	if err != nil {
		return Released{}, who, err
	}
	// The spread to judge "same hand" by: this person's own measured variation. Falling back to a
	// flat spread would make the comparison depend on feature scale rather than on repeatability.
	spread := make([]float64, palm.FeatureCount)
	for i := range spread {
		spread[i] = 0.25
	}
	if sc, err := s.Score(landmarks); err == nil && len(sc) > 0 {
		for _, e := range enrolled {
			if e.Subject == sc[0].Subject {
				spread = e.Spread
			}
		}
	}

	nowTS := now.UTC().Format(time.RFC3339)
	rows, err := s.db.Query(
		`SELECT id,subject,COALESCE(sig,''),capsule,envelope,from_agent,COALESCE(topic,'') FROM handoffs
		 WHERE state='in_flight' AND expires > ? ORDER BY created DESC`, nowTS)
	if err != nil {
		return Released{}, who, err
	}
	type cand struct {
		id, subject, capJSON, envJSON, from, topic string
		dist                                       float64
	}
	var cands []cand
	for rows.Next() {
		var c cand
		var sigJSON string
		if err := rows.Scan(&c.id, &c.subject, &sigJSON, &c.capJSON, &c.envJSON, &c.from, &c.topic); err != nil {
			rows.Close()
			return Released{}, who, err
		}
		var grabbed []float64
		if json.Unmarshal([]byte(sigJSON), &grabbed) != nil || len(grabbed) != palm.FeatureCount {
			continue // a capsule from before hands were recorded cannot be matched this way
		}
		d, err := palm.Distance(palm.Enrolment{Subject: c.subject, Mean: grabbed, Spread: spread}, vec)
		if err != nil {
			continue
		}
		if d <= SameHandLimit {
			c.dist = d
			cands = append(cands, c)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Released{}, who, err
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].dist < cands[j].dist })

	if len(cands) == 0 {
		return Released{}, who, fmt.Errorf("this hand is not carrying anything (nothing grabbed, or it expired after %s)", TTL)
	}
	if len(cands) > 1 && cands[1].dist-cands[0].dist < 0.4 {
		// Two capsules whose grabbing hands look equally like this one. Delivering either would be
		// a guess, and the wrong guess puts one person's work into another person's agent.
		return Released{}, who, fmt.Errorf(
			"two capsules in flight were both lifted by a hand like this one (%s and %s) — put one down first",
			cands[0].topic, cands[1].topic)
	}
	id, capJSON, envJSON, from, topic := cands[0].id, cands[0].capJSON, cands[0].envJSON, cands[0].from, cands[0].topic

	var env envelope
	if err := json.Unmarshal([]byte(envJSON), &env); err != nil {
		return Released{}, who, err
	}
	if !verify(env, secret) {
		return Released{}, who, fmt.Errorf("envelope signature does not verify: this capsule was not issued by this hub")
	}

	var c capsule.Capsule
	if err := json.Unmarshal([]byte(capJSON), &c); err != nil {
		return Released{}, who, err
	}
	// Signature and contents are checked separately, because the signature covers the manifest
	// and would still verify after the payload had been edited.
	if err := capsule.VerifyIntegrity(c); err != nil {
		return Released{}, who, err
	}
	if env.Digest != c.Digest {
		return Released{}, who, fmt.Errorf("envelope names digest %s but the capsule is %s",
			env.Digest[:12], c.Digest[:12])
	}

	applied, err := apply(c)
	if err != nil {
		return Released{}, who, err
	}

	// Marked consumed only after the apply succeeded. The other order would lose a capsule whose
	// delivery failed — the row would say "done" with nothing written.
	if _, err := s.db.Exec(
		`UPDATE handoffs SET state='delivered', to_agent=?, consumed=? WHERE id=? AND state='in_flight'`,
		toAgent, nowTS, id); err != nil {
		return Released{}, who, err
	}
	return Released{ID: id, Subject: who.Subject, From: from, To: toAgent, Topic: topic,
		Capsule: c, Applied: applied}, who, nil
}

// InFlightList is what is currently held, optionally for one subject.
func (s *Store) InFlightList(subject string, now time.Time) ([]InFlight, error) {
	nowTS := now.UTC().Format(time.RFC3339)
	q := `SELECT id,subject,from_agent,COALESCE(topic,''),created,expires,capsule FROM handoffs
	      WHERE state='in_flight' AND expires > ?`
	args := []any{nowTS}
	if subject != "" {
		q += ` AND subject=?`
		args = append(args, subject)
	}
	rows, err := s.db.Query(q+` ORDER BY created DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InFlight
	for rows.Next() {
		var f InFlight
		var capJSON string
		if err := rows.Scan(&f.ID, &f.Subject, &f.From, &f.Topic, &f.Created, &f.Expires, &capJSON); err != nil {
			return nil, err
		}
		var c capsule.Capsule
		if json.Unmarshal([]byte(capJSON), &c) == nil {
			f.Summary = c.Summary()
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Created > out[j].Created })
	return out, nil
}

// Expire clears capsules nobody collected. Called opportunistically; nothing depends on it
// having run, because every read already filters on `expires`.
func (s *Store) Expire(now time.Time) (int, error) {
	r, err := s.db.Exec(`UPDATE handoffs SET state='expired'
		WHERE state='in_flight' AND expires <= ?`, now.UTC().Format(time.RFC3339))
	if err != nil {
		return 0, err
	}
	n, _ := r.RowsAffected()
	return int(n), nil
}
