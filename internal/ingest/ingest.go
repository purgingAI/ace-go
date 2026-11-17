// Package ingest loads TeamLens's SQLite knowledge base into ACE's embedded
// graph+vector store. Run is idempotent (upserts everywhere) so the background
// poller can call it on an interval to keep the graph + embeddings consistent
// as new commits land — the "regular lookup of code changes + automatic
// vectorization" the design calls for.
package ingest

import (
	"database/sql"
	"fmt"
	"regexp"
	"strings"

	"ace/internal/store"

	_ "modernc.org/sqlite"
)

var botRe = regexp.MustCompile(`(?i)noreply|\[bot\]|github[- ]?actions|dependabot|semantic-release`)

var aliasMerge = map[string]string{
	"S Uniyal1998": "Sagar Uniyal",
}

func canon(name string) string {
	if c, ok := aliasMerge[name]; ok {
		return c
	}
	return name
}

func validModule(m string) bool {
	if m == "" || strings.ContainsAny(m, "{}=>,. ") {
		return false
	}
	return true
}

// Stats summarizes an ingest pass.
type Stats struct {
	People, Active, Bots, Projects, OwnEdges, Docs int
}

// Run performs one idempotent sync from src (teamlens.db) into st.
func Run(st store.Store, src string, activeDays int) (Stats, error) {
	var s Stats
	in, err := sql.Open("sqlite", src+"?_pragma=query_only(1)")
	if err != nil {
		return s, err
	}
	defer in.Close()

	cutoff := store.ActiveCutoff(activeDays)

	// people (merge aliases, drop bots)
	type P struct {
		email, first, last, aliases string
		commits                     int
	}
	people := map[string]*P{}
	rows, err := in.Query(`SELECT name,COALESCE(email,''),commits,COALESCE(first_seen,''),
		COALESCE(last_seen,''),COALESCE(aliases,'') FROM people`)
	if err != nil {
		return s, err
	}
	for rows.Next() {
		var name, email, first, last, aliases string
		var commits int
		rows.Scan(&name, &email, &commits, &first, &last, &aliases)
		if botRe.MatchString(name) || botRe.MatchString(email) {
			s.Bots++
			continue
		}
		cn := canon(name)
		p := people[cn]
		if p == nil {
			p = &P{}
			people[cn] = p
		}
		p.commits += commits
		if email != "" && p.email == "" {
			p.email = email
		}
		if p.first == "" || (first != "" && first < p.first) {
			p.first = first
		}
		if last > p.last {
			p.last = last
		}
		if aliases != "" {
			p.aliases = strings.TrimSpace(p.aliases + " " + aliases)
		}
	}
	rows.Close()
	for name, p := range people {
		active := p.last >= cutoff
		if active {
			s.Active++
		}
		st.UpsertPerson(store.Person{
			Name: name, Email: p.email, Commits: p.commits,
			FirstSeen: p.first, LastSeen: p.last, Aliases: p.aliases, Active: active,
		})
		s.People++
	}

	// projects + CONTRIBUTES
	rows, _ = in.Query(`SELECT name,COALESCE(repo,''),COALESCE(kind,''),COALESCE(ticket,''),
		COALESCE(last_activity,''),commit_count,COALESCE(contributors,'') FROM projects`)
	for rows != nil && rows.Next() {
		var name, repo, kind, ticket, last, contribs string
		var cc int
		rows.Scan(&name, &repo, &kind, &ticket, &last, &cc, &contribs)
		st.UpsertProject(name, repo, kind, ticket, last, cc, contribs)
		for _, c := range splitList(contribs) {
			c = canon(c)
			if botRe.MatchString(c) {
				continue
			}
			st.AddEdge("person", c, "CONTRIBUTES", "project", name, float64(cc))
		}
		s.Projects++
	}
	if rows != nil {
		rows.Close()
	}

	// techs
	rows, _ = in.Query(`SELECT person,tech,weight FROM techs`)
	for rows != nil && rows.Next() {
		var person, tech string
		var wt int
		rows.Scan(&person, &tech, &wt)
		person = canon(person)
		if botRe.MatchString(person) {
			continue
		}
		st.UpsertTech(person, tech, wt)
	}
	if rows != nil {
		rows.Close()
	}

	// OWNS edges
	rows, _ = in.Query(`SELECT author,module,COUNT(*) c FROM file_changes WHERE module!='' GROUP BY author,module`)
	for rows != nil && rows.Next() {
		var author, module string
		var c int
		rows.Scan(&author, &module, &c)
		author = canon(author)
		if botRe.MatchString(author) || !validModule(module) {
			continue
		}
		st.AddEdge("person", author, "OWNS", "module", module, float64(c))
		s.OwnEdges++
	}
	if rows != nil {
		rows.Close()
	}

	// corpus: module summaries
	rows, _ = in.Query(`SELECT module,COALESCE(repo,''),COALESCE(summary,''),COALESCE(ts,'') FROM module_summaries`)
	for rows != nil && rows.Next() {
		var module, repo, summary, ts string
		rows.Scan(&module, &repo, &summary, &ts)
		st.UpsertModule(module, repo, summary, ts)
		if summary != "" {
			st.PutDoc("module:"+repo+":"+module, "module", module, "", "["+module+"] "+summary, ts)
			s.Docs++
		}
	}
	if rows != nil {
		rows.Close()
	}

	// corpus: Claude code-focus updates
	rows, _ = in.Query(`SELECT id,person,COALESCE(text,''),COALESCE(focus,''),COALESCE(source,''),COALESCE(ts,'') FROM updates`)
	for rows != nil && rows.Next() {
		var id int
		var person, text, focus, source, ts string
		rows.Scan(&id, &person, &text, &focus, &source, &ts)
		person = canon(person)
		if botRe.MatchString(person) || text == "" {
			continue
		}
		body := text
		if focus != "" {
			body = focus + " — " + text
		}
		st.PutDoc(fmt.Sprintf("update:%d", id), "code-focus", source, person, body, ts)
		s.Docs++
	}
	if rows != nil {
		rows.Close()
	}

	// corpus: notes
	rows, _ = in.Query(`SELECT slug,COALESCE(title,''),COALESCE(body,''),COALESCE(mtime,'') FROM notes`)
	for rows != nil && rows.Next() {
		var slug, title, body, mtime string
		rows.Scan(&slug, &title, &body, &mtime)
		if body == "" {
			continue
		}
		st.PutDoc("note:"+slug, "note", slug, "", title+"\n"+store.Truncate(body, 4000), mtime)
		s.Docs++
	}
	if rows != nil {
		rows.Close()
	}

	st.SetMeta("migrated_from", src)
	st.SetMeta("active_days", fmt.Sprint(activeDays))
	return s, nil
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
