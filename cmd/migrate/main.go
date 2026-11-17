// Command migrate loads TeamLens's SQLite knowledge base into ACE's store
// (embedded SQLite or ArcadeDB). Usage: migrate [-backend arcade -arcade-url ...]
package main

import (
	"flag"
	"log"

	"ace/internal/backend"
	"ace/internal/ingest"
)

func main() {
	src := flag.String("src", "/home/sagar-uniyal/team-lens/data/teamlens.db", "source teamlens sqlite")
	be := flag.String("backend", "embedded", "store backend: embedded|arcade")
	db := flag.String("dst", "/home/sagar-uniyal/ace-go/data/ace.db", "embedded sqlite path")
	arcadeURL := flag.String("arcade-url", "http://localhost:2480", "ArcadeDB server root")
	arcadeDB := flag.String("arcade-db", "ace", "ArcadeDB database name")
	arcadeUser := flag.String("arcade-user", "root", "ArcadeDB user")
	arcadePass := flag.String("arcade-pass", "ace_admin_2026", "ArcadeDB password")
	activeDays := flag.Int("active-days", 14, "commit recency window for 'active'")
	flag.Parse()

	st, err := backend.Open(backend.Config{
		Kind: *be, DBPath: *db, ArcadeURL: *arcadeURL, ArcadeDB: *arcadeDB,
		ArcadeUser: *arcadeUser, ArcadePass: *arcadePass,
	})
	if err != nil {
		log.Fatal(err)
	}
	defer st.Close()

	s, err := ingest.Run(st, *src, *activeDays)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("[%s] people:%d active:%d bots:%d projects:%d ownEdges:%d docs:%d",
		*be, s.People, s.Active, s.Bots, s.Projects, s.OwnEdges, s.Docs)
}
