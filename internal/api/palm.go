package api

import (
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"ace/internal/capsule"
	"ace/internal/handoff"
	"ace/internal/palm"
)

//go:embed assets/palm.html
var palmHTML []byte

// The knowledge handoff: a capsule carried between machines on somebody's palm.
//
// Two independent checks, on purpose. Hand geometry says WHO is presenting — and its measured
// false-accept rate (palm.DefaultThreshold) identifies a person far too loosely to be the only
// thing between two agents' memories. The ACE session says WHICH agent is signed in on this
// machine. The palm decides whether the capsule may be picked up and by whom it may be released;
// the session decides where it lands.

var (
	handoffOnce   sync.Once
	handoffStore  *handoff.Store
	handoffErr    error
	handoffSecret string
)

// hs opens the handoff database on first use.
//
// Lazily, because a deployment that never touches the gesture flow should not be made to create a
// database for it, and because the data directory is only known after SetDataDir.
func (s *Server) hs() (*handoff.Store, error) {
	handoffOnce.Do(func() {
		handoffStore, handoffErr = handoff.Open(s.dataDir())
		handoffSecret = strings.TrimSpace(os.Getenv("ACE_HANDOFF_SECRET"))
		if handoffSecret == "" {
			// A per-process fallback so a dev run works with no setup. Capsules do not survive a
			// restart with it, which is the honest behaviour for a key nobody configured: the
			// alternative — a key regenerated on boot and treated as durable — would make every
			// in-flight capsule fail verification in a way that reads as tampering.
			b := make([]byte, 20)
			rand.Read(b)
			handoffSecret = "eph_" + hex.EncodeToString(b)
		}
	})
	return handoffStore, handoffErr
}

// palmUI serves the enrolment and measurement console.
//
// Served by ACE itself rather than a separate service, which is the whole reason this was ported
// out of the Python hub: one origin, one login, one session. The page uses the same MediaPipe
// pipeline the gesture layer will, so the landmarks somebody enrols with are the landmarks the
// product later sees — enrolling through a different pipeline would build a template for a hand
// the app never gets to look at.
func (s *Server) palmUI(w http.ResponseWriter, r *http.Request) {
	servePage(w, palmPage)
}

var palmPage = stampBuild(palmHTML)

// points decodes [[x,y,z],…] and rejects anything that is not a whole hand, so a malformed body
// is a 400 from here rather than an error surfacing out of the geometry.
func points(raw [][]float64) ([]palm.Point, error) {
	if len(raw) != palm.NLandmarks {
		return nil, fmt.Errorf("expected %d landmarks, got %d", palm.NLandmarks, len(raw))
	}
	out := make([]palm.Point, len(raw))
	for i, p := range raw {
		if len(p) < 3 {
			return nil, fmt.Errorf("landmark %d needs x,y,z", i)
		}
		out[i] = palm.Point{p[0], p[1], p[2]}
	}
	return out, nil
}

// palmGate resolves the caller's ACE account, or writes the 401 itself.
func (s *Server) palmGate(w http.ResponseWriter, r *http.Request) (acc accountish, ok bool) {
	a, found := s._account(r)
	if !found {
		http.Error(w, "login required", 401)
		return accountish{}, false
	}
	if !a.Approved {
		http.Error(w, "your ACE access is awaiting approval", 403)
		return accountish{}, false
	}
	return accountish{Email: a.Email, Name: a.Name, AgentID: a.AgentID,
		Person: s.gitNameOf(a), Role: a.Role}, true
}

// accountish is the slice of an account these handlers need, so each one is not reaching into
// store.Account and re-deriving the git identity.
type accountish struct {
	Email, Name, AgentID, Person, Role string
}

func (s *Server) palmEnrol(w http.ResponseWriter, r *http.Request) {
	acc, ok := s.palmGate(w, r)
	if !ok {
		return
	}
	var req struct {
		Subject string            `json:"subject"`
		Samples [][][]float64     `json:"samples"`
		Verify  [][][]float64     `json:"verify"`
		Meta    map[string]string `json:"meta"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", 400)
		return
	}
	subject := strings.TrimSpace(req.Subject)
	if subject == "" {
		subject = acc.Name
	}
	decode := func(in [][][]float64, what string) ([][]palm.Point, error) {
		out := make([][]palm.Point, 0, len(in))
		for i, raw := range in {
			p, err := points(raw)
			if err != nil {
				return nil, fmt.Errorf("%s %d: %v", what, i, err)
			}
			out = append(out, p)
		}
		return out, nil
	}
	samples, err := decode(req.Samples, "sample")
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	verify, err := decode(req.Verify, "verification frame")
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	st, err := s.hs()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	e, cal, err := st.Enrol(subject, acc.Email, samples, verify, req.Meta, time.Now())
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	writeJSON(w, map[string]any{"subject": e.Subject, "samples": e.Samples,
		"features": palm.FeatureCount, "hand": e.Hand, "calibration": cal,
		"tolerance": e.Tolerance, "conflicts": e.Conflicts})
}

func (s *Server) palmIdentify(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.palmGate(w, r); !ok {
		return
	}
	var req struct {
		Landmarks [][]float64 `json:"landmarks"`
		Threshold float64     `json:"threshold"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	lm, err := points(req.Landmarks)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	th := req.Threshold
	if th <= 0 {
		th = palm.DefaultThreshold
	}
	st, err := s.hs()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	res, err := st.Identify(lm, th)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	writeJSON(w, res)
}

// palmScore reports the distance to EVERY enrolment.
//
// Separate from identify because a false-accept rate can only be computed from impostor scores,
// and those are exactly the distances identify discards.
func (s *Server) palmScore(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.palmGate(w, r); !ok {
		return
	}
	var req struct {
		Landmarks [][]float64 `json:"landmarks"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	lm, err := points(req.Landmarks)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	st, err := s.hs()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	scores, err := st.Score(lm)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	if scores == nil {
		scores = []palm.Scored{}
	}
	writeJSON(w, map[string]any{"scores": scores})
}

func (s *Server) palmEnrolments(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.palmGate(w, r); !ok {
		return
	}
	st, err := s.hs()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	list, err := st.List()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if list == nil {
		list = []handoff.Enrolled{}
	}
	writeJSON(w, map[string]any{"enrolments": list, "threshold": palm.DefaultThreshold,
		"min_margin": handoff.MinMargin, "min_samples": palm.MinSamples,
		"ttl_seconds": int(handoff.TTL.Seconds())})
}

// palmForget deletes an enrolment. An admin may remove anyone's; everyone else only their own —
// a biometric template is not something a colleague gets to drop on your behalf.
func (s *Server) palmForget(w http.ResponseWriter, r *http.Request) {
	acc, ok := s.palmGate(w, r)
	if !ok {
		return
	}
	var req struct{ Subject string }
	json.NewDecoder(r.Body).Decode(&req)
	subject := strings.TrimSpace(req.Subject)
	if subject == "" {
		http.Error(w, "subject required", 400)
		return
	}
	st, err := s.hs()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if acc.Role != "admin" {
		list, _ := st.List()
		mine := false
		for _, e := range list {
			if e.Subject == subject && e.Account == acc.Email {
				mine = true
			}
		}
		if !mine {
			http.Error(w, "you can only forget your own enrolment", 403)
			return
		}
	}
	n, err := st.Forget(subject)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	writeJSON(w, map[string]any{"subject": subject, "removed": n})
}

// ---------------------------------------------------------------- the two gestures

// handoffGrab is the pinch-and-pull: build a capsule of what this agent knows about a topic and
// bind it to the presented hand.
func (s *Server) handoffGrab(w http.ResponseWriter, r *http.Request) {
	acc, ok := s.palmGate(w, r)
	if !ok {
		return
	}
	var req struct {
		Topic     string      `json:"topic"`
		Landmarks [][]float64 `json:"landmarks"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	lm, err := points(req.Landmarks)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	st, err := s.hs()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	now := time.Now()
	c, err := capsule.Build(s.st, acc.Person, req.Topic, now)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	if len(c.Sections) == 0 {
		// Not an error: the person may simply not have worked on this. Saying so is far more
		// useful than a transfer that "succeeds" and delivers nothing.
		writeJSON(w, map[string]any{"ok": false, "stage": "grab",
			"error": fmt.Sprintf("nothing of %s's on %q to hand over", acc.Person, c.Topic)})
		return
	}
	f, who, err := st.Grab(acc.AgentID, c, lm, handoffSecret, now)
	if err != nil {
		code := 500
		if errors.Is(err, handoff.ErrNotRecognised) {
			code = 409
		}
		w.WriteHeader(code)
		writeJSON(w, map[string]any{"ok": false, "stage": "grab", "error": err.Error(), "palm": who})
		return
	}
	s.hop(KindAuto, acc.AgentID, NodeRetriever, "handoff.grab", "", "", 1, c.Topic)
	writeJSON(w, map[string]any{"ok": true, "stage": "grab", "handoff": f.ID, "palm": who,
		"capsule": c.Summary(), "expires": f.Expires})
}

// handoffRelease is the open palm on the other machine: deliver what this hand is carrying to the
// agent signed in here.
func (s *Server) handoffRelease(w http.ResponseWriter, r *http.Request) {
	acc, ok := s.palmGate(w, r)
	if !ok {
		return
	}
	var req struct {
		Landmarks [][]float64 `json:"landmarks"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	lm, err := points(req.Landmarks)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	st, err := s.hs()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	now := time.Now()
	rel, who, err := st.Release(acc.AgentID, lm, handoffSecret, now, func(c capsule.Capsule) (capsule.Applied, error) {
		return capsule.Apply(s.st, c, acc.Person, now)
	})
	if err != nil {
		code := 409 // "not carrying anything", "not you", "already delivered" — all the caller's situation
		if !errors.Is(err, handoff.ErrNotRecognised) && !strings.Contains(err.Error(), "not carrying") &&
			!strings.Contains(err.Error(), "already owns") {
			code = 500
		}
		w.WriteHeader(code)
		writeJSON(w, map[string]any{"ok": false, "stage": "release", "error": err.Error(), "palm": who})
		return
	}
	s.hop(KindAuto, acc.AgentID, NodeRetriever, "handoff.release", "", "", 1, rel.Topic)
	writeJSON(w, map[string]any{"ok": true, "stage": "release", "handoff": rel.ID, "palm": who,
		"from": rel.From, "to": rel.To, "topic": rel.Topic,
		"capsule": rel.Capsule.Summary(), "applied": rel.Applied})
}

func (s *Server) handoffInFlight(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.palmGate(w, r); !ok {
		return
	}
	st, err := s.hs()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	now := time.Now()
	st.Expire(now)
	list, err := st.InFlightList(strings.TrimSpace(r.URL.Query().Get("subject")), now)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if list == nil {
		list = []handoff.InFlight{}
	}
	writeJSON(w, map[string]any{"in_flight": list})
}

// resetHandoffForTest reopens the handoff store against the current data directory.
//
// The store is a process-level singleton (one database, opened once), which is right in
// production and wrong in tests, where each case gets its own temporary directory. Exported only
// within the package and used only by tests.
func resetHandoffForTest() {
	if handoffStore != nil {
		handoffStore.Close()
	}
	handoffStore, handoffErr, handoffSecret = nil, nil, ""
	handoffOnce = sync.Once{}
}
