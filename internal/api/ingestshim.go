package api

import "ace/internal/ingest"

// ingest runs one TeamLens→graph sync. Thin wrapper so the watcher loop can
// live in the api package (where it can report on the mesh) without cmd/ace
// owning the schedule.
func (s *Server) ingest(src string, activeDays int) (ingest.Stats, error) {
	return ingest.Run(s.st, src, activeDays)
}
