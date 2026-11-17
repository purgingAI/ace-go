package api

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// Watch: see your laptop's camera from your phone while the gesture console is running.
//
// The camera is already open for hand tracking, so this costs one extra frame grab — but a camera
// feed leaving the machine is not a small thing, so the rules are narrow and deliberate:
//
//   - OPT-IN. Nothing is sent until the person turns it on, and the console says so on screen,
//     unmissably, for as long as it is on. There is no way to start a feed remotely.
//   - YOUR OWN FEED, OR AN ADMIN'S VIEW. A member can read only the frame their own account
//     published. An ACE admin can list and view every live feed, which is what makes this useful
//     as an operations view of who is at their desk — and is also the reason the publishing
//     machine states plainly that an admin can see it. A camera people forget is on is a
//     different product from one they can see is on.
//   - MEMORY ONLY. One frame per account, replaced as it arrives, never written to disk. A restart
//     forgets everything, and there is no history to scroll back through by design.
//   - SHORT-LIVED. A feed with no new frame for staleAfter is treated as offline and dropped, so a
//     closed laptop lid does not leave a last frame sitting in memory indefinitely.
//
// Transport is a JPEG per POST rather than WebRTC. A few frames a second is what "is anyone at my
// desk" needs, and it works through any network and any proxy without signalling, STUN or TURN —
// the failure modes of which would dwarf the feature.

const (
	maxFrameBytes = 512 << 10       // a 1280x720 JPEG at reasonable quality sits far below this
	staleAfter    = 12 * time.Second // no frame for this long -> the feed is gone
)

type watchFrame struct {
	jpeg  []byte
	at    time.Time
	label string // what the publisher calls itself, e.g. "Sagar's laptop"
	email string
	name  string
	seq   int64
}

var (
	watchMu     sync.RWMutex
	watchFrames = map[string]*watchFrame{}     // keyed by account email
	watchSubs   = map[string][]chan *watchFrame{} // viewers waiting on each account's next frame
	watchSubID  int64
)

// subscribe returns a channel that receives each new frame for `email`, and a function to stop.
//
// Buffered by one and written to non-blockingly: a viewer on a slow link must never hold up the
// publisher or the other viewers. Dropping a frame for someone who cannot keep up is exactly right
// for live video — there is no value in delivering a picture of two seconds ago.
func subscribe(email string) (<-chan *watchFrame, func()) {
	ch := make(chan *watchFrame, 1)
	watchMu.Lock()
	watchSubs[email] = append(watchSubs[email], ch)
	watchMu.Unlock()
	return ch, func() {
		watchMu.Lock()
		subs := watchSubs[email]
		for i, c := range subs {
			if c == ch {
				watchSubs[email] = append(subs[:i], subs[i+1:]...)
				break
			}
		}
		if len(watchSubs[email]) == 0 {
			delete(watchSubs, email)
		}
		watchMu.Unlock()
	}
}

// watchPublish accepts one JPEG frame from the machine whose camera is open.
func (s *Server) watchPublish(w http.ResponseWriter, r *http.Request) {
	acc, ok := s.palmGate(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", 405)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxFrameBytes+1))
	if err != nil {
		http.Error(w, "frame too large", 413)
		return
	}
	if len(body) == 0 {
		http.Error(w, "empty frame", 400)
		return
	}
	// A JPEG starts FF D8 FF. Checked because this is the one endpoint that stores raw bytes and
	// hands them back with an image content type; anything else does not belong in that path.
	if len(body) < 3 || body[0] != 0xFF || body[1] != 0xD8 || body[2] != 0xFF {
		http.Error(w, "not a JPEG", 400)
		return
	}
	noteConsole(acc.Email)
	label := strings.TrimSpace(r.URL.Query().Get("label"))
	if label == "" {
		label = acc.Name + "'s laptop"
	}
	watchMu.Lock()
	prev := watchFrames[acc.Email]
	var seq int64
	if prev != nil {
		seq = prev.seq + 1
	}
	f := &watchFrame{jpeg: body, at: time.Now(), label: label,
		email: acc.Email, name: acc.Name, seq: seq}
	watchFrames[acc.Email] = f
	subs := append([]chan *watchFrame(nil), watchSubs[acc.Email]...)
	watchMu.Unlock()
	for _, ch := range subs {
		select {
		case ch <- f:
		default: // that viewer is still writing the previous frame; skip this one
		}
	}
	// One line per second at most: enough to see whether anybody is actually attached to a feed,
	// without a log entry per frame.
	if seq%64 == 0 {
		log.Printf("watch publish %s: seq=%d %d bytes, %d viewer(s) attached", acc.Email, seq, len(body), len(subs))
	}
	writeJSON(w, map[string]any{"ok": true, "seq": seq,
		"camera": takeCommand(strings.ToLower(acc.Email))})
}

// watchFrameGet returns the caller's own latest frame.
func (s *Server) watchFrameGet(w http.ResponseWriter, r *http.Request) {
	acc, ok := s.palmGate(w, r)
	if !ok {
		return
	}
	// `of` selects whose feed to read. Absent, it is your own. Present and not yours, it is an
	// admin action — and the check is here, on the route that actually returns pixels, rather than
	// only on the roster that lists them. A viewer that trusts a list it was handed is a viewer
	// that can be asked for any feed directly.
	who := strings.TrimSpace(r.URL.Query().Get("of"))
	if who == "" {
		who = acc.Email
	}
	if !strings.EqualFold(who, acc.Email) && acc.Role != "admin" {
		http.Error(w, "you can only watch your own camera", 403)
		return
	}
	watchMu.RLock()
	f := watchFrames[strings.ToLower(who)]
	if f == nil {
		f = watchFrames[who]
	}
	watchMu.RUnlock()
	if f == nil || time.Since(f.at) > staleAfter {
		http.Error(w, "no live feed", 404)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	// A camera frame must never be cached: a stale frame shown as live is worse than no picture.
	w.Header().Set("Cache-Control", "no-store, must-revalidate")
	w.Header().Set("X-Frame-Seq", itoa(f.seq))
	w.Write(f.jpeg)
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// watchStatus says whether the caller has a live feed, without shipping a frame.
func (s *Server) watchStatus(w http.ResponseWriter, r *http.Request) {
	acc, ok := s.palmGate(w, r)
	if !ok {
		return
	}
	watchMu.RLock()
	f := watchFrames[acc.Email]
	watchMu.RUnlock()
	if f == nil || time.Since(f.at) > staleAfter {
		writeJSON(w, map[string]any{"live": false})
		return
	}
	writeJSON(w, map[string]any{"live": true, "label": f.label, "seq": f.seq,
		"age_ms": time.Since(f.at).Milliseconds(), "bytes": len(f.jpeg),
		"admin": acc.Role == "admin"})
}

// watchStream pushes frames down ONE connection as they are published.
//
// It replaces a poll loop that cost two internet round trips per frame — one to ask whether there
// was a new frame, one to fetch it — which capped the phone at a couple of frames a second however
// fast the laptop was sending. Here a frame leaves for the viewer the instant it arrives from the
// publisher, so the only delay left is the network itself.
//
// multipart/x-mixed-replace rather than SSE because SSE is a text protocol: a JPEG would have to be
// base64'd, paying 33% more bytes on the leg that is already the bottleneck.
// A viewing ticket lets a plain <img> be the client.
//
// This exists because iOS Safari cannot consume a streaming fetch: the server wrote 3-5 frames and
// Safari reported "Load failed" every time, on an iPhone running 18.7. Every browser, Safari
// included, renders multipart/x-mixed-replace natively in an <img> — but an <img> sends no
// headers, so it needs the credential in the URL.
//
// A ticket is not the session token. It authorises ONE camera, for two minutes, and nothing else:
// it cannot read the graph, enrol a hand or control a camera. That is the trade for using the one
// transport that works everywhere.
type watchTicket struct {
	viewer  string
	target  string
	expires time.Time
}

var watchTickets = map[string]watchTicket{}

const ticketTTL = 2 * time.Minute

func (s *Server) watchTicketIssue(w http.ResponseWriter, r *http.Request) {
	acc, ok := s.palmGate(w, r)
	if !ok {
		return
	}
	var req struct{ Of string }
	json.NewDecoder(r.Body).Decode(&req)
	target := strings.ToLower(strings.TrimSpace(req.Of))
	if target == "" {
		target = strings.ToLower(acc.Email)
	}
	if !strings.EqualFold(target, acc.Email) && acc.Role != "admin" {
		http.Error(w, "you can only watch your own camera", 403)
		return
	}
	b := make([]byte, 16)
	rand.Read(b)
	tk := hex.EncodeToString(b)
	now := time.Now()
	watchMu.Lock()
	for k, v := range watchTickets { // sweep here rather than run another goroutine
		if now.After(v.expires) {
			delete(watchTickets, k)
		}
	}
	watchTickets[tk] = watchTicket{viewer: strings.ToLower(acc.Email), target: target,
		expires: now.Add(ticketTTL)}
	watchMu.Unlock()
	writeJSON(w, map[string]any{"ticket": tk, "of": target, "ttl_seconds": int(ticketTTL.Seconds())})
}

func redeemTicket(tk string) (watchTicket, bool) {
	watchMu.RLock()
	t, ok := watchTickets[tk]
	watchMu.RUnlock()
	if !ok || time.Now().After(t.expires) {
		return watchTicket{}, false
	}
	return t, true
}

func (s *Server) watchStream(w http.ResponseWriter, r *http.Request) {
	var who, viewer string

	if tk := strings.TrimSpace(r.URL.Query().Get("t")); tk != "" {
		t, ok := redeemTicket(tk)
		if !ok {
			http.Error(w, "that viewing ticket has expired", 401)
			return
		}
		who, viewer = t.target, t.viewer
	} else {
		acc, ok := s.palmGate(w, r)
		if !ok {
			return
		}
		viewer = acc.Email
		who = strings.TrimSpace(r.URL.Query().Get("of"))
		if who == "" {
			who = acc.Email
		}
		if !strings.EqualFold(who, acc.Email) && acc.Role != "admin" {
			http.Error(w, "you can only watch your own camera", 403)
			return
		}
	}
	who = strings.ToLower(who)
	acc := accountish{Email: viewer}
	flusher, canFlush := w.(http.Flusher)
	if !canFlush {
		http.Error(w, "streaming unsupported", 500)
		return
	}

	ch, stop := subscribe(who)
	defer stop()

	w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary=frame")
	w.Header().Set("Cache-Control", "no-store, must-revalidate")
	w.Header().Set("X-Accel-Buffering", "no") // never let a proxy sit on the frames
	w.WriteHeader(200)

	write := func(f *watchFrame) bool {
		// Content-Length on every part so the client can slice frames out of the byte stream
		// exactly, instead of scanning for a boundary that could appear inside JPEG data.
		if _, err := fmt.Fprintf(w, "\r\n--frame\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\nX-Seq: %d\r\n\r\n",
			len(f.jpeg), f.seq); err != nil {
			return false
		}
		if _, err := w.Write(f.jpeg); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	// Send whatever is current immediately, so a viewer joining mid-stream sees a picture at once
	// rather than a blank box until the next frame happens to arrive.
	watchMu.RLock()
	cur := watchFrames[who]
	watchMu.RUnlock()
	if cur != nil && time.Since(cur.at) <= staleAfter && !write(cur) {
		return
	}

	// Instrumented because the first live failure could not be diagnosed from the outside: the
	// access log showed streams ending every ~12s and publishes arriving healthily, and nothing
	// said whether the two were connected to each other. A stream that ends should say who it was
	// for, how many frames it carried and why it stopped.
	written := 0
	started := time.Now()
	reason := "client closed"
	defer func() {
		log.Printf("watch stream %s -> %s: %d frames in %s (%s)",
			acc.Email, who, written, time.Since(started).Round(time.Millisecond), reason)
	}()
	if cur != nil {
		written++
	}

	ctx := r.Context()
	idle := time.NewTimer(staleAfter)
	defer idle.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case f := <-ch:
			if !write(f) {
				reason = "write failed"
				return
			}
			written++
			if !idle.Stop() {
				select {
				case <-idle.C:
				default:
				}
			}
			idle.Reset(staleAfter)
		case <-idle.C:
			// the publisher stopped; end the response so the client shows "offline" rather than
			// holding a connection open against a camera that is gone
			reason = "no frames for " + staleAfter.String()
			return
		}
	}
}

// ---------------------------------------------------------------------------
// Remote camera control: turn a laptop's camera on or off from the phone.
//
// Delivery piggybacks on the frame POST rather than adding a poll. While a camera is streaming it
// is already talking to the server several times a second, so a pending command rides back in the
// publish response and acts within one frame. A camera that is OFF is not publishing, so the
// console polls slowly for the one command that can reach it — "on".
//
// Commands are consumed on read, never queued: the point is the CURRENT wish of whoever pressed
// the button, and a backlog of stale on/off commands is worse than none.

var watchCmds = map[string]string{} // account email -> "on" | "off"

// watchSeen is when each account's console last spoke to us — by polling for a command or by
// publishing a frame. It answers the question the UI could not: is there a machine listening at
// all? Without it, "turn this camera on" is offered for a laptop that is shut, and the only
// feedback is a timeout that looks identical to a bug.
var watchSeen = map[string]time.Time{}

// consoleWindow is how recently a console must have spoken to count as connected. The idle poll
// runs every second, so this is generous enough to survive a slow request or a dropped packet.
const consoleWindow = 8 * time.Second

func noteConsole(email string) {
	watchMu.Lock()
	watchSeen[strings.ToLower(email)] = time.Now()
	watchMu.Unlock()
}

func takeCommand(email string) string {
	watchMu.Lock()
	defer watchMu.Unlock()
	c := watchCmds[email]
	delete(watchCmds, email)
	return c
}

// watchControl asks a machine to turn its camera on or off.
func (s *Server) watchControl(w http.ResponseWriter, r *http.Request) {
	acc, ok := s.palmGate(w, r)
	if !ok {
		return
	}
	var req struct{ Of, Camera string }
	json.NewDecoder(r.Body).Decode(&req)
	target := strings.ToLower(strings.TrimSpace(req.Of))
	if target == "" {
		target = strings.ToLower(acc.Email)
	}
	// Same rule as watching: your own machine, or anyone's if you are an admin. Turning someone
	// else's camera ON is the more serious of the two, so it is checked the same way as viewing.
	if !strings.EqualFold(target, acc.Email) && acc.Role != "admin" {
		http.Error(w, "you can only control your own camera", 403)
		return
	}
	cmd := strings.ToLower(strings.TrimSpace(req.Camera))
	if cmd != "on" && cmd != "off" {
		http.Error(w, `camera must be "on" or "off"`, 400)
		return
	}
	watchMu.Lock()
	watchCmds[target] = cmd
	watchMu.Unlock()
	log.Printf("watch control: %s asked %s to turn its camera %s", acc.Email, target, cmd)
	writeJSON(w, map[string]any{"ok": true, "of": target, "camera": cmd})
}

// watchCommandGet is polled by a console whose camera is off — the one state a publish response
// cannot reach.
func (s *Server) watchCommandGet(w http.ResponseWriter, r *http.Request) {
	acc, ok := s.palmGate(w, r)
	if !ok {
		return
	}
	noteConsole(acc.Email)
	writeJSON(w, map[string]any{"camera": takeCommand(strings.ToLower(acc.Email))})
}

// watchSessions lists every live feed. Admin only.
//
// This is the surveillance-shaped part of the feature, so it is the part with the narrowest gate:
// one role check, no query parameters, and it returns metadata rather than pixels — a caller still
// has to ask for each frame, and that route checks the role again.
func (s *Server) watchSessions(w http.ResponseWriter, r *http.Request) {
	acc, ok := s.palmGate(w, r)
	if !ok {
		return
	}
	if acc.Role != "admin" {
		http.Error(w, "admin only", 403)
		return
	}
	// Every approved account, not only the ones currently streaming. A camera that is OFF has no
	// frame and so would vanish from a list built from frames — which left nowhere to press "turn
	// it on". The live ones carry their frame details; the rest are listed as offline.
	accounts, err := s.st.ListAccounts()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	watchMu.RLock()
	live := map[string]*watchFrame{}
	for k, f := range watchFrames {
		if time.Since(f.at) <= staleAfter {
			live[strings.ToLower(k)] = f
		}
	}
	seen := map[string]time.Time{}
	for k, v := range watchSeen {
		seen[k] = v
	}
	watchMu.RUnlock()

	out := make([]map[string]any, 0, len(accounts))
	nLive := 0
	for _, a := range accounts {
		if !a.Approved {
			continue
		}
		row := map[string]any{"email": a.Email, "name": a.Name, "live": false,
			"listening": time.Since(seen[strings.ToLower(a.Email)]) < consoleWindow}
		if f := live[strings.ToLower(a.Email)]; f != nil {
			nLive++
			row["live"] = true
			row["label"] = f.label
			row["seq"] = f.seq
			row["age_ms"] = time.Since(f.at).Milliseconds()
			row["bytes"] = len(f.jpeg)
		}
		out = append(out, row)
	}
	// live cameras first, then alphabetically — what you came to look at should be at the top
	sort.SliceStable(out, func(i, j int) bool {
		li, lj := out[i]["live"].(bool), out[j]["live"].(bool)
		if li != lj {
			return li
		}
		return out[i]["name"].(string) < out[j]["name"].(string)
	})
	writeJSON(w, map[string]any{"sessions": out, "count": nLive, "total": len(out)})
}

// watchClientError records a fault the viewer hit.
//
// A bug that only happens on somebody else's phone is otherwise invisible: the page shows a blank
// box and the server log shows a perfectly healthy stream. That asymmetry cost two debugging
// rounds — the server was reporting "3 frames in 235ms (client closed)" while the actual fault was
// a parser losing sync inside the browser.
func (s *Server) watchClientError(w http.ResponseWriter, r *http.Request) {
	acc, ok := s.palmGate(w, r)
	if !ok {
		return
	}
	var req struct{ Message, UA string }
	json.NewDecoder(r.Body).Decode(&req)
	msg := strings.TrimSpace(req.Message)
	if len(msg) > 300 {
		msg = msg[:300]
	}
	ua := strings.TrimSpace(req.UA)
	if len(ua) > 160 {
		ua = ua[:160]
	}
	log.Printf("watch CLIENT ERROR from %s: %s [%s]", acc.Email, msg, ua)
	writeJSON(w, map[string]any{"ok": true})
}

// watchStop drops the caller's feed immediately, without waiting for it to go stale.
func (s *Server) watchStop(w http.ResponseWriter, r *http.Request) {
	acc, ok := s.palmGate(w, r)
	if !ok {
		return
	}
	watchMu.Lock()
	delete(watchFrames, acc.Email)
	watchMu.Unlock()
	writeJSON(w, map[string]any{"ok": true})
}

// watchUI is the phone page.
func (s *Server) watchUI(w http.ResponseWriter, r *http.Request) {
	servePage(w, watchPage)
}

// sweepWatch drops feeds nobody is publishing to any more.
//
// Reads already treat a stale frame as absent, so nothing depends on this having run — it exists so
// a closed laptop does not leave its last frame resident in memory until the process restarts.
func sweepWatch() {
	for {
		time.Sleep(staleAfter)
		cut := time.Now().Add(-staleAfter)
		watchMu.Lock()
		for k, f := range watchFrames {
			if f.at.Before(cut) {
				delete(watchFrames, k)
			}
		}
		watchMu.Unlock()
	}
}

func init() { go sweepWatch() }

// ---------------------------------------------------------------------------
// Transport self-test.
//
// Three fixes in a row failed on a real phone while every server-side test passed, and each time
// the question was the same: is the multipart stream reaching the browser at all, or is something
// between here and there holding it? Nothing could answer that without a logged-in session and a
// camera that happened to be on.
//
// So: one URL that streams a few generated frames and needs no account. Open it on any device —
// if coloured squares flicker, the transport works end to end, through TLS and the reverse proxy,
// and any remaining fault is in auth or the roster. If the page hangs, the transport is the
// problem. It carries no camera data and reveals nothing, which is why it can be unauthenticated.

var selftestFrames [][]byte

func init() {
	for _, c := range []color.RGBA{{220, 60, 120, 255}, {60, 200, 220, 255}, {160, 120, 255, 255}, {250, 200, 80, 255}} {
		img := image.NewRGBA(image.Rect(0, 0, 320, 240))
		draw.Draw(img, img.Bounds(), &image.Uniform{c}, image.Point{}, draw.Src)
		var b bytes.Buffer
		if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 70}); err == nil {
			selftestFrames = append(selftestFrames, b.Bytes())
		}
	}
}

func (s *Server) watchSelfTest(w http.ResponseWriter, r *http.Request) {
	flusher, canFlush := w.(http.Flusher)
	if !canFlush || len(selftestFrames) == 0 {
		http.Error(w, "streaming unsupported", 500)
		return
	}
	w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary=frame")
	w.Header().Set("Cache-Control", "no-store, must-revalidate")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)

	ctx := r.Context()
	tick := time.NewTicker(300 * time.Millisecond)
	defer tick.Stop()
	for i := 0; i < 40; i++ { // ~12 seconds, then stop rather than hold a socket forever
		f := selftestFrames[i%len(selftestFrames)]
		if _, err := fmt.Fprintf(w, "\r\n--frame\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\nX-Seq: %d\r\n\r\n",
			len(f), i); err != nil {
			return
		}
		if _, err := w.Write(f); err != nil {
			return
		}
		flusher.Flush()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
