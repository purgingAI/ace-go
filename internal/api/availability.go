package api

import (
	"time"

	"ace/internal/store"
)

// Avail is one person's inferred free/busy state.
type Avail struct {
	Name           string `json:"name"`
	Status         string `json:"status"` // heads-down | engaged | available | away
	LastSeenDays   int    `json:"last_seen_days"`
	ActiveProjects int    `json:"active_projects"`
	Commits        int    `json:"commits"`
	Note           string `json:"note"`
}

// availability infers load from commit recency + how many recently-active
// projects the person contributes to ("assigned tasks"). No external tracker
// needed: an active project the person contributes to == an open assignment.
func availability(st store.Store, projWindowDays int) ([]Avail, error) {
	cutoff := store.ActiveCutoff(projWindowDays)
	people, err := st.ListPeople(true)
	if err != nil {
		return nil, err
	}
	var out []Avail
	for _, p := range people {
		a := Avail{Name: p.Name, Commits: p.Commits, LastSeenDays: daysAgo(p.LastSeen)}
		a.ActiveProjects, _ = st.CountActiveProjects(p.Name, cutoff)
		switch {
		case a.LastSeenDays > 3:
			a.Status, a.Note = "available", "no commits in a few days — likely free"
		case a.ActiveProjects >= 3:
			a.Status, a.Note = "heads-down", "committing across several active projects"
		case a.ActiveProjects >= 1:
			a.Status, a.Note = "engaged", "active on current work"
		default:
			a.Status, a.Note = "available", "recently active but light load"
		}
		out = append(out, a)
	}
	return out, nil
}

func daysAgo(iso string) int {
	if iso == "" {
		return 9999
	}
	layouts := []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02"}
	for _, l := range layouts {
		if len(iso) >= len(l) {
			if t, err := time.Parse(l, iso[:len(l)]); err == nil {
				return int(time.Since(t).Hours() / 24)
			}
		}
	}
	return 9999
}
