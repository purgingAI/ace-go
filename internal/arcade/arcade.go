// Package arcade is the ArcadeDB-backed implementation of store.Store, talking
// to an ArcadeDB server over its HTTP/SQL API (default :2480).
//
// It uses ArcadeDB's NATIVE GRAPH model: Person/Project/Module are VERTEX types
// and OWNS/CONTRIBUTES are EDGE types, so "who owns which module / contributes
// to which project" is answered with real graph traversal (out('Owns')).
// Idempotent re-ingest uses UPDATE ... UPSERT (vertices) and CREATE EDGE ... IF
// NOT EXISTS (edges). The corpus (doc), techs, meta and chat are document types.
//
// Vectors: ArcadeDB 26.9.1 exposes no native vector/HNSW index over SQL, so
// embeddings are stored as a float-list property on doc and ranked Go-side with
// cosine (a native HNSW index needs ArcadeDB's embedded-Java API — future work).
//
// ArcadeDB's server can't run in the Claude Code sandbox (Chromium seccomp), so
// this backend runs against a real host (e.g. the EC2 arcadedb.service).
package arcade

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"ace/internal/embed"
	"ace/internal/store"
)

type Arcade struct {
	base, db, user, pass string
	emb                  embed.Embedder
	cl                   *http.Client
}

// Open connects to ArcadeDB, ensures the database + graph schema exist.
func Open(url, db, user, pass string, emb embed.Embedder) (*Arcade, error) {
	a := &Arcade{
		base: strings.TrimRight(url, "/"), db: db, user: user, pass: pass,
		emb: emb, cl: &http.Client{Timeout: 60 * time.Second},
	}
	if err := a.ensureDB(); err != nil {
		return nil, err
	}
	if err := a.ensureSchema(); err != nil {
		return nil, err
	}
	return a, nil
}

func (a *Arcade) Emb() embed.Embedder { return a.emb }
func (a *Arcade) Close() error        { return nil }

// ---- HTTP plumbing ----

func (a *Arcade) post(path string, body map[string]any) ([]map[string]any, error) {
	buf, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", a.base+path, bytes.NewReader(buf))
	req.SetBasicAuth(a.user, a.pass)
	req.Header.Set("content-type", "application/json")
	resp, err := a.cl.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("arcadedb %d: %s", resp.StatusCode, store.Truncate(string(raw), 300))
	}
	var out struct {
		Result []map[string]any `json:"result"`
	}
	if len(raw) > 0 {
		json.Unmarshal(raw, &out)
	}
	return out.Result, nil
}

func (a *Arcade) cmd(sql string, params map[string]any) ([]map[string]any, error) {
	return a.post("/api/v1/command/"+a.db, map[string]any{"language": "sql", "command": sql, "params": params})
}
func (a *Arcade) q(sql string, params map[string]any) ([]map[string]any, error) {
	return a.post("/api/v1/query/"+a.db, map[string]any{"language": "sql", "command": sql, "params": params})
}

func (a *Arcade) ensureDB() error {
	_, err := a.post("/api/v1/server", map[string]any{"command": "create database " + a.db})
	if err != nil && !existsErr(err) {
		return err
	}
	return nil
}

func existsErr(err error) bool {
	e := strings.ToLower(err.Error())
	return strings.Contains(e, "exist") || strings.Contains(e, "already")
}

// ddl runs schema statements, tolerating "already exists" so it is idempotent
// across restarts (ArcadeDB's IF NOT EXISTS support varies by clause).
func (a *Arcade) ddl(stmts ...string) error {
	for _, s := range stmts {
		if _, err := a.cmd(s, nil); err != nil && !existsErr(err) {
			return fmt.Errorf("ddl %q: %w", s, err)
		}
	}
	return nil
}

func (a *Arcade) ensureSchema() error {
	if err := a.ddl(
		// graph vertices (key property + unique index enables UPSERT)
		"CREATE VERTEX TYPE Person", "CREATE PROPERTY Person.name STRING", "CREATE INDEX ON Person (name) UNIQUE",
		"CREATE VERTEX TYPE Project", "CREATE PROPERTY Project.name STRING", "CREATE INDEX ON Project (name) UNIQUE",
		"CREATE VERTEX TYPE Module", "CREATE PROPERTY Module.name STRING", "CREATE INDEX ON Module (name) UNIQUE",
		// graph edges
		"CREATE EDGE TYPE Owns", "CREATE EDGE TYPE Contributes",
		// document corpus + lookups
		"CREATE DOCUMENT TYPE doc", "CREATE PROPERTY doc.id STRING", "CREATE INDEX ON doc (id) UNIQUE",
		// which embedder produced doc.embedding, and a hash of the text it came from
		"CREATE PROPERTY doc.space STRING", "CREATE PROPERTY doc.hash STRING",
		"CREATE DOCUMENT TYPE tech", "CREATE PROPERTY tech.person STRING", "CREATE PROPERTY tech.tech STRING",
		"CREATE INDEX ON tech (person, tech) UNIQUE",
		"CREATE DOCUMENT TYPE meta", "CREATE PROPERTY meta.k STRING", "CREATE INDEX ON meta (k) UNIQUE",
		// chat
		"CREATE DOCUMENT TYPE agent", "CREATE PROPERTY agent.id STRING", "CREATE INDEX ON agent (id) UNIQUE",
		"CREATE DOCUMENT TYPE conversation", "CREATE PROPERTY conversation.id STRING", "CREATE INDEX ON conversation (id) UNIQUE",
		"CREATE DOCUMENT TYPE message", "CREATE PROPERTY message.id STRING", "CREATE INDEX ON message (id) UNIQUE",
		// accounts
		"CREATE DOCUMENT TYPE account", "CREATE PROPERTY account.email STRING", "CREATE INDEX ON account (email) UNIQUE",
		"CREATE PROPERTY account.token STRING", "CREATE INDEX ON account (token) NOTUNIQUE",
	); err != nil {
		return err
	}
	return a.SetMeta("backend", "arcadedb")
}

// ---- accounts ----

func rowToAccount(r map[string]any) store.Account {
	return store.Account{
		Email: str(r["email"]), Name: str(r["name"]), Role: str(r["role"]), Department: str(r["department"]),
		GitName: str(r["git_name"]), Token: str(r["token"]), AgentID: str(r["agent_id"]), Approved: toInt(r["approved"]) == 1,
		AutoMode: toInt(r["auto_mode"]) == 1, Trained: toInt(r["trained"]) == 1,
		Created: str(r["created"]), LastSeen: str(r["last_seen"]),
	}
}

func (a *Arcade) UpsertAccount(ac store.Account) error {
	_, err := a.cmd(`UPDATE account SET email=:email, name=:name, role=:role, department=:dept, git_name=:git, token=:token,
		agent_id=:agent, approved=:approved, auto_mode=:auto, trained=:trained, created=:created, last_seen=:last
		UPSERT WHERE email=:email`,
		map[string]any{"email": ac.Email, "name": ac.Name, "role": ac.Role, "dept": ac.Department, "git": ac.GitName,
			"token": ac.Token, "agent": ac.AgentID, "approved": b2i(ac.Approved), "auto": b2i(ac.AutoMode),
			"trained": b2i(ac.Trained), "created": ac.Created, "last": ac.LastSeen})
	return err
}

func (a *Arcade) GetAccount(email string) (store.Account, bool, error) {
	rows, err := a.q(`SELECT FROM account WHERE email=:e`, map[string]any{"e": email})
	if err != nil || len(rows) == 0 {
		return store.Account{}, false, err
	}
	return rowToAccount(rows[0]), true, nil
}

func (a *Arcade) AccountByToken(token string) (store.Account, bool, error) {
	if token == "" {
		return store.Account{}, false, nil
	}
	rows, err := a.q(`SELECT FROM account WHERE token=:t`, map[string]any{"t": token})
	if err != nil || len(rows) == 0 {
		return store.Account{}, false, err
	}
	return rowToAccount(rows[0]), true, nil
}

func (a *Arcade) ListAccounts() ([]store.Account, error) {
	rows, err := a.q(`SELECT FROM account ORDER BY created`, nil)
	if err != nil {
		return nil, err
	}
	var out []store.Account
	for _, r := range rows {
		out = append(out, rowToAccount(r))
	}
	return out, nil
}

func (a *Arcade) CountAccounts() (int, error) {
	rows, err := a.q(`SELECT count(*) AS c FROM account`, nil)
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	return toInt(rows[0]["c"]), nil
}

// NOTE: arcade.go keeps its OWN copy of this whitelist. A field missing from
// either one makes SetAccountField silently no-op, so add to BOTH.
var accountFields = map[string]bool{"approved": true, "auto_mode": true, "trained": true, "role": true, "last_seen": true, "agent_id": true, "department": true, "git_name": true, "token": true}

func (a *Arcade) SetAccountField(email, field string, val any) error {
	if !accountFields[field] {
		return nil
	}
	if b, ok := val.(bool); ok {
		val = b2i(b)
	}
	_, err := a.cmd("UPDATE account SET "+field+"=:v WHERE email=:e", map[string]any{"v": val, "e": email})
	return err
}

// relEdge maps the generic (rel,dstKind) to an ArcadeDB edge type + vertex type.
func relEdge(rel string) (edgeType, dstVertex string, ok bool) {
	switch rel {
	case "OWNS":
		return "Owns", "Module", true
	case "CONTRIBUTES":
		return "Contributes", "Project", true
	}
	return "", "", false
}

// ---- writes ----

func (a *Arcade) UpsertPerson(p store.Person) error {
	_, err := a.cmd(`UPDATE Person SET name=:name, email=:email, commits=:commits,
		first_seen=:first, last_seen=:last, aliases=:aliases, active=:active UPSERT WHERE name=:name`,
		map[string]any{"name": p.Name, "email": p.Email, "commits": p.Commits, "first": p.FirstSeen,
			"last": p.LastSeen, "aliases": p.Aliases, "active": b2i(p.Active)})
	return err
}

func (a *Arcade) UpsertProject(name, repo, kind, ticket, last string, cc int, contribs string) error {
	_, err := a.cmd(`UPDATE Project SET name=:name, repo=:repo, kind=:kind, ticket=:ticket,
		last_activity=:last, commit_count=:cc, contributors=:contribs UPSERT WHERE name=:name`,
		map[string]any{"name": name, "repo": repo, "kind": kind, "ticket": ticket, "last": last, "cc": cc, "contribs": contribs})
	return err
}

func (a *Arcade) UpsertModule(name, repo, summary, ts string) error {
	_, err := a.cmd(`UPDATE Module SET name=:name, repo=:repo, summary=:summary, ts=:ts UPSERT WHERE name=:name`,
		map[string]any{"name": name, "repo": repo, "summary": summary, "ts": ts})
	return err
}

func (a *Arcade) UpsertTech(person, tech string, weight int) error {
	_, err := a.cmd(`UPDATE tech SET person=:person, tech=:tech, weight=:weight
		UPSERT WHERE person=:person AND tech=:tech`,
		map[string]any{"person": person, "tech": tech, "weight": weight})
	return err
}

// AddEdge creates the graph edge idempotently. src is always a Person (already
// upserted in the people pass — we don't create bare Person vertices here, so
// alias-variant authors don't pollute the people count; their edge is simply
// skipped when the FROM subquery is empty). The dst Module/Project vertex is
// ensured, since many owned modules have no summary row of their own.
// ArcadeDB requires IF NOT EXISTS *before* SET.
func (a *Arcade) AddEdge(srcKind, src, rel, dstKind, dst string, weight float64) error {
	edgeType, dstVertex, ok := relEdge(rel)
	if !ok {
		return nil // unknown relation — skip
	}
	if _, err := a.cmd(fmt.Sprintf(`UPDATE %s SET name=:n UPSERT WHERE name=:n`, dstVertex),
		map[string]any{"n": dst}); err != nil {
		return err
	}
	_, err := a.cmd(fmt.Sprintf(`CREATE EDGE %s FROM (SELECT FROM Person WHERE name=:s)
		TO (SELECT FROM %s WHERE name=:d) IF NOT EXISTS SET weight=:w`, edgeType, dstVertex),
		map[string]any{"s": src, "d": dst, "w": weight})
	return err
}

func (a *Arcade) PutDoc(id, kind, ref, person, text, ts string) error {
	// Mirrors the embedded backend: ingest re-writes every doc on every poll, so
	// unchanged text must not be re-embedded — with a paid embedder that would
	// re-bill the whole corpus 48 times a day at the 30-minute poll interval.
	space, h := embed.SpaceOf(a.emb), embed.TextHash(text)
	if rows, err := a.q(`SELECT COALESCE(space,'') AS space, COALESCE(hash,'') AS hash
		FROM doc WHERE id=:id`, map[string]any{"id": id}); err == nil && len(rows) == 1 {
		if str(rows[0]["hash"]) == h && str(rows[0]["space"]) == space {
			return nil
		}
	}
	v := embed.EmbedDocument(a.emb, text)
	arr := make([]any, len(v))
	for i, f := range v {
		arr[i] = f
	}
	_, err := a.cmd(`UPDATE doc SET id=:id, kind=:kind, ref=:ref, person=:person, text=:text, ts=:ts,
		embedding=:emb, space=:space, hash=:hash UPSERT WHERE id=:id`,
		map[string]any{"id": id, "kind": kind, "ref": ref, "person": person, "text": text, "ts": ts,
			"emb": arr, "space": space, "hash": h})
	return err
}

func (a *Arcade) SetMeta(k, v string) error {
	_, err := a.cmd(`UPDATE meta SET k=:k, v=:v UPSERT WHERE k=:k`, map[string]any{"k": k, "v": v})
	return err
}

// ---- reads ----

func (a *Arcade) GetMeta(k string) string {
	rows, err := a.q(`SELECT v FROM meta WHERE k=:k`, map[string]any{"k": k})
	if err != nil || len(rows) == 0 {
		return ""
	}
	return str(rows[0]["v"])
}

func (a *Arcade) Overview() (map[string]any, error) {
	count := func(sql string) int {
		rows, _ := a.q(sql, nil)
		if len(rows) == 0 {
			return 0
		}
		return toInt(rows[0]["c"])
	}
	return map[string]any{
		"people_active":   count(`SELECT count(*) AS c FROM Person WHERE active=1`),
		"people_total":    count(`SELECT count(*) AS c FROM Person`),
		"projects":        count(`SELECT count(*) AS c FROM Project`),
		"modules":         count(`SELECT count(*) AS c FROM Module`),
		"corpus_docs":     count(`SELECT count(*) AS c FROM doc`),
		"ownership_edges": count(`SELECT count(*) AS c FROM Owns`),
		"active_days":     a.GetMeta("active_days"),
	}, nil
}

func (a *Arcade) ListPeople(activeOnly bool) ([]store.Person, error) {
	sql := `SELECT name, email, commits, last_seen, active FROM Person`
	if activeOnly {
		sql += ` WHERE active=1`
	}
	sql += ` ORDER BY commits DESC`
	rows, err := a.q(sql, nil)
	if err != nil {
		return nil, err
	}
	var out []store.Person
	for _, r := range rows {
		out = append(out, store.Person{
			Name: str(r["name"]), Email: str(r["email"]), Commits: toInt(r["commits"]),
			LastSeen: str(r["last_seen"]), Active: toInt(r["active"]) == 1,
		})
	}
	return out, nil
}

func (a *Arcade) GetPerson(name string) (store.Person, bool, error) {
	rows, err := a.q(`SELECT name, email, commits, first_seen, last_seen, active FROM Person WHERE name=:name`,
		map[string]any{"name": name})
	if err != nil {
		return store.Person{}, false, err
	}
	if len(rows) == 0 {
		return store.Person{}, false, nil
	}
	r := rows[0]
	return store.Person{
		Name: str(r["name"]), Email: str(r["email"]), Commits: toInt(r["commits"]),
		FirstSeen: str(r["first_seen"]), LastSeen: str(r["last_seen"]), Active: toInt(r["active"]) == 1,
	}, true, nil
}

// Neighbors uses real graph traversal from the Person vertex along the mapped
// edge type: expand(out('Owns')) / expand(out('Contributes')) yields the
// destination vertices, and we read their name.
func (a *Arcade) Neighbors(kind, name, rel string) ([]string, error) {
	edgeType, _, ok := relEdge(rel)
	if !ok {
		return nil, nil
	}
	rows, err := a.q(
		fmt.Sprintf(`SELECT name FROM (SELECT expand(out('%s')) FROM Person WHERE name=:n)`, edgeType),
		map[string]any{"n": name})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range rows {
		if s := str(r["name"]); s != "" {
			out = append(out, s)
		}
	}
	return out, nil
}

func (a *Arcade) Techs(person string, limit int) ([]store.TechW, error) {
	rows, err := a.q(`SELECT tech, weight FROM tech WHERE person=:p ORDER BY weight DESC LIMIT :lim`,
		map[string]any{"p": person, "lim": limit})
	if err != nil {
		return nil, err
	}
	var out []store.TechW
	for _, r := range rows {
		out = append(out, store.TechW{Tech: str(r["tech"]), Weight: toInt(r["weight"])})
	}
	return out, nil
}

func (a *Arcade) FocusDocs(person string, limit int) ([]store.Doc, error) {
	rows, err := a.q(`SELECT text, ts FROM doc WHERE person=:p AND kind='code-focus' ORDER BY ts DESC LIMIT :lim`,
		map[string]any{"p": person, "lim": limit})
	if err != nil {
		return nil, err
	}
	var out []store.Doc
	for _, r := range rows {
		out = append(out, store.Doc{Text: str(r["text"]), TS: str(r["ts"])})
	}
	return out, nil
}

// Search fetches doc embeddings and ranks Go-side with cosine (no native vector
// index in ArcadeDB 26.9.1 over SQL).
func (a *Arcade) Search(query string, people map[string]bool, k int) ([]store.Hit, error) {
	qv := a.emb.Embed(query)
	// Only the active embedder's vectors are comparable; rows written before the
	// space property existed are local by definition (see store.Search).
	space := embed.SpaceOf(a.emb)
	rows, err := a.q(`SELECT id, kind, ref, person, text, ts, embedding FROM doc
		WHERE COALESCE(space,:local) = :space`,
		map[string]any{"local": embed.LocalSpace, "space": space})
	if err != nil {
		return nil, err
	}
	// Two passes: collect the eligible candidates, then weight the query's terms by
	// how rare they are ACROSS THOSE CANDIDATES before scoring. A term carried by
	// nearly all of them cannot separate them, and scoring one document at a time
	// has no way to know that.
	type cand struct {
		h   store.Hit
		vec []float32
	}
	var cands []cand
	texts := make([]string, 0, len(rows))
	for _, r := range rows {
		person := str(r["person"])
		// strict person scoping (see Embedded.Search) — an agent only ever sees
		// its own person's docs, never another's or shared org docs.
		if len(people) > 0 && !people[person] {
			continue
		}
		txt := str(r["text"])
		cands = append(cands, cand{
			h: store.Hit{ID: str(r["id"]), Kind: str(r["kind"]), Ref: str(r["ref"]),
				Person: person, Text: txt, TS: str(r["ts"])},
			vec: toVec(r["embedding"]),
		})
		texts = append(texts, txt)
	}
	w := embed.Weights(texts)
	hits := make([]store.Hit, 0, len(cands))
	for _, c := range cands {
		c.h.Score = embed.HybridW(qv, query, c.vec, c.h.Text, w)
		hits = append(hits, c.h)
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if k > 0 && len(hits) > k {
		hits = hits[:k]
	}
	return hits, nil
}

// CountActiveProjects traverses the person's Contributes edges to projects
// touched within the window.
func (a *Arcade) CountActiveProjects(person, cutoff string) (int, error) {
	rows, err := a.q(`SELECT count(*) AS c FROM (SELECT expand(out('Contributes'))
		FROM Person WHERE name=:p) WHERE last_activity >= :cut`,
		map[string]any{"p": person, "cut": cutoff})
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 {
		return 0, nil
	}
	return toInt(rows[0]["c"]), nil
}

// ---- chat ----

func (a *Arcade) UpsertAgent(id, person, email string) error {
	_, err := a.cmd(`UPDATE agent SET id=:id, person=:person, email=:email, created=:created UPSERT WHERE id=:id`,
		map[string]any{"id": id, "person": person, "email": email, "created": time.Now().Format(time.RFC3339)})
	return err
}

func (a *Arcade) ListAgents() ([]store.Agent, error) {
	rows, err := a.q(`SELECT id, person, email, created FROM agent ORDER BY person`, nil)
	if err != nil {
		return nil, err
	}
	var out []store.Agent
	for _, r := range rows {
		out = append(out, store.Agent{ID: str(r["id"]), Person: str(r["person"]),
			Email: str(r["email"]), Created: str(r["created"])})
	}
	return out, nil
}

func (a *Arcade) SendMessage(from, to, body, conv, msgID, ts string) error {
	pa, pb := from, to
	if pa > pb {
		pa, pb = pb, pa
	}
	if _, err := a.cmd(`UPDATE conversation SET id=:id, a=:a, b=:b, last_ts=:ts UPSERT WHERE id=:id`,
		map[string]any{"id": conv, "a": pa, "b": pb, "ts": ts}); err != nil {
		return err
	}
	if _, err := a.cmd(`UPDATE message SET id=:id, conv=:conv, sender=:sender, body=:body, ts=:ts UPSERT WHERE id=:id`,
		map[string]any{"id": msgID, "conv": conv, "sender": from, "body": body, "ts": ts}); err != nil {
		return err
	}
	return a.PutDoc("chat:"+msgID, "message", conv, from, body, ts)
}

func (a *Arcade) History(conv string) ([]store.Message, error) {
	rows, err := a.q(`SELECT sender, body, ts FROM message WHERE conv=:c ORDER BY ts`, map[string]any{"c": conv})
	if err != nil {
		return nil, err
	}
	var out []store.Message
	for _, r := range rows {
		out = append(out, store.Message{Sender: str(r["sender"]), Body: str(r["body"]), TS: str(r["ts"])})
	}
	return out, nil
}

func (a *Arcade) AgentConversations(agent string) (map[string]bool, error) {
	rows, err := a.q(`SELECT id FROM conversation WHERE a=:x OR b=:x`, map[string]any{"x": agent})
	if err != nil {
		return nil, err
	}
	convs := map[string]bool{}
	for _, r := range rows {
		convs[str(r["id"])] = true
	}
	return convs, nil
}

func (a *Arcade) RankAgentMessages(agent string, qv []float32, k int) ([]store.ScoredMsg, error) {
	convs, err := a.AgentConversations(agent)
	if err != nil {
		return nil, err
	}
	rows, err := a.q(`SELECT ref, person, text, ts, embedding FROM doc WHERE kind='message'`, nil)
	if err != nil {
		return nil, err
	}
	var ms []store.ScoredMsg
	for _, r := range rows {
		conv := str(r["ref"])
		if !convs[conv] {
			continue
		}
		ms = append(ms, store.ScoredMsg{Conv: conv, Sender: str(r["person"]), Text: str(r["text"]),
			TS: str(r["ts"]), Score: embed.Cosine(qv, toVec(r["embedding"]))})
	}
	sort.Slice(ms, func(i, j int) bool { return ms[i].Score > ms[j].Score })
	if k > 0 && len(ms) > k {
		ms = ms[:k]
	}
	return ms, nil
}

// ---- value coercion (ArcadeDB JSON is untyped) ----

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func str(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func toInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	}
	return 0
}

func toVec(v any) []float32 {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]float32, len(arr))
	for i, x := range arr {
		if f, ok := x.(float64); ok {
			out[i] = float32(f)
		}
	}
	return out
}
