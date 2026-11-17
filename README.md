# ACE 2.0 — GraphRAG over your company's git history (Go)

ACE turns an engineering org's git history into a **knowledge graph + vector store** and answers
questions like *"who owns the billing module?"* or *"why did payment retries change last month?"*
with cited commits, files and people.

**Highlights**
- **Single static Go binary** (pure-Go SQLite, no cgo, no JVM), so you can `scp` it to any box
- **GraphRAG retrieval**: people ↔ commits ↔ files ↔ modules, blended with lexical and vector search
- **Agent mesh**: every onboarded engineer gets an agent grounded in their own commits
- **Live knowledge routing & co-work sessions**: ask a question and it routes to the person/agent who knows
- Optional **ArcadeDB** backend for a real graph DB at scale

```bash
go build -o ace ./cmd/ace
./ace                                   # serves on :8091, re-ingests every 10 min
go run ./cmd/query "who owns the billing module"
```

See [`PLAN.md`](PLAN.md) for the architecture history and [`docs/`](docs) for the technical reference.
`internal/api/assets/demodocs` holds generic sample docs used by the demo.
