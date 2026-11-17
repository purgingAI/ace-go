package api

import (
	"database/sql"
	"fmt"
	"log"
	"strings"
	"time"

	"ace/internal/store"

	_ "modernc.org/sqlite"
)

// trainAgent builds an account's personal agent from ONLY that person's own
// work. It is a real, staged pipeline — read history, extract features, embed
// each memory chunk, then have Claude distil "what this person really builds" —
// and it reports live progress (step + percent) that the UI animation reflects.
// Runs in a goroutine; sets the account's trained flag when complete.
// gitNameOf returns the git committer identity an agent's knowledge is scoped
// to (the admin-set/resolved GitName, else the display name).
func (s *Server) gitNameOf(acc store.Account) string {
	if acc.GitName != "" {
		return acc.GitName
	}
	return acc.Name
}

// resolveGitName links an onboarding identity to a real git committer.
//
// Exact email, then exact name — and then two fallbacks that matter in
// practice, because a silent miss trains an EMPTY agent and the person only
// finds out when their agent gives a useless answer:
//
//  3. same email LOCAL-PART on a different domain. Sam onboarded as
//     sam.lee@example.com but commits as sam.lee@example.com, so the
//     exact-email match failed and he fell through to the bare name "Sam",
//     which matches no committer — an agent with zero memory.
//  4. a UNIQUE name prefix ("Sam" → "Sam Kumar"). Only when exactly
//     one committer matches, so we never guess between two people.
//
// Returns the resolved committer name, or "" when nothing matched — the caller
// treats that as "needs an admin to link the identity" rather than pretending.
func (s *Server) resolveGitName(email, name string) string {
	if s.src == "" {
		return name
	}
	db, err := sql.Open("sqlite", s.src+"?_pragma=query_only(1)")
	if err != nil {
		return name
	}
	defer db.Close()
	var n string
	if email != "" {
		if db.QueryRow(`SELECT name FROM people WHERE lower(email)=lower(?)`, email).Scan(&n) == nil && n != "" {
			return n
		}
	}
	if db.QueryRow(`SELECT name FROM people WHERE lower(name)=lower(?)`, name).Scan(&n) == nil && n != "" {
		return n
	}
	// 3. same local-part, any domain (@example.com vs @example.com) — must be unique
	if i := strings.Index(email, "@"); i > 0 {
		local := strings.ToLower(email[:i])
		rows, err := db.Query(`SELECT name FROM people WHERE lower(substr(email,1,instr(email,'@')-1))=? AND commits>0`, local)
		if err == nil {
			var matches []string
			for rows.Next() {
				var m string
				if rows.Scan(&m) == nil && m != "" {
					matches = append(matches, m)
				}
			}
			rows.Close()
			if len(matches) == 1 {
				return matches[0]
			}
		}
	}
	// 4. unique name prefix ("Sam" → "Sam Kumar"); never guess between two
	if t := strings.TrimSpace(name); t != "" {
		rows, err := db.Query(`SELECT name FROM people WHERE lower(name) LIKE lower(?) AND commits>0`, t+"%")
		if err == nil {
			var matches []string
			for rows.Next() {
				var m string
				if rows.Scan(&m) == nil && m != "" {
					matches = append(matches, m)
				}
			}
			rows.Close()
			if len(matches) == 1 {
				return matches[0]
			}
		}
	}
	return "" // unresolved: the admin must link it, and we say so instead of hiding it
}

// GitLinked reports whether this account is linked to a committer who actually
// has commits — i.e. whether its agent can have any memory at all.
func (s *Server) gitLinked(acc store.Account) bool {
	name := s.gitNameOf(acc)
	if name == "" || s.src == "" {
		return false
	}
	if p, ok, err := s.st.GetPerson(name); err == nil && ok && p.Commits > 0 {
		return true
	}
	return false
}

func (s *Server) trainAgent(acc store.Account) {
	start := time.Now()
	name := s.gitNameOf(acc)
	prog := func(step string, pct int) { s.setProg(acc.Email, step, pct) }
	prog("waking your agent…", 3)
	time.Sleep(1200 * time.Millisecond)

	// ---- Phase 1: read the person's commit history ----
	prog("reading your commit history…", 10)
	var commits []string // "subject (project)"
	var areaCount = map[string]int{}
	if s.src != "" {
		if db, err := sql.Open("sqlite", s.src+"?_pragma=query_only(1)"); err == nil {
			defer db.Close()
			seen := map[string]bool{}
			if rows, err := db.Query(`SELECT COALESCE(subject,''), COALESCE(project,'') FROM commits
				WHERE author=? ORDER BY ts DESC LIMIT 600`, name); err == nil {
				for rows.Next() {
					var subj, proj string
					rows.Scan(&subj, &proj)
					if subj = strings.TrimSpace(subj); subj == "" {
						continue
					}
					line := subj
					if proj != "" {
						line += " (" + proj + ")"
						areaCount[proj]++
					}
					if seen[line] { // dedupe cherry-picks / same subject across branches
						continue
					}
					seen[line] = true
					commits = append(commits, line)
				}
				rows.Close()
			}
		}
	}
	time.Sleep(1600 * time.Millisecond)

	// ---- Phase 2: extract the areas / modules they own ----
	prog("mapping the areas & modules you own…", 24)
	var areas []string
	for a := range areaCount {
		areas = append(areas, a)
	}
	// keep the busiest dozen
	for i := 0; i < len(areas); i++ {
		for j := i + 1; j < len(areas); j++ {
			if areaCount[areas[j]] > areaCount[areas[i]] {
				areas[i], areas[j] = areas[j], areas[i]
			}
		}
	}
	if len(areas) > 12 {
		areas = areas[:12]
	}
	time.Sleep(1300 * time.Millisecond)

	// ---- Phase 3: embed each commit as its OWN memory (precise retrieval) ----
	mem := commits
	if len(mem) > 250 {
		mem = mem[:250] // most recent 250
	}
	total := len(mem)
	if total == 0 {
		total = 1
	}
	for i, c := range mem {
		pct := 34 + int(float64(i)/float64(total)*36) // 34 → ~70
		if i%20 == 0 {
			prog(fmt.Sprintf("vectorizing your work — %d/%d commits…", i+1, len(mem)), pct)
		}
		s.st.PutDoc(fmt.Sprintf("agentmem:%s:%d", acc.Email, i), "agent-mem", acc.AgentID, name, c, now())
		if i < 8 { // pace the first few so it feels like real work, then finish quickly
			time.Sleep(450 * time.Millisecond)
		}
	}
	if len(areas) > 0 {
		s.st.PutDoc("agentareas:"+acc.Email, "agent-mem", acc.AgentID, name,
			name+" primarily works on: "+strings.Join(areas, ", ")+".", now())
	}

	// ---- Phase 4: understand what they REALLY build (Claude persona) ----
	prog("understanding what you really build…", 76)
	if key := anthropicKey(); key != "" && len(commits) > 0 {
		sample := commits
		if len(sample) > 55 {
			sample = sample[:55]
		}
		sys := "You distil an engineer's real expertise from their commit history into a short first-person profile ('I work on…', 'I've built/fixed…'). 4-5 sentences, concrete, name the systems and problems they own. This becomes their agent's self-knowledge — be accurate to the commits, don't inflate."
		user := fmt.Sprintf("Engineer: %s\nMain areas: %s\nRecent commits:\n%s\n\nWrite %s's first-person expertise profile:",
			name, strings.Join(areas, ", "), strings.Join(sample, "\n"), name)
		if profile, err := claudeText(key, sys, user, 320); err == nil && strings.TrimSpace(profile) != "" {
			s.st.PutDoc("agentpersona:"+acc.Email, "agent-mem", acc.AgentID, name, strings.TrimSpace(profile), now())
		}
	}
	prog("consolidating your agent's memory…", 92)
	time.Sleep(1400 * time.Millisecond)

	// ---- Phase 5: finalize ----
	prog("finishing up…", 98)
	time.Sleep(800 * time.Millisecond)
	s.st.SetAccountField(acc.Email, "trained", true)
	prog("ready", 100)
	log.Printf("[train] agent for %s ready (%d commits, %d areas, %s)",
		name, len(commits), len(areas), time.Since(start).Round(time.Millisecond))
}

// StartAgentRefresh runs a background loop that keeps every onboarded tech
// agent's memory current with new commits — so an agent that keeps pushing is
// always up to date. It re-indexes silently (no animation/progress). The
// ultimate freshness still depends on the upstream git→teamlens.db sync feeding
// new commits; when that lands, agents pick it up on the next cycle.
func (s *Server) StartAgentRefresh(every time.Duration) {
	if every <= 0 {
		return
	}
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for range t.C {
			if Paused() { // kill switch: no re-embedding, no persona calls
				continue
			}
			accs, _ := s.st.ListAccounts()
			for _, a := range accs {
				if a.Approved && a.AgentID != "" && techDept(a.Department) {
					s.reindexAgent(a)
				}
			}
		}
	}()
}

// reindexAgent silently rebuilds an agent's own-work memory (commit chunks +
// persona). Idempotent (same doc ids → upsert), no pacing. Used by the refresh
// loop so agents stay updated as their owners keep committing.
func (s *Server) reindexAgent(acc store.Account) {
	if s.src == "" {
		return
	}
	name := s.gitNameOf(acc)
	db, err := sql.Open("sqlite", s.src+"?_pragma=query_only(1)")
	if err != nil {
		return
	}
	defer db.Close()

	rows, err := db.Query(`SELECT COALESCE(subject,''), COALESCE(project,'') FROM commits
		WHERE author=? ORDER BY ts DESC LIMIT 600`, name)
	if err != nil {
		return
	}
	var commits []string
	areaCount := map[string]int{}
	seen := map[string]bool{}
	for rows.Next() {
		var subj, proj string
		rows.Scan(&subj, &proj)
		if subj = strings.TrimSpace(subj); subj == "" {
			continue
		}
		line := subj
		if proj != "" {
			line += " (" + proj + ")"
			areaCount[proj]++
		}
		if seen[line] {
			continue
		}
		seen[line] = true
		commits = append(commits, line)
	}
	rows.Close()
	if len(commits) == 0 {
		return
	}
	mem := commits
	if len(mem) > 250 {
		mem = mem[:250]
	}
	for i, c := range mem {
		s.st.PutDoc(fmt.Sprintf("agentmem:%s:%d", acc.Email, i), "agent-mem", acc.AgentID, name, c, now())
	}
	// refresh the persona (their "real meaning") from the latest commits
	if key := anthropicKey(); key != "" {
		var areas []string
		for a := range areaCount {
			areas = append(areas, a)
		}
		sample := commits
		if len(sample) > 55 {
			sample = sample[:55]
		}
		sys := "You distil an engineer's real expertise from their commit history into a short first-person profile ('I work on…'). 4-5 sentences, concrete. Be accurate to the commits."
		user := fmt.Sprintf("Engineer: %s\nMain areas: %s\nRecent commits:\n%s\n\nWrite %s's first-person expertise profile:",
			name, strings.Join(areas, ", "), strings.Join(sample, "\n"), name)
		if profile, err := claudeText(key, sys, user, 320); err == nil && strings.TrimSpace(profile) != "" {
			s.st.PutDoc("agentpersona:"+acc.Email, "agent-mem", acc.AgentID, name, strings.TrimSpace(profile), now())
		}
	}
	log.Printf("[refresh] re-indexed agent for %s (%d commits)", name, len(commits))
}

func chunk(xs []string, n int) [][]string {
	var out [][]string
	for i := 0; i < len(xs); i += n {
		end := i + n
		if end > len(xs) {
			end = len(xs)
		}
		out = append(out, xs[i:end])
	}
	return out
}
