package store

import "ace/internal/embed"

// Store is the backend-agnostic knowledge graph + vector API that the ACE
// service and ingester talk to. Two implementations exist: Embedded (pure-Go
// SQLite + Go-side cosine, runs anywhere) and arcade.Arcade (ArcadeDB over
// HTTP, for a host that can run the JVM server). Selecting one is a flag.
type Store interface {
	// ---- writes (ingest) ----
	UpsertPerson(p Person) error
	UpsertProject(name, repo, kind, ticket, last string, commitCount int, contributors string) error
	UpsertModule(name, repo, summary, ts string) error
	UpsertTech(person, tech string, weight int) error
	AddEdge(srcKind, src, rel, dstKind, dst string, weight float64) error
	PutDoc(id, kind, ref, person, text, ts string) error
	SetMeta(k, v string) error

	// ---- reads ----
	GetMeta(k string) string
	Overview() (map[string]any, error)
	ListPeople(activeOnly bool) ([]Person, error)
	GetPerson(name string) (Person, bool, error)
	Neighbors(kind, name, rel string) ([]string, error)
	Techs(person string, limit int) ([]TechW, error)
	FocusDocs(person string, limit int) ([]Doc, error)
	Search(query string, people map[string]bool, k int) ([]Hit, error)
	CountActiveProjects(person, cutoff string) (int, error)

	// ---- agent-to-agent chat ----
	UpsertAgent(id, person, email string) error
	ListAgents() ([]Agent, error)
	SendMessage(from, to, body, conv, msgID, ts string) error
	History(conv string) ([]Message, error)
	AgentConversations(agent string) (map[string]bool, error)
	RankAgentMessages(agent string, qv []float32, k int) ([]ScoredMsg, error)

	// ---- accounts (onboarding, approval, agents, online, auto-mode) ----
	UpsertAccount(a Account) error
	GetAccount(email string) (Account, bool, error)
	AccountByToken(token string) (Account, bool, error)
	ListAccounts() ([]Account, error)
	CountAccounts() (int, error)
	// SetAccountField updates one whitelisted field (approved, auto_mode,
	// trained, role, last_seen, agent_id) — keeps the interface small.
	SetAccountField(email, field string, val any) error

	Emb() embed.Embedder
	Close() error
}

// ---- shared DTOs ----

type Person struct {
	Name      string `json:"name"`
	Email     string `json:"email,omitempty"`
	Commits   int    `json:"commits"`
	FirstSeen string `json:"first_seen,omitempty"`
	LastSeen  string `json:"last_seen,omitempty"`
	Aliases   string `json:"aliases,omitempty"`
	Active    bool   `json:"active"`
}

type TechW struct {
	Tech   string `json:"tech"`
	Weight int    `json:"weight"`
}

type Doc struct {
	Text string `json:"text"`
	TS   string `json:"ts"`
}

type Hit struct {
	ID, Kind, Ref, Person, Text, TS string
	Score                           float64
}

type Agent struct {
	ID      string `json:"agent_id"`
	Person  string `json:"person"`
	Email   string `json:"email,omitempty"`
	Created string `json:"created,omitempty"`
}

type Message struct {
	Sender string `json:"sender"`
	Body   string `json:"body"`
	TS     string `json:"ts"`
	Conv   string `json:"conv,omitempty"`
}

type ScoredMsg struct {
	Conv   string  `json:"Conv"`
	Sender string  `json:"Sender"`
	Text   string  `json:"Text"`
	TS     string  `json:"TS"`
	Score  float64 `json:"Score"`
}

// Account is an onboarded ACE user (distinct from a git committer Person). It
// carries auth, the admin-approval gate, its own agent id, and the live
// online/auto-mode state.
type Account struct {
	Email      string `json:"email"`
	Name       string `json:"name"`
	Role       string `json:"role"`       // admin | member
	Department string `json:"department"` // tech | product | sales | marketing | ...
	GitName    string `json:"git_name"`   // resolved git committer identity (knowledge scope); may differ from display Name
	Token      string `json:"-"`          // never serialized to other users
	AgentID    string `json:"agent_id"`   // empty for non-tech (no agent)
	Approved   bool   `json:"approved"`
	AutoMode   bool   `json:"auto_mode"`
	Trained    bool   `json:"trained"`
	Created    string `json:"created"`
	LastSeen   string `json:"last_seen"`
}
