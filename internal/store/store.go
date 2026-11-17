// Package store is ACE's knowledge graph + vector store. Embedded is the
// default backend: one SQLite file (pure-Go, no cgo) holds the graph
// (people/modules/projects vertices; OWNS/CONTRIBUTES edges), a text corpus
// (doc) with per-doc embeddings (vec), and the agent-to-agent chat. Vector
// search is Go-side cosine over a graph-filtered candidate set = GraphRAG.
// Embedded implements the Store interface; arcade.Arcade is the other impl.
package store

import (
	"database/sql"
	"encoding/binary"
	"math"
	"sort"
	"strings"
	"time"

	"ace/internal/embed"

	_ "modernc.org/sqlite"
)

type Embedded struct {
	db  *sql.DB
	emb embed.Embedder
}

const schema = `
CREATE TABLE IF NOT EXISTS person (
  name TEXT PRIMARY KEY, email TEXT, commits INTEGER DEFAULT 0,
  first_seen TEXT, last_seen TEXT, aliases TEXT, active INTEGER DEFAULT 1
);
CREATE TABLE IF NOT EXISTS project (
  name TEXT PRIMARY KEY, repo TEXT, kind TEXT, ticket TEXT,
  last_activity TEXT, commit_count INTEGER DEFAULT 0, contributors TEXT
);
CREATE TABLE IF NOT EXISTS module (
  name TEXT, repo TEXT, summary TEXT, ts TEXT, PRIMARY KEY(name, repo)
);
CREATE TABLE IF NOT EXISTS tech (
  person TEXT, tech TEXT, weight INTEGER, PRIMARY KEY(person, tech)
);
CREATE TABLE IF NOT EXISTS edge (
  src_kind TEXT, src TEXT, rel TEXT, dst_kind TEXT, dst TEXT, weight REAL DEFAULT 1,
  PRIMARY KEY(src_kind, src, rel, dst_kind, dst)
);
CREATE TABLE IF NOT EXISTS doc (
  id TEXT PRIMARY KEY, kind TEXT, ref TEXT, person TEXT, text TEXT, ts TEXT
);
CREATE TABLE IF NOT EXISTS vec (
  doc_id TEXT PRIMARY KEY, dim INTEGER, v BLOB, space TEXT, hash TEXT
);
CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v TEXT);
CREATE TABLE IF NOT EXISTS agent (
  id TEXT PRIMARY KEY, person TEXT, email TEXT, created TEXT
);
CREATE TABLE IF NOT EXISTS conversation (
  id TEXT PRIMARY KEY, a TEXT, b TEXT, created TEXT, last_ts TEXT
);
CREATE TABLE IF NOT EXISTS message (
  id TEXT PRIMARY KEY, conv TEXT, sender TEXT, body TEXT, ts TEXT
);
CREATE TABLE IF NOT EXISTS account (
  email TEXT PRIMARY KEY, name TEXT, role TEXT, department TEXT, git_name TEXT, token TEXT, agent_id TEXT,
  approved INTEGER DEFAULT 0, auto_mode INTEGER DEFAULT 0, trained INTEGER DEFAULT 0,
  created TEXT, last_seen TEXT
);
CREATE INDEX IF NOT EXISTS ix_account_token ON account(token);
CREATE INDEX IF NOT EXISTS ix_edge_src ON edge(src_kind, src, rel);
CREATE INDEX IF NOT EXISTS ix_edge_dst ON edge(dst_kind, dst, rel);
CREATE INDEX IF NOT EXISTS ix_doc_person ON doc(person);
CREATE INDEX IF NOT EXISTS ix_doc_kind ON doc(kind);
CREATE INDEX IF NOT EXISTS ix_msg_conv ON message(conv, ts);
`

// Open returns the embedded SQLite-backed Store.
func Open(path string, emb embed.Embedder) (*Embedded, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(8000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		return nil, err
	}
	// best-effort migration for pre-existing DBs (ignored if column already there)
	db.Exec(`ALTER TABLE account ADD COLUMN department TEXT`)
	db.Exec(`ALTER TABLE account ADD COLUMN git_name TEXT`)
	// Vectors made by different embedders are not comparable even at the same
	// dimension, so each vector records which embedder produced it; `hash` lets
	// PutDoc skip re-embedding text that has not changed.
	db.Exec(`ALTER TABLE vec ADD COLUMN space TEXT`)
	db.Exec(`ALTER TABLE vec ADD COLUMN hash TEXT`)
	e := &Embedded{db: db, emb: emb}
	e.SetMeta("backend", "embedded")
	return e, nil
}

func (s *Embedded) DB() *sql.DB         { return s.db }
func (s *Embedded) Emb() embed.Embedder { return s.emb }
func (s *Embedded) Close() error        { return s.db.Close() }

// ---- vector encoding ----

func encodeVec(v []float32) []byte {
	b := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[i*4:], math.Float32bits(f))
	}
	return b
}

func decodeVec(b []byte) []float32 {
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return v
}

// DecodeVec exposes the float32 BLOB decoder to other packages.
func DecodeVec(b []byte) []float32 { return decodeVec(b) }

// ---- writes ----

func (s *Embedded) UpsertPerson(p Person) error {
	active := 0
	if p.Active {
		active = 1
	}
	_, err := s.db.Exec(`INSERT INTO person(name,email,commits,first_seen,last_seen,aliases,active)
		VALUES(?,?,?,?,?,?,?) ON CONFLICT(name) DO UPDATE SET email=excluded.email,
		commits=excluded.commits,first_seen=excluded.first_seen,last_seen=excluded.last_seen,
		aliases=excluded.aliases,active=excluded.active`,
		p.Name, p.Email, p.Commits, p.FirstSeen, p.LastSeen, p.Aliases, active)
	return err
}

func (s *Embedded) UpsertProject(name, repo, kind, ticket, last string, cc int, contribs string) error {
	_, err := s.db.Exec(`INSERT INTO project(name,repo,kind,ticket,last_activity,commit_count,contributors)
		VALUES(?,?,?,?,?,?,?) ON CONFLICT(name) DO UPDATE SET last_activity=excluded.last_activity,
		commit_count=excluded.commit_count,contributors=excluded.contributors`,
		name, repo, kind, ticket, last, cc, contribs)
	return err
}

func (s *Embedded) UpsertModule(name, repo, summary, ts string) error {
	_, err := s.db.Exec(`INSERT INTO module(name,repo,summary,ts) VALUES(?,?,?,?)
		ON CONFLICT(name,repo) DO UPDATE SET summary=excluded.summary,ts=excluded.ts`, name, repo, summary, ts)
	return err
}

func (s *Embedded) UpsertTech(person, tech string, weight int) error {
	_, err := s.db.Exec(`INSERT INTO tech(person,tech,weight) VALUES(?,?,?)
		ON CONFLICT(person,tech) DO UPDATE SET weight=excluded.weight`, person, tech, weight)
	return err
}

func (s *Embedded) AddEdge(srcKind, src, rel, dstKind, dst string, weight float64) error {
	_, err := s.db.Exec(
		`INSERT INTO edge(src_kind,src,rel,dst_kind,dst,weight) VALUES(?,?,?,?,?,?)
		 ON CONFLICT(src_kind,src,rel,dst_kind,dst) DO UPDATE SET weight=excluded.weight`,
		srcKind, src, rel, dstKind, dst, weight)
	return err
}

func (s *Embedded) PutDoc(id, kind, ref, person, text, ts string) error {
	if _, err := s.db.Exec(
		`INSERT INTO doc(id,kind,ref,person,text,ts) VALUES(?,?,?,?,?,?)
		 ON CONFLICT(id) DO UPDATE SET kind=excluded.kind,ref=excluded.ref,
		   person=excluded.person,text=excluded.text,ts=excluded.ts`,
		id, kind, ref, person, text, ts); err != nil {
		return err
	}
	// Re-embedding is the expensive part once a paid embedder is in play, and
	// ingest re-writes every module summary, update and note on EVERY poll. With
	// a 30-minute poll that would re-bill the whole corpus 48 times a day, so
	// skip any doc whose text and embedder are unchanged.
	space, h := embed.SpaceOf(s.emb), embed.TextHash(text)
	var curSpace, curHash string
	_ = s.db.QueryRow(`SELECT COALESCE(space,''),COALESCE(hash,'') FROM vec WHERE doc_id=?`, id).
		Scan(&curSpace, &curHash)
	if curHash == h && curSpace == space {
		return nil
	}
	v := embed.EmbedDocument(s.emb, text)
	_, err := s.db.Exec(
		`INSERT INTO vec(doc_id,dim,v,space,hash) VALUES(?,?,?,?,?)
		 ON CONFLICT(doc_id) DO UPDATE SET dim=excluded.dim,v=excluded.v,
		   space=excluded.space,hash=excluded.hash`,
		id, len(v), encodeVec(v), space, h)
	return err
}

func (s *Embedded) SetMeta(k, v string) error {
	_, err := s.db.Exec(`INSERT INTO meta(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v)
	return err
}

// ---- reads ----

func (s *Embedded) GetMeta(k string) string {
	var v string
	s.db.QueryRow(`SELECT v FROM meta WHERE k=?`, k).Scan(&v)
	return v
}

func (s *Embedded) Overview() (map[string]any, error) {
	q := func(sql string) int {
		var n int
		s.db.QueryRow(sql).Scan(&n)
		return n
	}
	return map[string]any{
		"people_active":   q(`SELECT COUNT(*) FROM person WHERE active=1`),
		"people_total":    q(`SELECT COUNT(*) FROM person`),
		"projects":        q(`SELECT COUNT(*) FROM project`),
		"modules":         q(`SELECT COUNT(DISTINCT name) FROM module`),
		"corpus_docs":     q(`SELECT COUNT(*) FROM doc`),
		"ownership_edges": q(`SELECT COUNT(*) FROM edge WHERE rel='OWNS'`),
		"active_days":     s.GetMeta("active_days"),
	}, nil
}

func (s *Embedded) ListPeople(activeOnly bool) ([]Person, error) {
	q := `SELECT name,COALESCE(email,''),commits,COALESCE(last_seen,''),active FROM person`
	if activeOnly {
		q += ` WHERE active=1`
	}
	q += ` ORDER BY commits DESC`
	rows, err := s.db.Query(q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Person
	for rows.Next() {
		var p Person
		var act int
		rows.Scan(&p.Name, &p.Email, &p.Commits, &p.LastSeen, &act)
		p.Active = act == 1
		out = append(out, p)
	}
	return out, nil
}

func (s *Embedded) GetPerson(name string) (Person, bool, error) {
	var p Person
	var act int
	err := s.db.QueryRow(`SELECT name,COALESCE(email,''),commits,COALESCE(first_seen,''),COALESCE(last_seen,''),active
		FROM person WHERE name=?`, name).Scan(&p.Name, &p.Email, &p.Commits, &p.FirstSeen, &p.LastSeen, &act)
	if err == sql.ErrNoRows {
		return p, false, nil
	}
	if err != nil {
		return p, false, err
	}
	p.Active = act == 1
	return p, true, nil
}

func (s *Embedded) Neighbors(kind, name, rel string) ([]string, error) {
	rows, err := s.db.Query(
		`SELECT dst FROM edge WHERE src_kind=? AND src=? AND rel=? ORDER BY weight DESC`, kind, name, rel)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var d string
		rows.Scan(&d)
		out = append(out, d)
	}
	return out, nil
}

func (s *Embedded) Techs(person string, limit int) ([]TechW, error) {
	rows, err := s.db.Query(`SELECT tech,weight FROM tech WHERE person=? ORDER BY weight DESC LIMIT ?`, person, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TechW
	for rows.Next() {
		var t TechW
		rows.Scan(&t.Tech, &t.Weight)
		out = append(out, t)
	}
	return out, nil
}

func (s *Embedded) FocusDocs(person string, limit int) ([]Doc, error) {
	rows, err := s.db.Query(`SELECT text,COALESCE(ts,'') FROM doc WHERE person=? AND kind='code-focus'
		ORDER BY ts DESC LIMIT ?`, person, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Doc
	for rows.Next() {
		var d Doc
		rows.Scan(&d.Text, &d.TS)
		out = append(out, d)
	}
	return out, nil
}

func (s *Embedded) Search(query string, people map[string]bool, k int) ([]Hit, error) {
	q := s.emb.Embed(query)
	// Only vectors from the ACTIVE embedder are comparable — a hashed 256-dim
	// vector and a Voyage 256-dim vector are both 256 numbers and completely
	// unrelated. Rows from an older space are skipped until they are re-embedded.
	space := embed.SpaceOf(s.emb)
	// Rows written before the space column existed are local BY DEFINITION —
	// coalescing them to the active space would silently mix Voyage and hashed
	// vectors the moment a paid embedder is switched on.
	rows, err := s.db.Query(`SELECT d.id,d.kind,d.ref,d.person,d.text,d.ts,v.v
		FROM doc d JOIN vec v ON v.doc_id=d.id
		WHERE COALESCE(v.space,?)=?`, embed.LocalSpace, space)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// Same two-pass shape as the arcade backend: gather candidates, derive the term
	// weights from that population, then score. See embed.Weights.
	type cand struct {
		h   Hit
		vec []float32
	}
	var cands []cand
	var texts []string
	for rows.Next() {
		var h Hit
		var blob []byte
		if err := rows.Scan(&h.ID, &h.Kind, &h.Ref, &h.Person, &h.Text, &h.TS, &blob); err != nil {
			return nil, err
		}
		// strict person scoping: when a people filter is set, ONLY that person's
		// own docs are eligible (empty-person org docs are excluded too), so an
		// agent can never answer from another person's — or shared — work.
		if len(people) > 0 && !people[h.Person] {
			continue
		}
		cands = append(cands, cand{h: h, vec: decodeVec(blob)})
		texts = append(texts, h.Text)
	}
	w := embed.Weights(texts)
	hits := make([]Hit, 0, len(cands))
	for _, c := range cands {
		c.h.Score = embed.HybridW(q, query, c.vec, c.h.Text, w)
		hits = append(hits, c.h)
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if k > 0 && len(hits) > k {
		hits = hits[:k]
	}
	return hits, nil
}

func (s *Embedded) CountActiveProjects(person, cutoff string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM edge e JOIN project p ON p.name=e.dst
		WHERE e.src_kind='person' AND e.src=? AND e.rel='CONTRIBUTES'
		  AND e.dst_kind='project' AND p.last_activity>=?`, person, cutoff).Scan(&n)
	return n, err
}

// ---- chat ----

func (s *Embedded) UpsertAgent(id, person, email string) error {
	_, err := s.db.Exec(`INSERT INTO agent(id,person,email,created) VALUES(?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET person=excluded.person,email=excluded.email`,
		id, person, email, time.Now().Format(time.RFC3339))
	return err
}

func (s *Embedded) ListAgents() ([]Agent, error) {
	rows, err := s.db.Query(`SELECT id,person,COALESCE(email,''),COALESCE(created,'') FROM agent ORDER BY person`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Agent
	for rows.Next() {
		var a Agent
		rows.Scan(&a.ID, &a.Person, &a.Email, &a.Created)
		out = append(out, a)
	}
	return out, nil
}

func (s *Embedded) SendMessage(from, to, body, conv, msgID, ts string) error {
	a, b := from, to
	if a > b {
		a, b = b, a
	}
	if _, err := s.db.Exec(`INSERT INTO conversation(id,a,b,created,last_ts) VALUES(?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET last_ts=excluded.last_ts`, conv, a, b, ts, ts); err != nil {
		return err
	}
	if _, err := s.db.Exec(`INSERT INTO message(id,conv,sender,body,ts) VALUES(?,?,?,?,?)`,
		msgID, conv, from, body, ts); err != nil {
		return err
	}
	// vectorize the message into the corpus (agent conversation memory)
	return s.PutDoc("chat:"+msgID, "message", conv, from, body, ts)
}

func (s *Embedded) History(conv string) ([]Message, error) {
	rows, err := s.db.Query(`SELECT sender,body,ts FROM message WHERE conv=? ORDER BY ts`, conv)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		rows.Scan(&m.Sender, &m.Body, &m.TS)
		out = append(out, m)
	}
	return out, nil
}

func (s *Embedded) AgentConversations(agent string) (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT id FROM conversation WHERE a=? OR b=?`, agent, agent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	convs := map[string]bool{}
	for rows.Next() {
		var id string
		rows.Scan(&id)
		convs[id] = true
	}
	return convs, nil
}

func (s *Embedded) RankAgentMessages(agent string, qv []float32, k int) ([]ScoredMsg, error) {
	convs, err := s.AgentConversations(agent)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT d.ref,d.person,d.text,d.ts,v.v FROM doc d
		JOIN vec v ON v.doc_id=d.id WHERE d.kind='message'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ms []ScoredMsg
	for rows.Next() {
		var conv, sender, text, ts string
		var blob []byte
		rows.Scan(&conv, &sender, &text, &ts, &blob)
		if !convs[conv] {
			continue
		}
		ms = append(ms, ScoredMsg{conv, sender, text, ts, embed.Cosine(qv, decodeVec(blob))})
	}
	sort.Slice(ms, func(i, j int) bool { return ms[i].Score > ms[j].Score })
	if k > 0 && len(ms) > k {
		ms = ms[:k]
	}
	return ms, nil
}

// ---- accounts ----

func b2iBool(b bool) int {
	if b {
		return 1
	}
	return 0
}

func scanAccount(sc interface{ Scan(...any) error }) (Account, error) {
	var a Account
	var appr, auto, tr int
	err := sc.Scan(&a.Email, &a.Name, &a.Role, &a.Department, &a.GitName, &a.Token, &a.AgentID, &appr, &auto, &tr, &a.Created, &a.LastSeen)
	a.Approved, a.AutoMode, a.Trained = appr == 1, auto == 1, tr == 1
	return a, err
}

func (s *Embedded) UpsertAccount(a Account) error {
	_, err := s.db.Exec(`INSERT INTO account(email,name,role,department,git_name,token,agent_id,approved,auto_mode,trained,created,last_seen)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(email) DO UPDATE SET name=excluded.name,role=excluded.role,
		department=excluded.department,git_name=excluded.git_name,token=excluded.token,agent_id=excluded.agent_id,
		approved=excluded.approved,auto_mode=excluded.auto_mode,trained=excluded.trained,last_seen=excluded.last_seen`,
		a.Email, a.Name, a.Role, a.Department, a.GitName, a.Token, a.AgentID, b2iBool(a.Approved), b2iBool(a.AutoMode), b2iBool(a.Trained), a.Created, a.LastSeen)
	return err
}

const accCols = `email,name,role,COALESCE(department,''),COALESCE(git_name,''),token,agent_id,approved,auto_mode,trained,COALESCE(created,''),COALESCE(last_seen,'')`

func (s *Embedded) GetAccount(email string) (Account, bool, error) {
	a, err := scanAccount(s.db.QueryRow(`SELECT `+accCols+` FROM account WHERE email=?`, email))
	if err == sql.ErrNoRows {
		return Account{}, false, nil
	}
	return a, err == nil, err
}

func (s *Embedded) AccountByToken(token string) (Account, bool, error) {
	if token == "" {
		return Account{}, false, nil
	}
	a, err := scanAccount(s.db.QueryRow(`SELECT `+accCols+` FROM account WHERE token=?`, token))
	if err == sql.ErrNoRows {
		return Account{}, false, nil
	}
	return a, err == nil, err
}

func (s *Embedded) ListAccounts() ([]Account, error) {
	rows, err := s.db.Query(`SELECT ` + accCols + ` FROM account ORDER BY created`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

func (s *Embedded) CountAccounts() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM account`).Scan(&n)
	return n, err
}

// NOTE: arcade.go keeps its OWN copy of this whitelist. A field missing from
// either one makes SetAccountField silently no-op, so add to BOTH.
var accountFields = map[string]bool{"approved": true, "auto_mode": true, "trained": true, "role": true, "last_seen": true, "agent_id": true, "department": true, "git_name": true, "token": true}

func (s *Embedded) SetAccountField(email, field string, val any) error {
	if !accountFields[field] {
		return nil
	}
	if b, ok := val.(bool); ok {
		val = b2iBool(b)
	}
	_, err := s.db.Exec(`UPDATE account SET `+field+`=? WHERE email=?`, val, email)
	return err
}

// ---- helpers ----

func ActiveCutoff(days int) string {
	return time.Now().AddDate(0, 0, -days).Format("2006-01-02")
}

func Truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n]
	}
	return s
}
