# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

ACE 2.0 rewritten in Go: a knowledge-graph + vector store over a company's git history,
served as GraphRAG over HTTP, plus an "agent mesh" where each onboarded person gets an
agent trained on their own commits. It replaces a Python service (`/ace2` on EC2); see
`PLAN.md` for the phase status and the ArcadeDB/seccomp history — read it before making
architectural decisions.

Go is **not on PATH**. Use `~/sdk/go/bin/go` (go1.27.1). Module name is `ace`, so imports
are `ace/internal/...`. No vendored deps beyond `modernc.org/sqlite` (pure Go, no cgo — a
hard requirement: the binary must be a single static file scp'd to a JVM-less EC2).

## Commands

```bash
~/sdk/go/bin/go build ./...                      # build all
~/sdk/go/bin/go vet ./...                        # vet
~/sdk/go/bin/go build -o ace ./cmd/ace           # the shippable static binary (~17MB)

# run the service (embedded SQLite backend, default)
~/sdk/go/bin/go run ./cmd/ace                    # :8091, poller every 10m
~/sdk/go/bin/go run ./cmd/ace -poll 0 -agent-refresh 0   # no background work (dev)
~/sdk/go/bin/go run ./cmd/ace -backend arcade -arcade-url http://host:2480

# one-shot ingest teamlens.db -> ace store
~/sdk/go/bin/go run ./cmd/migrate
~/sdk/go/bin/go run ./cmd/migrate -backend arcade

# retrieval smoke test (the closest thing to a test suite here)
~/sdk/go/bin/go run ./cmd/query "who owns the billing module"
~/sdk/go/bin/go run ./cmd/query -person "Sagar Uniyal" -k 8 "payment retries"
```

There are no `_test.go` files and no Makefile. Verification is done by running `cmd/query`
against `data/ace.db` and by curling `/ace/*` endpoints against a locally running `cmd/ace`.

`scripts/run-arcadedb.sh` starts a local ArcadeDB (needs Java 21+). It **does not work
inside the Claude Code sandbox** — Chromium seccomp kills ArcadeDB's async HTTP server
(exit 144). Only the `embedded` backend is testable from here.

`scripts/sync-teamlens.sh` is the upstream cron job: re-mines git into `teamlens.db` and
scp's it to the EC2. The EC2 IP in it is dynamic (`ACE_EC2` env overrides).

## Architecture

**Data flows in one direction:** git repos → TeamLens (`~/team-lens`, a separate Python
project) → `teamlens.db` → `internal/ingest` → ACE's store → `internal/api` → UI/JSON.
ACE never reads git itself; `teamlens.db` is a read-only input (opened with
`query_only(1)`).

### store.Store is the seam
`internal/store/interface.go` defines the entire backend-agnostic surface (graph writes,
graph reads, vector search, chat, accounts). Two implementations:

- `internal/store` (`Embedded`) — one SQLite file. Graph = `person`/`project`/`module`
  vertex tables + a generic `edge(src_kind, src, rel, dst_kind, dst)` table. Corpus =
  `doc` + `vec` (float32 BLOBs). Default; runs anywhere.
- `internal/arcade` (`Arcade`) — ArcadeDB over HTTP/SQL with **native** VERTEX/EDGE types
  (`Person`/`Project`/`Module`, `Owns`/`Contributes`) and real traversal
  (`expand(out('Owns'))`). Corpus/techs/meta/chat stay document types. ArcadeDB 26.9.1 has
  no SQL-level HNSW, so vectors are a float-list property ranked Go-side — same cosine
  code path as embedded.

`internal/backend` is the only place that knows both exist; `cmd/ace` and `cmd/migrate`
share it. **Any new capability must be added to the `Store` interface and implemented in
both backends**, or the arcade path silently diverges. Note `SetAccountField(email, field,
val)` exists specifically to avoid growing the interface per-field.

### GraphRAG = graph filter + vector rank
`Search(query, people, k)` scores every doc with `embed.Hybrid` = cosine + 0.6×lexical
overlap, after filtering candidates by the graph (the `people` set). The person filter is
**strict**: when set, only that person's own docs are eligible — org-wide docs with an
empty `person` are excluded too, so an agent can never answer from someone else's work.
Preserve that invariant when touching retrieval.

`internal/embed` is a deterministic, offline hashed-bag embedder (Dim=256, L2-normalized,
stopword-filtered). No API key, no network. The `Embedder` interface exists so a real model
can be swapped in without touching callers.

### Doc corpus keys
Everything searchable is a `doc` row with a namespaced id and a `kind`, written via
`PutDoc` (which embeds on write). Reusing an id is how idempotent re-ingest works:
`module:<repo>:<name>` (module), `update:<id>` (code-focus), `note:<slug>` (note),
`agentmem:<email>:<n>` / `agentareas:<email>` / `agentpersona:<email>` (agent-mem), and
`chat:<msgID>` (message — every chat message is embedded into the corpus, which is what
makes `/ace/chat/context` work).

### internal/api
`server.go` registers all routes in `routes()` (plus `chat.go`'s `chatRoutes()`), on a
plain `http.ServeMux`. Everything speaks JSON via `writeJSON`. Files split by concern:
`answer.go` (Claude synthesis for `/ace/ask`, with an extractive offline fallback),
`auth.go` (token auth via `X-Ace-Token`, onboarding, admin approval gate),
`train.go` (the staged per-agent training pipeline + background refresh),
`chat.go` (agent DMs and auto-reply), `availability.go`, `signals.go` (proactive alerts
derived from the graph), `moderation.go` (bypass-resistant profanity gate on chat),
`tts.go` (ElevenLabs proxy), `systems.go`, `ampwire.go`, `ui.go`.

The UI is a single `//go:embed`'d `internal/api/assets/ace.html` (~85KB) served at `/` and
`/ace2` — editing it requires a rebuild, not just a reload.

### Two identity systems — don't conflate them
- **Person** = a git committer mined from history (bots dropped by `botRe`, aliases folded
  by `aliasMerge` in `internal/ingest`).
- **Account** = an onboarded ACE user with a token, role, department and approval state.
  The **first account ever created is auto-approved as admin**; everyone else is pending.
  Only tech/engineering departments (`techDept`) get an agent. `Account.GitName` links an
  account to its Person and scopes that agent's knowledge — `gitNameOf()` falls back to
  the display name, and `resolveGitName()` links by exact email then exact name only (no
  fuzzy matching, deliberately).

### Background loops
`cmd/ace` runs two: the ingest poller (`-poll`, default 10m, calls `ingest.Run` which is
fully idempotent) and `StartAgentRefresh` (`-agent-refresh`, default 30m, re-indexes every
approved tech agent's memory). Both depend on the upstream `teamlens.db` being refreshed
by `scripts/sync-teamlens.sh`.

### AMP/1
`internal/amp` is a faithful Go port of the AMP/1 agent message protocol from `~/amp`
(HMAC-SHA256 over sorted-compact-JSON of a fixed field list; `token`+`sig` unsigned). ACE
is its own trust anchor — it mints and persists a fresh hub secret in `meta`, and does not
reuse AMP's database. Changing the signed-field order or canonicalization breaks wire
compatibility with the Python implementation.

## Conventions

- Package-level doc comments carry the design rationale and are the fastest way in — read
  the top of a file before editing it.
- Ingest and store writes are upserts everywhere; keep them idempotent so the poller can
  re-run safely.
- Claude synthesis (`answer.go`, `train.go`) and TTS are optional: the key is read from
  `ANTHROPIC_API_KEY` then `~/creator-os/.env`, and every path has an offline fallback.
  Never make a feature hard-fail on a missing key.
- Claude calls currently pin `claude-sonnet-4-6` in `answer.go`.
