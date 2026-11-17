package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A one-pixel JPEG is enough: these tests are about who may read a frame, not about the picture.
func jpegFrame() []byte {
	return append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, bytes.Repeat([]byte{0x41}, 64)...)
}

func post(t *testing.T, s *Server, path string, body []byte, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest("POST", path, bytes.NewReader(body))
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

func TestWatchRequiresLogin(t *testing.T) {
	s := testServer(t)
	for _, c := range []struct{ method, path string }{
		{"POST", "/ace/watch/publish"}, {"GET", "/ace/watch/frame"},
		{"GET", "/ace/watch/status"}, {"GET", "/ace/watch/sessions"}, {"POST", "/ace/watch/stop"},
	} {
		w := do(t, s, c.method, c.path, nil, nil)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without a session returned %d, want 401", c.method, c.path, w.Code)
		}
	}
}

func TestWatchPublishAndReadBack(t *testing.T) {
	s := testServer(t)
	h := session(t, s, "owner@example.com", "Owner", nil)

	if w := do(t, s, "GET", "/ace/watch/frame", nil, h); w.Code != 404 {
		t.Errorf("a feed nobody started returned %d, want 404", w.Code)
	}
	if w := post(t, s, "/ace/watch/publish", jpegFrame(), h); w.Code != 200 {
		t.Fatalf("publish returned %d: %s", w.Code, w.Body.String())
	}
	w := do(t, s, "GET", "/ace/watch/frame", nil, h)
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("read back returned %d %s", w.Code, w.Header().Get("Content-Type"))
	}
	// A stale camera frame shown as live is worse than no picture at all.
	if cc := w.Header().Get("Cache-Control"); cc == "" || !bytes.Contains([]byte(cc), []byte("no-store")) {
		t.Errorf("frames are cacheable (%q) — a phone could show a stale picture as live", cc)
	}
	if w := post(t, s, "/ace/watch/stop", nil, h); w.Code != 200 {
		t.Errorf("stop returned %d", w.Code)
	}
	if w := do(t, s, "GET", "/ace/watch/frame", nil, h); w.Code != 404 {
		t.Errorf("after stop the feed returned %d, want 404 — stop must be immediate", w.Code)
	}
}

func TestOnlyJPEGIsStored(t *testing.T) {
	s := testServer(t)
	h := session(t, s, "owner@example.com", "Owner", nil)
	for _, body := range [][]byte{[]byte("<html>not a frame</html>"), {}, {0x00, 0x01, 0x02}} {
		if w := post(t, s, "/ace/watch/publish", body, h); w.Code == 200 {
			t.Errorf("non-JPEG body %q was accepted — this endpoint hands its bytes back as an image", body)
		}
	}
}

// The rule the whole feature rests on.
func TestMemberCannotWatchAnotherPersonsCamera(t *testing.T) {
	s := testServer(t)
	admin := session(t, s, "admin@example.com", "Admin", nil) // first account is the admin
	member := session(t, s, "member@example.com", "Member", admin)
	other := session(t, s, "other@example.com", "Other", admin)

	post(t, s, "/ace/watch/publish", jpegFrame(), other)

	w := do(t, s, "GET", "/ace/watch/frame?of=other@example.com", nil, member)
	if w.Code != http.StatusForbidden {
		t.Errorf("a member read another person's camera and got %d, want 403", w.Code)
	}
	// and must not even be able to learn who is streaming
	if w := do(t, s, "GET", "/ace/watch/sessions", nil, member); w.Code != http.StatusForbidden {
		t.Errorf("a member listed every live camera and got %d, want 403", w.Code)
	}
}

func TestAdminSeesEveryLiveCamera(t *testing.T) {
	s := testServer(t)
	admin := session(t, s, "admin@example.com", "Admin", nil)
	sagar := session(t, s, "sagar@example.com", "Sagar", admin)
	alex := session(t, s, "alex@example.com", "Alex", admin)

	post(t, s, "/ace/watch/publish", jpegFrame(), sagar)
	post(t, s, "/ace/watch/publish", jpegFrame(), alex)

	w := do(t, s, "GET", "/ace/watch/sessions", nil, admin)
	if w.Code != 200 {
		t.Fatalf("sessions returned %d: %s", w.Code, w.Body.String())
	}
	for _, want := range []string{"sagar@example.com", "alex@example.com", "Sagar", "Alex"} {
		if !bytes.Contains(w.Body.Bytes(), []byte(want)) {
			t.Errorf("the admin roster is missing %q: %s", want, w.Body.String())
		}
	}
	// An account with its camera OFF must still be listed, or there is nowhere to press "turn it
	// on" — the roster was built from frames, so an idle camera simply vanished.
	if !bytes.Contains(w.Body.Bytes(), []byte("admin@example.com")) {
		t.Errorf("an account that is not streaming was left out of the roster: %s", w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte(`"live":false`)) {
		t.Error("the roster does not distinguish live cameras from idle ones")
	}
	// and can actually open each one
	for _, who := range []string{"sagar@example.com", "alex@example.com"} {
		f := do(t, s, "GET", "/ace/watch/frame?of="+who, nil, admin)
		if f.Code != 200 {
			t.Errorf("admin reading %s returned %d", who, f.Code)
		}
	}
	// a name nobody is streaming is a 404, not somebody else's picture
	if f := do(t, s, "GET", "/ace/watch/frame?of=nobody@example.com", nil, admin); f.Code != 404 {
		t.Errorf("admin reading an idle account returned %d, want 404", f.Code)
	}
}

// The page has now failed three ways on real devices, and each fix is worth pinning:
//   <img src> straight at the frame endpoint -> 401, because an <img> sends no headers.
//   fetch + ReadableStream + a JS multipart parser -> "Load failed" on iOS Safari.
//   a parser that SEARCHED for \r\n\r\n -> desynced inside JPEG data after a few frames.
// What survived is a native <img> pointed at a ticketed stream: no parser, no headers needed.
func TestWatchPageUsesATicketedNativeStream(t *testing.T) {
	s := testServer(t)
	w := do(t, s, "GET", "/watch", nil, nil)
	body := w.Body.Bytes()

	if !bytes.Contains(body, []byte(`img.src = ` + "`" + `/ace/watch/stream?t=`)) {
		t.Error("the page does not point a native <img> at a ticketed stream")
	}
	// The session token must never travel in a URL: it would land in browser history, in the
	// Referer of anything the page requests, and in the proxy access log. A ticket may, because it
	// authorises one camera for two minutes and nothing else.
	if bytes.Contains(body, []byte("token=${SESSION.token}")) || bytes.Contains(body, []byte("&token=")) {
		t.Error("the session token is being put in a URL")
	}
	// No JS multipart parsing may come back: the browser decodes this format natively, and every
	// attempt to do it by hand failed on a real phone.
	for _, gone := range []string{"getReader()", "parseFrames", "createObjectURL"} {
		if bytes.Contains(body, []byte(gone)) {
			t.Errorf("%q is back in the page — the browser should be decoding the stream, not us", gone)
		}
	}
}

func TestWatchPageIsServed(t *testing.T) {
	s := testServer(t)
	w := do(t, s, "GET", "/watch", nil, nil)
	if w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte("ACE Watch")) {
		t.Fatalf("/watch returned %d", w.Code)
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("[hidden]{display:none !important}")) {
		t.Error("/watch can't hide a [hidden] element")
	}
}

// Streaming must be visible on the machine doing it, and must be opt-in.
func TestJarvisShowsThatItIsStreaming(t *testing.T) {
	s := testServer(t)
	w := do(t, s, "GET", "/jarvis", nil, nil)
	body := w.Body.Bytes()
	if !bytes.Contains(body, []byte("STREAMING")) {
		t.Error("the console gives no on-screen sign that the camera is being streamed")
	}
	if !bytes.Contains(body, []byte(`id="watchBtn" disabled`)) {
		t.Error("streaming should be off and unavailable until the camera is deliberately started")
	}
	if !bytes.Contains(body, []byte("/ace/watch/stop")) {
		t.Error("the console never tells the server to drop the feed")
	}
}

// The stream is the reason the phone is no longer stuck at a couple of frames a second, so its
// shape is worth pinning: one response, many parts, each sliceable without scanning.
func TestWatchStreamPushesFrames(t *testing.T) {
	s := testServer(t)
	h := session(t, s, "owner@example.com", "Owner", nil)
	post(t, s, "/ace/watch/publish", jpegFrame(), h)

	r := httptest.NewRequest("GET", "/ace/watch/stream", nil)
	for k, v := range h {
		r.Header.Set(k, v)
	}
	// The handler blocks until the publisher goes quiet; a deadline keeps the test finite.
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r.WithContext(ctx))

	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "multipart/x-mixed-replace") {
		t.Fatalf("stream Content-Type is %q", ct)
	}
	body := w.Body.String()
	// A viewer joining mid-stream must get the current frame at once, not a blank box.
	if !strings.Contains(body, "--frame") {
		t.Error("the stream sent no part for the frame already published")
	}
	// Content-Length per part is what lets the client slice frames exactly instead of scanning for
	// a boundary that could occur inside JPEG data.
	if !strings.Contains(body, "Content-Length:") {
		t.Error("stream parts carry no Content-Length")
	}
	if !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
		t.Error("a camera stream must not be cacheable")
	}
}

func TestStreamRespectsTheSameAccessRules(t *testing.T) {
	s := testServer(t)
	admin := session(t, s, "admin@example.com", "Admin", nil)
	member := session(t, s, "member@example.com", "Member", admin)
	other := session(t, s, "other@example.com", "Other", admin)
	post(t, s, "/ace/watch/publish", jpegFrame(), other)

	if w := do(t, s, "GET", "/ace/watch/stream?of=other@example.com", nil, member); w.Code != http.StatusForbidden {
		t.Errorf("a member streamed another person's camera and got %d, want 403", w.Code)
	}
	if w := do(t, s, "GET", "/ace/watch/stream", nil, nil); w.Code != http.StatusUnauthorized {
		t.Errorf("an unauthenticated stream returned %d, want 401", w.Code)
	}
}

// A slow viewer must never hold up the publisher or the other viewers.
func TestSlowViewerDoesNotBlockPublishing(t *testing.T) {
	s := testServer(t)
	h := session(t, s, "owner@example.com", "Owner", nil)
	_, stop := subscribe("owner@example.com") // a subscriber that never reads its channel
	defer stop()

	done := make(chan struct{})
	go func() {
		for i := 0; i < 20; i++ {
			post(t, s, "/ace/watch/publish", jpegFrame(), h)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("publishing stalled behind a viewer that stopped reading — frames must be dropped, not queued")
	}
}

func TestRemoteCameraControl(t *testing.T) {
	s := testServer(t)
	admin := session(t, s, "admin@example.com", "Admin", nil)
	sagar := session(t, s, "sagar@example.com", "Sagar", admin)

	// a command for yourself
	if w := do(t, s, "POST", "/ace/watch/control", map[string]string{"camera": "off"}, sagar); w.Code != 200 {
		t.Fatalf("self control returned %d: %s", w.Code, w.Body.String())
	}
	// ...arrives in the response to the next frame, so an "off" acts within one frame
	w := post(t, s, "/ace/watch/publish", jpegFrame(), sagar)
	if !bytes.Contains(w.Body.Bytes(), []byte(`"camera":"off"`)) {
		t.Errorf("the publish response did not carry the pending command: %s", w.Body.String())
	}
	// commands are consumed, not queued: a backlog of stale on/off is worse than none
	w = post(t, s, "/ace/watch/publish", jpegFrame(), sagar)
	if bytes.Contains(w.Body.Bytes(), []byte(`"camera":"off"`)) {
		t.Error("the command was delivered twice — commands must be consumed on read")
	}

	// an admin may turn someone else's camera on; the idle poll is how that one lands
	if w := do(t, s, "POST", "/ace/watch/control",
		map[string]string{"of": "sagar@example.com", "camera": "on"}, admin); w.Code != 200 {
		t.Fatalf("admin control returned %d: %s", w.Code, w.Body.String())
	}
	w = do(t, s, "GET", "/ace/watch/command", nil, sagar)
	if !bytes.Contains(w.Body.Bytes(), []byte(`"camera":"on"`)) {
		t.Errorf("the idle poll did not deliver the command: %s", w.Body.String())
	}
}

func TestMemberCannotControlAnotherCamera(t *testing.T) {
	s := testServer(t)
	admin := session(t, s, "admin@example.com", "Admin", nil)
	member := session(t, s, "member@example.com", "Member", admin)

	// Turning someone else's camera ON is the more serious direction, so it gets the same gate
	// as watching them.
	for _, cmd := range []string{"on", "off"} {
		w := do(t, s, "POST", "/ace/watch/control",
			map[string]string{"of": "admin@example.com", "camera": cmd}, member)
		if w.Code != http.StatusForbidden {
			t.Errorf("a member turned another camera %s and got %d, want 403", cmd, w.Code)
		}
	}
	if w := do(t, s, "POST", "/ace/watch/control", map[string]string{"camera": "sideways"}, member); w.Code != 400 {
		t.Errorf("a nonsense command returned %d, want 400", w.Code)
	}
}


// iOS Safari cannot consume a streaming fetch — it reported "Load failed" after the server had
// written 3-5 frames. A plain <img> renders multipart natively but sends no headers, so the stream
// has to be openable with a short-lived ticket instead.
func TestViewingTicketOpensTheStream(t *testing.T) {
	s := testServer(t)
	admin := session(t, s, "admin@example.com", "Admin", nil)
	sagar := session(t, s, "sagar@example.com", "Sagar", admin)
	post(t, s, "/ace/watch/publish", jpegFrame(), sagar)

	w := do(t, s, "POST", "/ace/watch/ticket", map[string]string{"of": "sagar@example.com"}, admin)
	if w.Code != 200 {
		t.Fatalf("ticket returned %d: %s", w.Code, w.Body.String())
	}
	var tk struct{ Ticket string }
	json.Unmarshal(w.Body.Bytes(), &tk)
	if tk.Ticket == "" {
		t.Fatal("no ticket issued")
	}

	// the ticket alone opens the stream — no headers, exactly as an <img> would
	r := httptest.NewRequest("GET", "/ace/watch/stream?t="+tk.Ticket, nil)
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	sw := httptest.NewRecorder()
	s.Handler().ServeHTTP(sw, r.WithContext(ctx))
	if !strings.HasPrefix(sw.Header().Get("Content-Type"), "multipart/x-mixed-replace") {
		t.Fatalf("ticketed stream returned %d %s", sw.Code, sw.Header().Get("Content-Type"))
	}
	if !bytes.Contains(sw.Body.Bytes(), []byte("--frame")) {
		t.Error("the ticketed stream carried no frame")
	}

	// a ticket is not a session: made up or expired, it opens nothing
	bad := httptest.NewRequest("GET", "/ace/watch/stream?t=deadbeef", nil)
	bw := httptest.NewRecorder()
	s.Handler().ServeHTTP(bw, bad)
	if bw.Code != http.StatusUnauthorized {
		t.Errorf("an invalid ticket returned %d, want 401", bw.Code)
	}
}

// A ticket must not become a way around the rule that members watch only themselves.
func TestMemberCannotGetATicketForAnotherCamera(t *testing.T) {
	s := testServer(t)
	admin := session(t, s, "admin@example.com", "Admin", nil)
	member := session(t, s, "member@example.com", "Member", admin)
	w := do(t, s, "POST", "/ace/watch/ticket", map[string]string{"of": "admin@example.com"}, member)
	if w.Code != http.StatusForbidden {
		t.Errorf("a member got a ticket for another camera: %d %s", w.Code, w.Body.String())
	}
}

// A dead button looked exactly like a working one: the label overlay sat above the control and
// swallowed every tap, so the server saw zero control requests and no error anywhere. Decorative
// overlays must never take clicks.
func TestTileOverlaysDoNotSwallowTaps(t *testing.T) {
	s := testServer(t)
	body := do(t, s, "GET", "/watch", nil, nil).Body.Bytes()

	if !bytes.Contains(body, []byte(".feed .liveTag,.feed .who,.feed .placeholder,.feed .offTag{z-index:4;pointer-events:none}")) {
		t.Error("tile overlays can still intercept taps on the control button")
	}
	// The control must also not be listed among the decorative overlays: that blanket rule was
	// overridden by a later, equally specific z-index and left the button underneath.
	if bytes.Contains(body, []byte(".feed .ctl,.feed .placeholder")) {
		t.Error(".ctl is back in the decorative-overlay rule")
	}
	if !bytes.Contains(body, []byte(".feed .ctl{position:absolute;right:11px;top:11px;z-index:9}")) {
		t.Error("the control is not stacked above the overlays")
	}
	// and a tap must leave a trace even when it produces no request
	if !bytes.Contains(body, []byte("camera ${b.dataset.cam} pressed")) {
		t.Error("button presses are not reported, so a dead button is invisible again")
	}
}

// Starting a camera takes ~30s from cold (a 10MB hand model, then the device). The roster has to
// distinguish "no machine is listening" from "a machine is listening and working on it", or the UI
// can only offer a timeout that looks the same as a bug.
func TestRosterReportsWhetherAConsoleIsListening(t *testing.T) {
	s := testServer(t)
	admin := session(t, s, "admin@example.com", "Admin", nil)
	sagar := session(t, s, "sagar@example.com", "Sagar", admin)

	// nobody has polled yet
	w := do(t, s, "GET", "/ace/watch/sessions", nil, admin)
	if !bytes.Contains(w.Body.Bytes(), []byte(`"listening":false`)) {
		t.Fatalf("a console that never checked in is not reported as absent: %s", w.Body.String())
	}
	// the console checks in for commands
	do(t, s, "GET", "/ace/watch/command", nil, sagar)
	w = do(t, s, "GET", "/ace/watch/sessions", nil, admin)
	if !bytes.Contains(w.Body.Bytes(), []byte(`"listening":true`)) {
		t.Errorf("a console that just polled is not reported as connected: %s", w.Body.String())
	}
}

func TestClientErrorsAreAccepted(t *testing.T) {
	s := testServer(t)
	h := session(t, s, "owner@example.com", "Owner", nil)
	w := do(t, s, "POST", "/ace/watch/clienterror",
		map[string]string{"message": "stream desynchronised at byte 0", "ua": "iPhone"}, h)
	if w.Code != 200 {
		t.Fatalf("client error report returned %d", w.Code)
	}
	if w := do(t, s, "POST", "/ace/watch/clienterror", map[string]string{"message": "x"}, nil); w.Code != 401 {
		t.Errorf("unauthenticated report returned %d, want 401", w.Code)
	}
}

// The parser bug that made the live feed fail: JPEG payloads contain \r\n\r\n, so a client that
// searches for it loses sync. The stream format must let a client parse without ever scanning.
func TestStreamPartsAreParsableWithoutScanning(t *testing.T) {
	s := testServer(t)
	h := session(t, s, "owner@example.com", "Owner", nil)
	post(t, s, "/ace/watch/publish", jpegFrame(), h)

	r := httptest.NewRequest("GET", "/ace/watch/stream", nil)
	for k, v := range h {
		r.Header.Set(k, v)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r.WithContext(ctx))

	body := w.Body.Bytes()
	// every part must begin exactly at the boundary, with the length before the body
	if !bytes.HasPrefix(body, []byte("\r\n--frame\r\n")) {
		t.Fatalf("the stream does not start at a boundary: %q", body[:min(40, len(body))])
	}
	head := body[:bytes.Index(body, []byte("\r\n\r\n"))]
	if !bytes.Contains(head, []byte("Content-Length:")) {
		t.Error("the length must arrive before the body, or a client has to scan for the next boundary")
	}
}
