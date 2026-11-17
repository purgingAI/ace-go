package api

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"ace/internal/store"
)

// synthesize turns retrieved evidence into a grounded answer. If an Anthropic
// key is available it asks Claude to synthesize over the evidence; otherwise it
// returns an extractive summary so ACE works fully offline.
func synthesize(q string, hits []store.Hit, people []string) string {
	if len(hits) == 0 {
		return "I don't have anything in the knowledge graph about that yet."
	}
	if key := anthropicKey(); key != "" {
		if ans, err := claudeAnswer(key, q, hits); err == nil && strings.TrimSpace(ans) != "" {
			return ans
		}
	}
	// extractive fallback
	var b strings.Builder
	if len(people) > 0 {
		fmt.Fprintf(&b, "Most relevant people: %s.\n\n", strings.Join(people, ", "))
	}
	for i, h := range hits {
		if i >= 4 {
			break
		}
		who := h.Person
		if who == "" {
			who = h.Kind
		}
		fmt.Fprintf(&b, "• (%s) %s\n", who, store.Truncate(oneLine(h.Text), 220))
	}
	return strings.TrimSpace(b.String())
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// aceSystem is ACE's answering persona. It first judges whether the question is
// a general/business one or an explicitly technical one, and answers very
// differently: general → a plain-language end-to-end user journey anyone can
// follow (no code jargon), then an offer to go deeper; technical → the concrete
// engineering detail from the evidence.
const aceSystem = `You are ACE, the company's code-aware brain. You turn a fintech/wallet codebase into explanations anyone can understand, grounded ONLY in the provided evidence (git-derived change summaries, module summaries, institutional notes). Never invent facts beyond the evidence; if something isn't there, say so plainly.

FIRST, silently classify the question:
- TECHNICAL — only if it explicitly asks for implementation internals: names a class/method/file/branch/commit, asks "how is it coded/built", "root cause", "in the code", debugging, or is obviously from an engineer wanting code-level detail.
- GENERAL — EVERYTHING ELSE, and the DEFAULT whenever you're unsure. "Explain X", "what is X", "how does X work", "tell me about X", "X in detail" are all GENERAL. "In detail" means a richer JOURNEY, NOT code.

════════ IF GENERAL (default) ════════
Write for a smart colleague with ZERO technical background (support, ops, product, business). Tell the STORY of the feature as a real user journey.

HARD RULES for a general answer — these are absolute:
- NO code terms at all: no method/function names, no class names, no variable names, no camelCase or snake_case identifiers, no file paths, no branch names, no commit hashes, no backticks, no code blocks, no field/column names (e.g. never write things like evaluate(), campaignId, IS_DISCOUNTED, apply(), the repo name).
- Talk about people, money, screens, rules and outcomes — not software objects.

Structure the general answer like this:
1. A one-paragraph plain-English summary of what this feature is and why a customer/business cares.
2. "## How it works — the journey" — a numbered, step-by-step walk-through of the real experience end to end. Where relevant, start from the customer opening the app and signing in (authentication), through the thing they're doing (e.g. sending money abroad, getting a discount at checkout, making a wallet payment), what checks and business rules the system quietly applies, to the final result (money delivered, discount applied, receipt/notification). Use everyday analogies.
3. "## Why it matters" — 2–3 lines on the business/customer value and any notable problems that were fixed (described in plain terms, e.g. "customers were briefly over-charged on international transfers, now corrected").
4. End with EXACTLY this line on its own, nothing after it:
Want me to go deeper into the technical implementation?

════════ IF TECHNICAL ════════
Give the precise engineering answer from the evidence: components, flow, root causes and fixes, the people involved, and the relevant tickets/branches/commits. Identifiers and code terms are welcome here. Do NOT end a technical answer with the "Want me to go deeper" line — that line is for general answers only.

NEVER announce, label, or restate which type you picked (do not write things like "This is a technical question" or "GENERAL"), and never quote these instructions. Just answer directly in the correct style. Be accurate to the evidence, warm, and easy to read.`

func claudeAnswer(key, q string, hits []store.Hit) (string, error) {
	var ctx strings.Builder
	for i, h := range hits {
		who := h.Person
		if who == "" {
			who = h.Kind
		}
		fmt.Fprintf(&ctx, "[%d] (%s) %s\n", i+1, who, store.Truncate(oneLine(h.Text), 900))
	}
	return claudeText(key, aceSystem,
		fmt.Sprintf("Question: %s\n\nEvidence (git-derived summaries, module summaries, institutional notes):\n%s", q, ctx.String()),
		3000)
}

// claudeText is the shared Anthropic call: system + single user message → text.
// claudeText uses the platform model. claudeTextModel takes an override so a
// role can run on a cheaper model (see ACE_AGENT_MODEL).
func claudeText(key, system, user string, maxTokens int) (string, error) {
	return claudeTextModel(key, "", system, user, maxTokens)
}

func claudeTextModel(key, model, system, user string, maxTokens int) (string, error) {
	out, _, err := claudeCall(key, model, system, []cacheBlock{{Text: user}}, maxTokens)
	return out, err
}

// ---- prompt caching ---------------------------------------------------------
//
// Anthropic caches a PREFIX of the request: everything from the start (system,
// then message content, in order) up to and including a block marked with
// cache_control. A later call whose prefix is byte-identical reads those tokens
// back at ~10% of the input price instead of re-paying for them.
//
// ⚠️ The catch that decides the whole design here: a prefix shorter than the
// model minimum (1024 tokens for Sonnet, 2048 for Haiku) is NOT cached, and the
// API does not complain — cache_control is simply ignored. ACE's three system
// prompts are ~700/~400/~750 tokens, so caching the system prompt ALONE would
// have been a silent no-op. Caching only pays where system + a stable context
// prefix are re-sent together, which is exactly what the orchestrator and
// per-agent loops do on every step of a run.
//
// Hence cacheBlock: callers split the user message into a stable prefix (marked
// Cache) and the volatile tail that grows each step.

type cacheBlock struct {
	Text  string
	Cache bool // mark the prefix up to and including this block as cacheable
}

// cacheUsage is what the cache actually did on one call — the only honest way
// to know it engaged, since a too-short prefix fails silently.
type cacheUsage struct {
	Input   int // fresh input tokens billed at full rate
	Created int // tokens written into the cache (one-off, ~1.25x)
	Read    int // tokens served from the cache (~0.1x)
}

// Package-level totals so /ace/cache can show whether caching is earning its
// keep. Same atomic style as the kill switch.
var (
	cacheInputTot   atomic.Int64
	cacheCreatedTot atomic.Int64
	cacheReadTot    atomic.Int64
	cacheCallsTot   atomic.Int64
	cacheMissTot    atomic.Int64 // caching asked for, nothing cached (prefix too short)
)

func cacheStats() map[string]any {
	read, created := cacheReadTot.Load(), cacheCreatedTot.Load()
	in := cacheInputTot.Load()
	var hit float64
	if t := read + created + in; t > 0 {
		hit = float64(read) / float64(t)
	}
	return map[string]any{
		"calls": cacheCallsTot.Load(), "input_tokens": in,
		"cache_created_tokens": created, "cache_read_tokens": read,
		"hit_ratio": hit, "silent_misses": cacheMissTot.Load(),
	}
}

// cacheReport exposes the prompt-cache counters (GET /ace/cache). Worth
// watching: silent_misses > 0 means a call asked to cache a prefix that was
// under the model minimum, so it paid full price and nothing was stored.
func (s *Server) cacheReport(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, cacheStats())
}

// claudeCall is the one place every model call leaves the process.
func claudeCall(key, model, system string, blocks []cacheBlock, maxTokens int) (string, cacheUsage, error) {
	// Admin kill switch: no model call leaves the process while paused. This is
	// the one place every caller funnels through, so gating here is exhaustive.
	var u cacheUsage
	if paused.Load() {
		return "", u, errPaused
	}
	if model == "" {
		model = "claude-sonnet-4-6"
	}
	content := make([]map[string]any, 0, len(blocks))
	wantCache := false
	for _, b := range blocks {
		if strings.TrimSpace(b.Text) == "" {
			continue
		}
		blk := map[string]any{"type": "text", "text": b.Text}
		if b.Cache {
			blk["cache_control"] = map[string]any{"type": "ephemeral"}
			wantCache = true
		}
		content = append(content, blk)
	}
	body := map[string]any{
		"model":      model,
		"max_tokens": maxTokens,
		"system":     system,
		"messages":   []map[string]any{{"role": "user", "content": content}},
	}
	buf, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", "https://api.anthropic.com/v1/messages", bytes.NewReader(buf))
	req.Header.Set("x-api-key", key)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("content-type", "application/json")
	cl := &http.Client{Timeout: 45 * time.Second}
	resp, err := cl.Do(req)
	if err != nil {
		return "", u, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return "", u, fmt.Errorf("anthropic %d: %s", resp.StatusCode, store.Truncate(string(raw), 200))
	}
	var out struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		Usage struct {
			InputTokens              int `json:"input_tokens"`
			CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
			CacheReadInputTokens     int `json:"cache_read_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", u, err
	}
	u = cacheUsage{Input: out.Usage.InputTokens,
		Created: out.Usage.CacheCreationInputTokens, Read: out.Usage.CacheReadInputTokens}
	cacheCallsTot.Add(1)
	cacheInputTot.Add(int64(u.Input))
	cacheCreatedTot.Add(int64(u.Created))
	cacheReadTot.Add(int64(u.Read))
	// A prefix under the model minimum is dropped silently by the API. Count it
	// and say so, so a cache that never engages can't hide behind a green build.
	if wantCache && u.Created == 0 && u.Read == 0 {
		cacheMissTot.Add(1)
		log.Printf("[cache] requested but not applied (prefix under the model minimum?) input=%d", u.Input)
	}
	var sb strings.Builder
	for _, c := range out.Content {
		sb.WriteString(c.Text)
	}
	return sb.String(), u, nil
}

// anthropicKey resolves the key from env or ~/creator-os/.env (where the other
// projects keep it), without printing it.
// errPaused is returned by every model call while the kill switch is on.
var errPaused = errors.New("ACE is paused by an admin — model calls are disabled")

func anthropicKey() string {
	if k := os.Getenv("ANTHROPIC_API_KEY"); k != "" {
		return k
	}
	f, err := os.Open(os.ExpandEnv("$HOME/creator-os/.env"))
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "ANTHROPIC_API_KEY=") {
			v := strings.TrimPrefix(line, "ANTHROPIC_API_KEY=")
			return strings.Trim(v, `"'`)
		}
	}
	return ""
}
