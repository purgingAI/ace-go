package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"ace/internal/store"
)

// Ambient Signals — proactive operational alerts ACE surfaces on its own from
// the live knowledge graph (no one asked). Three real signal types:
//   - departed-owner knowledge risk: a module whose owners have all gone
//     inactive (unique to ACE — it tracks active vs departed committers).
//   - bus-factor: a module that used to be shared but now rests on one active
//     owner.
//   - overload: an active person spread across many active projects.
// Each carries a drafted action, styled like Mesa. Results are cached briefly.

type Signal struct {
	ID       string   `json:"id"`
	Severity string   `json:"severity"` // critical | medium
	Kind     string   `json:"kind"`     // departed | busfactor | overload
	Tag      string   `json:"tag"`
	Title    string   `json:"title"`
	Detail   string   `json:"detail"`
	Action   string   `json:"action"`
	People   []string `json:"people"`
}

func sevRank(s string) int {
	if s == "critical" {
		return 0
	}
	return 1
}

// computeSignals derives ambient signals from the graph. Cached for 5 minutes.
func (s *Server) computeSignals() []Signal {
	s.sigMu.Lock()
	if s.sigCache != nil && time.Since(s.sigTime) < 5*time.Minute {
		defer s.sigMu.Unlock()
		return s.sigCache
	}
	s.sigMu.Unlock()

	people, _ := s.st.ListPeople(false) // all committers, with Active flag
	activeSet := map[string]bool{}
	for _, p := range people {
		if p.Active {
			activeSet[p.Name] = true
		}
	}
	// module -> owners split by active/departed
	type mod struct{ active, departed []string }
	mods := map[string]*mod{}
	for _, p := range people {
		owned, _ := s.st.Neighbors("person", p.Name, "OWNS")
		for _, m := range owned {
			if noiseModule(m) {
				continue
			}
			mm := mods[m]
			if mm == nil {
				mm = &mod{}
				mods[m] = mm
			}
			if p.Active {
				mm.active = append(mm.active, p.Name)
			} else {
				mm.departed = append(mm.departed, p.Name)
			}
		}
	}

	var sigs []Signal
	cutoff := store.ActiveCutoff(14)
	// 1) departed-owner knowledge risk (critical)
	for name, m := range mods {
		if len(m.active) == 0 && len(m.departed) > 0 {
			owners := m.departed
			if len(owners) > 3 {
				owners = owners[:3]
			}
			sigs = append(sigs, Signal{
				ID: "dep_" + name, Severity: "critical", Kind: "departed", Tag: name,
				Title:  fmt.Sprintf("No active owner for '%s' — knowledge left with %s.", name, humanList(owners)),
				Detail: fmt.Sprintf("Every committer who has worked on '%s' is now inactive. This module is a knowledge-loss risk with no current owner.", name),
				People: owners,
				Action: fmt.Sprintf("Reassign ownership of '%s' this week: run a knowledge-transfer from the last active work and name a new owner. Until then, route any '%s' change through an architecture review.", name, name),
			})
		}
	}
	// 2) bus-factor (medium): was shared, now one active owner
	for name, m := range mods {
		if len(m.active) == 1 && (len(m.active)+len(m.departed)) >= 2 {
			owner := m.active[0]
			sigs = append(sigs, Signal{
				ID: "bus_" + name, Severity: "medium", Kind: "busfactor", Tag: name,
				Title:  fmt.Sprintf("'%s' now rests on a single active owner — %s.", name, owner),
				Detail: fmt.Sprintf("'%s' used to be shared but %s is now its only active owner. That's a bus-factor of one.", name, owner),
				People: []string{owner},
				Action: fmt.Sprintf("Add a backup owner for '%s' and schedule a 30-min knowledge-share with %s to remove the single point of failure.", name, owner),
			})
		}
	}
	// 3) overload (medium): active person across many active projects
	for _, p := range people {
		if !p.Active {
			continue
		}
		n, _ := s.st.CountActiveProjects(p.Name, cutoff)
		if n >= 3 {
			sigs = append(sigs, Signal{
				ID: "load_" + p.Name, Severity: "medium", Kind: "overload", Tag: "workload",
				Title:  fmt.Sprintf("%s is overloaded — active across %d projects.", p.Name, n),
				Detail: fmt.Sprintf("%s is currently committing across %d recently-active projects, a heads-down load that risks becoming a bottleneck.", p.Name, n),
				People: []string{p.Name},
				Action: fmt.Sprintf("Re-balance %s's load: hand off one lower-priority project and protect focus time for the rest.", p.Name),
			})
		}
	}

	// order: critical first, then medium; stable-ish by title
	sort.SliceStable(sigs, func(i, j int) bool {
		if sevRank(sigs[i].Severity) != sevRank(sigs[j].Severity) {
			return sevRank(sigs[i].Severity) < sevRank(sigs[j].Severity)
		}
		return sigs[i].Title < sigs[j].Title
	})
	if len(sigs) > 10 {
		sigs = sigs[:10]
	}

	s.sigMu.Lock()
	s.sigCache = sigs
	s.sigTime = time.Now()
	s.sigMu.Unlock()
	return sigs
}

func (s *Server) signals(w http.ResponseWriter, r *http.Request) {
	all := s.computeSignals()
	// filter out acknowledged, compute featured + counts
	s.sigMu.Lock()
	acked := map[string]string{}
	for k, v := range s.acked {
		acked[k] = v
	}
	auto := s.autopilot
	s.sigMu.Unlock()

	var open []Signal
	applied := 0
	for _, sig := range all {
		st := acked[sig.ID]
		if st == "approve" {
			applied++
			continue
		}
		if st == "dismiss" {
			continue
		}
		open = append(open, sig)
	}
	var featured *Signal
	rest := open
	if len(open) > 0 && open[0].Severity == "critical" {
		featured = &open[0]
		rest = open[1:]
	}
	writeJSON(w, map[string]any{
		"featured": featured, "signals": rest, "open": len(open), "total": len(all),
		"applied": applied, "pending": len(open), "autopilot": auto,
	})
}

func (s *Server) signalAck(w http.ResponseWriter, r *http.Request) {
	var req struct{ ID, Action string }
	json.NewDecoder(r.Body).Decode(&req)
	if req.ID == "" {
		http.Error(w, "id required", 400)
		return
	}
	act := req.Action
	if act != "approve" && act != "dismiss" && act != "snooze" {
		act = "dismiss"
	}
	s.sigMu.Lock()
	if act == "snooze" {
		delete(s.acked, req.ID) // snooze = clear so it can resurface next refresh
	} else {
		s.acked[req.ID] = act
	}
	s.sigMu.Unlock()
	writeJSON(w, map[string]any{"ok": true, "id": req.ID, "action": act})
}

func (s *Server) signalAutopilot(w http.ResponseWriter, r *http.Request) {
	var req struct {
		On bool `json:"on"`
	}
	json.NewDecoder(r.Body).Decode(&req)
	s.sigMu.Lock()
	s.autopilot = req.On
	s.sigMu.Unlock()
	// Honest: autopilot is SAFE-ACTIONS-ONLY and advisory — ACE never mutates
	// external systems automatically; it only surfaces and drafts.
	writeJSON(w, map[string]any{"autopilot": req.On, "mode": "safe-actions-only"})
}

// noiseModule rejects file-like / non-service names so signals point at real
// modules (transaction, incentiveengine…) not stray root files.
var moduleNoise = map[string]bool{
	"dockerfile": true, "untitled": true, "readme": true, "makefile": true, "license": true,
	"gitignore": true, "src": true, "lib": true, "test": true, "tests": true, "docs": true,
	"scripts": true, "config": true, "assets": true, "web": true, "windows": true, "macos": true,
	"ios": true, "android": true, "sduiconfig": true, "vendor": true, "node_modules": true,
	"gradlew": true, "gradle": true, "mvnw": true, "postman": true, "pom": true, "build": true,
	"dist": true, "bin": true, "tmp": true, "temp": true, "target": true, "public": true,
}

func noiseModule(m string) bool {
	if len(m) < 3 || strings.ContainsAny(m, ". /\\") || moduleNoise[m] {
		return true
	}
	allDigit := true
	for _, r := range m {
		if r < '0' || r > '9' {
			allDigit = false
			break
		}
	}
	return allDigit
}

func humanList(xs []string) string {
	if len(xs) == 0 {
		return "no one"
	}
	if len(xs) == 1 {
		return xs[0]
	}
	return strings.Join(xs[:len(xs)-1], ", ") + " and " + xs[len(xs)-1]
}
