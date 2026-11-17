package api

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"net/http"
	"bytes"
)

// stampBuild replaces the __BUILD__ placeholder with a short hash of the page itself, and is why
// the page can tell you which build it is. Without it, "did my change deploy?" is answered by
// squinting at the UI — and a cached page looks exactly like a failed deploy.
func stampBuild(page []byte) []byte {
	h := sha256.Sum256(page)
	return bytes.ReplaceAll(page, []byte("__BUILD__"), []byte(hex.EncodeToString(h[:])[:8]))
}

// servePage writes an HTML page that changes between deploys.
//
// no-cache rather than no-store: the browser may keep it, but must revalidate before reusing it.
// Without this a deploy is invisible until someone thinks to hard-refresh, which cost a real
// debugging round — the log showed text that had already been removed from the source.
func servePage(w http.ResponseWriter, page []byte) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, must-revalidate")
	w.Write(page)
}

//go:embed assets/ace.html
var aceHTML []byte

//go:embed assets/okf.html
var okfHTML []byte

//go:embed assets/jarvis.html
var jarvisHTML []byte

//go:embed assets/watch.html
var watchHTML []byte

//go:embed assets/voice.html
var voiceHTML []byte

var watchPage = stampBuild(watchHTML)

// jarvisUI serves the gesture console: the 3D orb, live hand tracking, and the two gestures that
// move a knowledge capsule between two agents on two machines.
func (s *Server) jarvisUI(w http.ResponseWriter, r *http.Request) {
	servePage(w, jarvisPage)
}

var jarvisPage = stampBuild(jarvisHTML)

// okfUI serves the Knowledge console: upload documents, watch them distil into OKF concepts,
// then ask questions that are answered by navigating the bundle.
func (s *Server) okfUI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(okfHTML)
}

// ui serves the Mesa-themed single-page ACE console (Mesh Core, Ask, People,
// Availability, Agent Mesh) that drives the /ace/* JSON endpoints.
func (s *Server) ui(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "/ace2" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(aceHTML)
}
