package api

import (
	"bytes"
	"encoding/json"
	"math"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"ace/internal/backend"
	"ace/internal/palm"
	"ace/internal/store"
)

// What this covers that the package tests cannot: that the routes exist, that they refuse an
// unauthenticated caller, that landmarks survive JSON as [x,y,z] triples, and that a malformed
// hand comes back as a 400 rather than a 500.

func testServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	st, err := backend.Open(backend.Config{Kind: "embedded", DBPath: filepath.Join(dir, "ace.db")})
	if err != nil {
		t.Skipf("no embedded backend available here: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	s := New(st, "")
	s.SetDataDir(dir)
	// The handoff store is opened once per process; point it at this test's directory.
	resetHandoffForTest()
	return s
}

func do(t *testing.T, s *Server, method, path string, body any, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		json.NewEncoder(&buf).Encode(body)
	}
	r := httptest.NewRequest(method, path, &buf)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

// login through the real onboarding path, so the token is one the real _account accepts.
//
// Only the FIRST account ever created is auto-approved (it becomes the admin); everyone after it
// lands in the approval queue with no token. That is worth knowing beyond these tests: on a
// deployed ACE, a colleague cannot receive a handoff until an admin has approved them, because
// until then they have no session for the gesture to land in.
func session(t *testing.T, s *Server, email, name string, admin map[string]string) map[string]string {
	t.Helper()
	login := func() (token, status string) {
		w := do(t, s, "POST", "/ace/login", map[string]string{"email": email, "name": name, "department": "tech"}, nil)
		var out struct {
			Token  string `json:"token"`
			Status string `json:"status"`
		}
		json.Unmarshal(w.Body.Bytes(), &out)
		return out.Token, out.Status
	}
	tok, status := login()
	if tok == "" && status == "pending" {
		if admin == nil {
			t.Fatalf("%s is pending and no admin session was passed to approve it", email)
		}
		w := do(t, s, "POST", "/ace/admin/approve", map[string]string{"email": email}, admin)
		if w.Code != 200 {
			t.Fatalf("approving %s: %d %s", email, w.Code, w.Body.String())
		}
		tok, _ = login()
	}
	if tok == "" {
		t.Fatalf("no session for %s", email)
	}
	return map[string]string{"X-Ace-Token": tok, "Content-Type": "application/json"}
}

// --- hands, same shapes as the handoff package's fixtures ---

var shapes = map[string][5]float64{
	"alice": {1.00, 1.00, 1.00, 1.00, 1.00},
	"bob":   {1.35, 0.78, 1.05, 1.25, 0.72},
}
var splay = map[string]float64{"alice": 1.00, "bob": 1.30}

func handOf(name string, pose int64) [][]float64 {
	f, sp := shapes[name], splay[name]
	pts := [][3]float64{{0, 0, 0}}
	base := [3]float64{-0.022 * sp, 0.030, 0.004}
	for i := 0; i < 4; i++ {
		x := float64(i)
		pts = append(pts, [3]float64{base[0] - 0.014*x*f[0], base[1] + 0.017*x*f[0], base[2] + 0.002*x})
	}
	for k, x0 := range []float64{-0.008, 0.008, 0.023, 0.037} {
		mcp := [3]float64{x0 * sp, 0.072, 0}
		L := (0.042 - 0.006*float64(k)) * f[k+1]
		for i := 0; i < 4; i++ {
			pts = append(pts, [3]float64{mcp[0], mcp[1] + L*float64(i)/3.0, mcp[2] - 0.002*float64(i)})
		}
	}
	pr := rand.New(rand.NewSource(pose*977 + 13))
	a, b := -0.5+pr.Float64(), -0.4+pr.Float64()*0.8
	jit := rand.New(rand.NewSource(pose*131 + 1))
	out := make([][]float64, 0, len(pts))
	for _, p := range pts {
		x, y, z := p[0], p[1], p[2]
		y2, z2 := y*math.Cos(a)-z*math.Sin(a), y*math.Sin(a)+z*math.Cos(a)
		x2, z3 := x*math.Cos(b)+z2*math.Sin(b), -x*math.Sin(b)+z2*math.Cos(b)
		out = append(out, []float64{x2 + 0.3 + jit.NormFloat64()*0.0015,
			y2 + 0.1 + jit.NormFloat64()*0.0015, z3 - 0.5 + jit.NormFloat64()*0.0015})
	}
	return out
}

func handSamples(name string, n int) [][][]float64 {
	var out [][][]float64
	for p := int64(0); p < int64(n); p++ {
		out = append(out, handOf(name, p))
	}
	return out
}

func TestPalmRoutesRequireLogin(t *testing.T) {
	s := testServer(t)
	for _, c := range []struct{ method, path string }{
		{"POST", "/ace/palm/enrol"},
		{"POST", "/ace/palm/identify"},
		{"POST", "/ace/palm/score"},
		{"GET", "/ace/palm/enrolments"},
		{"POST", "/ace/palm/forget"},
		{"POST", "/ace/handoff/grab"},
		{"POST", "/ace/handoff/release"},
		{"GET", "/ace/handoff/in-flight"},
	} {
		w := do(t, s, c.method, c.path, map[string]any{}, nil)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without a session returned %d, want 401", c.method, c.path, w.Code)
		}
	}
}

func TestPalmPageIsServed(t *testing.T) {
	s := testServer(t)
	w := do(t, s, "GET", "/palm", nil, nil)
	if w.Code != 200 {
		t.Fatalf("/palm returned %d", w.Code)
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("Palm Enrolment")) {
		t.Error("/palm did not serve the enrolment console")
	}
	// It is served by ACE itself, so it must use ACE's own session — not a second login.
	if !bytes.Contains(w.Body.Bytes(), []byte(`const SKEY = "ace2.session"`)) {
		t.Error("the page should share the ACE console's session key now that ACE serves it")
	}
}

func TestJarvisPageIsServed(t *testing.T) {
	s := testServer(t)
	w := do(t, s, "GET", "/jarvis", nil, nil)
	if w.Code != 200 {
		t.Fatalf("/jarvis returned %d", w.Code)
	}
	for _, want := range []string{"Jarvis Handoff", "/ace/handoff/grab", "/ace/handoff/release", "worldLandmarks"} {
		if !bytes.Contains(w.Body.Bytes(), []byte(want)) {
			t.Errorf("/jarvis is missing %q", want)
		}
	}
	// The gesture layer must send METRIC landmarks, because that is what /palm enrols with.
	// Sending the image-space set would build a signature no enrolment can match, and the failure
	// would look like the biometric rejecting the right person.
	if !bytes.Contains(w.Body.Bytes(), []byte("triples(world)")) {
		t.Error("/jarvis should post world landmarks, not image landmarks")
	}
}

// Two regressions worth a permanent guard, both found in live use rather than in a test.
func TestPagesHideAndRevalidate(t *testing.T) {
	s := testServer(t)
	for _, path := range []string{"/palm", "/jarvis"} {
		w := do(t, s, "GET", path, nil, nil)
		if w.Code != 200 {
			t.Fatalf("%s returned %d", path, w.Code)
		}
		// `.veil{display:grid}` outranks the browser's `[hidden]{display:none}`, so the camera
		// prompt stayed painted over the running UI until this rule existed.
		if !bytes.Contains(w.Body.Bytes(), []byte("[hidden]{display:none !important}")) {
			t.Errorf("%s can't hide a [hidden] element — the camera veil will sit over the page", path)
		}
		// Without revalidation a deploy is invisible: the browser served a cached page and the
		// live log showed text that had already been deleted from the source.
		if cc := w.Header().Get("Cache-Control"); !strings.Contains(cc, "no-cache") {
			t.Errorf("%s Cache-Control is %q — an updated deploy would not reach an open browser", path, cc)
		}
		// The page must be able to say which build it is.
		if bytes.Contains(w.Body.Bytes(), []byte("__BUILD__")) {
			t.Errorf("%s build placeholder was never stamped", path)
		}
		if !bytes.Contains(w.Body.Bytes(), []byte("build ")) {
			t.Errorf("%s carries no build stamp", path)
		}
	}
}

// The receiving machine fired a GRAB when someone opened their palm to collect: raising a hand
// passes through a pinch-like pose, and a hand receding in those same frames completes the pull.
// Two guards came out of that, and both live in the page.
func TestJarvisDoesNotGrabOnAReceivingMachine(t *testing.T) {
	s := testServer(t)
	w := do(t, s, "GET", "/jarvis", nil, nil)
	body := w.Body.Bytes()
	// a machine with nothing typed is a receiver and must not arm the lift at all
	if !bytes.Contains(body, []byte(`const armed = el("topic").value.trim().length > 0`)) {
		t.Error("the pull is not gated on there being something to hand over")
	}
	if !bytes.Contains(body, []byte("&& armed")) {
		t.Error("the pull branch does not consult the armed flag")
	}
	// and an accidental brush of thumb to index must not count as a deliberate pinch
	if !bytes.Contains(body, []byte("ts - G.pinchAt > 260")) {
		t.Error("no settling time before a pinch can start lifting")
	}
	// the arrival has to be visible on a machine that never lifted anything
	if !bytes.Contains(body, []byte("Orb.receive(")) {
		t.Error("no arrival animation on the receiving side")
	}
	if !bytes.Contains(body, []byte("Memory received")) {
		t.Error("the receiver is never told, on the stage, that knowledge landed")
	}
}

func TestMalformedHandIsFourHundred(t *testing.T) {
	s := testServer(t)
	h := session(t, s, "tester@example.com", "Tester", nil)
	for _, body := range []any{
		map[string]any{"landmarks": [][]float64{{0, 0, 0}}},
		map[string]any{"landmarks": [][]float64{}},
		map[string]any{},
	} {
		w := do(t, s, "POST", "/ace/palm/identify", body, h)
		if w.Code != http.StatusBadRequest {
			t.Errorf("identify with %v returned %d, want 400", body, w.Code)
		}
	}
}

func TestEnrolIdentifyScoreOverHTTP(t *testing.T) {
	s := testServer(t)
	h := session(t, s, "tester@example.com", "Tester", nil)

	w := do(t, s, "POST", "/ace/palm/enrol",
		map[string]any{"subject": "alice", "samples": handSamples("alice", 3)}, h)
	if w.Code != http.StatusBadRequest {
		t.Errorf("enrolling from 3 samples returned %d, want 400", w.Code)
	}

	for _, name := range []string{"alice", "bob"} {
		w := do(t, s, "POST", "/ace/palm/enrol", map[string]any{
			"subject": name, "samples": handSamples(name, 8),
			"meta": map[string]string{"hand": "Right"}}, h)
		if w.Code != 200 {
			t.Fatalf("enrol %s: %d %s", name, w.Code, w.Body.String())
		}
		var out struct {
			Subject  string `json:"subject"`
			Samples  int    `json:"samples"`
			Features int    `json:"features"`
		}
		json.Unmarshal(w.Body.Bytes(), &out)
		if out.Subject != name || out.Samples != 8 || out.Features != palm.FeatureCount {
			t.Errorf("enrol %s returned %+v", name, out)
		}
	}

	w = do(t, s, "GET", "/ace/palm/enrolments", nil, h)
	var roster struct {
		Enrolments []struct {
			Subject string `json:"subject"`
			Samples int    `json:"samples"`
		} `json:"enrolments"`
		Threshold float64 `json:"threshold"`
		MinMargin float64 `json:"min_margin"`
	}
	json.Unmarshal(w.Body.Bytes(), &roster)
	if len(roster.Enrolments) != 2 {
		t.Fatalf("roster has %d entries: %s", len(roster.Enrolments), w.Body.String())
	}
	if roster.Threshold <= 0 || roster.MinMargin <= 0 {
		t.Error("the roster must publish the operating point the page gates on")
	}
	// The template must not travel with the roster — it IS the biometric.
	if bytes.Contains(w.Body.Bytes(), []byte(`"mean"`)) || bytes.Contains(w.Body.Bytes(), []byte(`"spread"`)) {
		t.Error("the enrolment roster leaked the feature template")
	}

	w = do(t, s, "POST", "/ace/palm/score", map[string]any{"landmarks": handOf("bob", 40)}, h)
	var sc struct{ Scores []palm.Scored }
	json.Unmarshal(w.Body.Bytes(), &sc)
	if len(sc.Scores) != 2 {
		t.Fatalf("score returned %d distances, want one per enrolment: %s", len(sc.Scores), w.Body.String())
	}
	if sc.Scores[0].Distance > sc.Scores[1].Distance {
		t.Error("score must come back nearest-first")
	}
}

func TestGrabWithNothingToSendSaysSo(t *testing.T) {
	s := testServer(t)
	h := session(t, s, "tester@example.com", "Tester", nil)
	do(t, s, "POST", "/ace/palm/enrol", map[string]any{
		"subject": "alice", "samples": handSamples("alice", 8)}, h)

	// A fresh store holds no documents, so there is nothing of this person's to hand over. That is
	// reported as a refusal with a reason, not as a transfer that succeeds and delivers nothing.
	w := do(t, s, "POST", "/ace/handoff/grab",
		map[string]any{"topic": "incentive engine", "landmarks": handOf("alice", 50)}, h)
	var out struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	json.Unmarshal(w.Body.Bytes(), &out)
	if out.OK {
		t.Error("grab claimed success with an empty knowledge store")
	}
	if out.Error == "" {
		t.Error("grab must say why there was nothing to hand over")
	}
}

func TestGrabAndReleaseBetweenTwoAgents(t *testing.T) {
	s := testServer(t)
	sender := session(t, s, "sagar@example.com", "Sagar", nil) // first account -> admin
	receiver := session(t, s, "alex@example.com", "Alex", sender)

	// give the sender something to hand over
	if err := s.st.PutDoc("u1", "code-focus", "core-api", "Sagar",
		"reworked the incentive reserve guard and the budget consumption path", "2026-09-20T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	do(t, s, "POST", "/ace/palm/enrol", map[string]any{
		"subject": "alice", "samples": handSamples("alice", 8)}, sender)

	w := do(t, s, "POST", "/ace/handoff/grab",
		map[string]any{"topic": "incentive reserve", "landmarks": handOf("alice", 50)}, sender)
	var grabbed struct {
		OK      bool   `json:"ok"`
		Handoff string `json:"handoff"`
		Error   string `json:"error"`
	}
	json.Unmarshal(w.Body.Bytes(), &grabbed)
	if !grabbed.OK {
		t.Fatalf("grab failed: %d %s", w.Code, w.Body.String())
	}

	w = do(t, s, "GET", "/ace/handoff/in-flight", nil, sender)
	if !bytes.Contains(w.Body.Bytes(), []byte(grabbed.Handoff)) {
		t.Errorf("capsule %s not listed in flight: %s", grabbed.Handoff, w.Body.String())
	}

	// released by the SAME hand, into the agent signed in on the other machine
	w = do(t, s, "POST", "/ace/handoff/release", map[string]any{"landmarks": handOf("alice", 51)}, receiver)
	var rel struct {
		OK      bool   `json:"ok"`
		To      string `json:"to"`
		From    string `json:"from"`
		Applied struct{ Added int } `json:"applied"`
	}
	json.Unmarshal(w.Body.Bytes(), &rel)
	if !rel.OK || rel.Applied.Added == 0 {
		t.Fatalf("release failed or delivered nothing: %d %s", w.Code, w.Body.String())
	}

	// and it landed as handed-over knowledge, under the receiver, not as their own work
	hits, err := s.st.Search("incentive reserve", map[string]bool{"Alex": true}, 10)
	if err != nil {
		t.Fatal(err)
	}
	var handed int
	for _, hit := range hits {
		if hit.Kind == "handoff" {
			handed++
			if hit.Person != "Alex" {
				t.Errorf("handed doc stored under %q", hit.Person)
			}
			if !bytes.Contains([]byte(hit.Text), []byte("handed over by Sagar")) {
				t.Errorf("provenance missing: %q", hit.Text)
			}
		}
		if hit.Kind == "code-focus" && hit.Person == "Alex" {
			t.Error("the sender's own-work doc was copied under the receiver's name — that would make their agent claim it")
		}
	}
	if handed == 0 {
		t.Error("nothing reached the receiver's knowledge")
	}

	// a second release must find nothing left to collect
	w = do(t, s, "POST", "/ace/handoff/release", map[string]any{"landmarks": handOf("alice", 52)}, receiver)
	if w.Code != http.StatusConflict {
		t.Errorf("releasing twice returned %d, want 409", w.Code)
	}
}

func TestForgetOnlyYourOwnEnrolment(t *testing.T) {
	s := testServer(t)
	admin := session(t, s, "first@example.com", "First", nil) // the first account is the admin
	other := session(t, s, "second@example.com", "Second", admin)

	do(t, s, "POST", "/ace/palm/enrol", map[string]any{
		"subject": "alice", "samples": handSamples("alice", 8)}, admin)

	w := do(t, s, "POST", "/ace/palm/forget", map[string]any{"subject": "alice"}, other)
	if w.Code == 200 {
		t.Error("a colleague was allowed to delete someone else's biometric template")
	}
	w = do(t, s, "POST", "/ace/palm/forget", map[string]any{"subject": "alice"}, admin)
	if w.Code != 200 {
		t.Errorf("the enrolling account could not forget its own enrolment: %d %s", w.Code, w.Body.String())
	}
}

var _ = store.Hit{}
