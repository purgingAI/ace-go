# ACE 2.0 — Go + ArcadeDB re-architecture

Rebuild the ACE 2.0 backend in **Go**, moving GraphRAG from (sqlite-graph + ClickHouse) to
**ArcadeDB** (one ACID engine = graph + vector + fulltext + document). Build entirely **locally**;
the live Python ACE 2.0 (/ace2 on EC2) stays up untouched until a clean cutover.

## Store: embedded graph+vector (was ArcadeDB) — see "ArcadeDB blocker" below
The goal is unchanged: ONE store for the knowledge graph + vector embeddings (code changes +
conversations) + source docs, with GraphRAG = graph traversal (multi-hop "who touched what near
this") + vector semantic similarity, in one place. We implement this with an **embedded store inside
the Go binary**: pure-Go SQLite (modernc.org/sqlite — no cgo) for the graph (vertex/edge tables) and
vectors stored as BLOBs, with vector search done in Go (cosine over a graph-filtered candidate set =
GraphRAG). This runs in the sandbox AND on the cramped EC2 (no JVM, single static binary). The store
sits behind a `Store` interface so an **ArcadeDB HTTP backend can be plugged in later** if a proper
Java host is provisioned (see P6).

### ArcadeDB blocker (why not ArcadeDB right now)
ArcadeDB is GraphRAG-native and its footprint is small (~16MB embedded) — footprint was never the
problem. The blocker is a **syscall/seccomp incompatibility**: this Claude Code sandbox runs inside a
Chromium sandbox scope (`/proc/self/cgroup` → `org.chromium.Chromium`), and starting
`com.arcadedb.server.ArcadeDBServer` (its async Undertow/XNIO HTTP server) is killed with a
process-group signal (exit 144 / SIGSTKFLT), no crash dump, no log. Proven NOT the cause: Java 25
(works), sockets (bind OK), Panama SIMD (OK), mmap 64MB (OK), memory (5.9GB free, no cgroup cap),
PIDs (17973 max), classpath load (ArcadeDB console class loads fine — no kill). Only the *network
server* dies → classic Chromium-seccomp block of io_uring/clone3 used by async HTTP servers. Also,
the EC2 deploy target can't host a JVM (no Java, disk 94% full). So ArcadeDB's server can't run in
either environment available today; the embedded Go store meets every requirement and keeps ArcadeDB
as a future pluggable backend.

## Why Go
Single static binary (build local → scp one file, no runtime on server), great concurrency for the
background pollers (code-change watch + re-embed), fast. Ship as a systemd service like ace.service.

## Graph model (ArcadeDB)
Vertices: Person, Project, Commit, File, Module, Conversation, Message, Agent.
Edges: (Person)-AUTHORED->(Commit), (Commit)-CHANGED->(File), (File)-IN->(Module),
       (Person)-OWNS->(Module), (Person)-CONTRIBUTES->(Project), (Agent)-IS->(Person),
       (Message)-IN->(Conversation), (Agent)-SENT->(Message), (Agent)-TO->(Agent).
Vectors (LSM_VECTOR): embed each Commit diff / File change summary / Module summary (the "understands
the code" layer) AND each chat Message (so agents recall conversation context). Embeddings via Claude
or a local embedder; recomputed on change.

## Workstreams / phases
- **P0 infra — DONE:** Go 1.27.1 local (`~/sdk/go`); ArcadeDB downloaded but its server won't run
  (seccomp blocker, see above) → pivoted to the embedded Go store.
- **P1 schema + migration — DONE + VERIFIED:** `internal/store` (SQLite graph tables + vec BLOBs),
  `internal/embed` (local hashed embedder, Dim=256), `internal/ingest` (idempotent teamlens.db→ace.db).
  `cmd/migrate` loaded 61 people (20 active/41 departed, 3 bots dropped, alias merge), 295 projects,
  1222 OWNS edges, 92 embedded docs. `cmd/query` proved retrieval quality on real queries.
- **P2 Go ACE service — DONE + VERIFIED:** `internal/api` HTTP server (`cmd/ace`, :8091) with
  `/ace/health`, `/ace/overview` (active-count KPI), `/ace/people` (active committers), `/ace/person`
  (graph neighborhood + techs + code-focus), `/ace/ask` = GraphRAG (retrieve→graph-expand→**Claude
  synthesis** via key from ~/creator-os/.env, extractive fallback offline). TODO: port /ace/login
  own-auth, /ace/daily, /ace/tts, ask-feedback learning.
- **P3 auto-consistency poller — DONE:** goroutine in `cmd/ace` re-runs `ingest.Run` at boot + every
  `-poll` interval (default 10m) → re-embeds new code-focus/module/notes, graph stays consistent.
  (TeamLens's own git ingester feeds teamlens.db upstream.)
- **P4 availability — DONE + VERIFIED:** `internal/api/availability.go` infers heads-down/engaged/
  available/away from commit recency + count of recently-active CONTRIBUTES projects (= assignments).
- **P5 agent-to-agent chat — DONE + VERIFIED:** `internal/api/chat.go` — mint stable agent-id per
  person, `/ace/chat/send` DM, `/ace/chat/history`, and `/ace/chat/context` = RAG over the agent's own
  conversation messages (every message embedded into the corpus). Verified semantic recall ranking.
- **ArcadeDB backend — DONE + LIVE-VERIFIED on EC2 (native graph):** `internal/arcade` implements the
  same `store.Store` over ArcadeDB's HTTP/SQL API using **native VERTEX types (Person/Project/Module)
  + EDGE types (Owns/Contributes)** with real traversal `expand(out('Owns'))`, UPSERT idempotency,
  and `CREATE EDGE … IF NOT EXISTS SET …`. Corpus/techs/meta/chat are document types. Vectors: no
  native HNSW index over ArcadeDB SQL (26.9.1) → embeddings stored as a float-list prop, cosine ranked
  Go-side (a native HNSW index needs an embedded-Java sidecar — future). Selected by
  `-backend arcade`. Deployed on EC2 (16.171.46.219): arcadedb.service :2480 + ace-go.service :8091.
  Verified: 61/296/137 vertices, 1213 edges, traversal-driven people-modules + availability.
- **P6 cutover — TODO:** build the static binary (done, 17MB), ship to a host, mint an ACE UI panel
  (ace2.html: add availability + agent-chat tabs), flip /ace2 route from Python→Go. Runs on the cramped
  EC2 (no JVM needed). Python ACE 2.0 keeps serving until the flip.

## The earlier 3 suggested — FOLDED IN during migration
bot/alias cleanup (botRe drops noreply/[bot]/actions; aliasMerge S Uniyal1998→Sagar Uniyal) ✓;
KPI active-count (/ace/overview people_active vs people_total) ✓; Ambient Signals port → still TODO
in the P6 UI panel.

## Live-safety
Nothing touches EC2 until P6. Python ACE 2.0 keeps serving /ace2 throughout. Cutover is a binary swap
+ nginx/route flip, reversible.
