// Command ace is the ACE 2.0 Go backend: a knowledge graph + vector store
// (embedded SQLite, or ArcadeDB over HTTP) served as GraphRAG, with a poller
// that re-ingests TeamLens deltas + re-embeds to keep the graph consistent.
package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"ace/internal/api"
	"ace/internal/backend"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8091", "listen address")
	be := flag.String("backend", "embedded", "store backend: embedded|arcade")
	db := flag.String("db", "/home/sagar-uniyal/ace-go/data/ace.db", "embedded sqlite path")
	arcadeURL := flag.String("arcade-url", "http://localhost:2480", "ArcadeDB server root")
	arcadeDB := flag.String("arcade-db", "ace", "ArcadeDB database name")
	arcadeUser := flag.String("arcade-user", "root", "ArcadeDB user")
	arcadePass := flag.String("arcade-pass", "ace_admin_2026", "ArcadeDB password")
	src := flag.String("src", "/home/sagar-uniyal/team-lens/data/teamlens.db", "teamlens source for the poller")
	poll := flag.Duration("poll", 10*time.Minute, "re-ingest/re-embed interval (0=off)")
	agentRefresh := flag.Duration("agent-refresh", 30*time.Minute, "re-index each onboarded agent's memory (0=off)")
	activeDays := flag.Int("active-days", 14, "commit recency window for 'active'")
	data := flag.String("data", "/home/sagar-uniyal/ace-go/data", "directory for OKF bundles and uploaded sources")
	flag.Parse()

	st, err := backend.Open(backend.Config{
		Kind: *be, DBPath: *db, ArcadeURL: *arcadeURL, ArcadeDB: *arcadeDB,
		ArcadeUser: *arcadeUser, ArcadePass: *arcadePass,
	})
	if err != nil {
		log.Fatal(err)
	}
	defer st.Close()

	srv := api.New(st, *src)
	srv.SetDataDir(*data)
	srv.StartPoller(*src, *activeDays, *poll) // watcher: ingests sources, reports on the mesh
	srv.StartPresenceSweep()                  // online/offline changes reach the graph within seconds
	srv.StartAgentRefresh(*agentRefresh)      // keep each agent's memory fresh as owners keep committing
	log.Printf("ACE 2.0 (Go) on http://%s — backend=%s poll=%s agentRefresh=%s", *addr, *be, *poll, *agentRefresh)
	hs := &http.Server{Addr: *addr, Handler: logMW(srv.Handler()), ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(hs.ListenAndServe())
}

func logMW(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		h.ServeHTTP(w, r)
		log.Printf("%s %s %s", r.Method, r.URL.Path, time.Since(start).Round(time.Millisecond))
	})
}
