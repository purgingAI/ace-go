package api

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"ace/internal/okf"
	"ace/internal/store"
)

// Open Knowledge Format: upload documents, distil them into a bundle, ask questions of it.
//
// Retrieval here is navigation, not search. There is no embedder and no vector index: a question
// is answered by reading index.md, choosing a section, and following links -- which is what OKF
// is for. The practical consequence is that the index has to be good, because a concept the
// index does not lead to is a concept that cannot be found. BuildIndex guarantees every concept
// is linked from it for exactly that reason.

// requireApproved gates every OKF endpoint on an approved ACE account.
//
// These routes were open when first written, which was wrong: Caddy publishes the whole service
// on a public address with no auth of its own, so an unauthenticated /ace/okf/upload is an
// upload endpoint on the internet, and /ace/okf/concepts hands back the distilled contents of
// whatever compliance documents the company put in. Approval — not merely a valid token — is
// required because a pending account is someone who has asked for access, not been given it.
func (s *Server) requireApproved(w http.ResponseWriter, r *http.Request) (store.Account, bool) {
	a, ok := s._account(r)
	if !ok {
		http.Error(w, "sign in to ACE first", http.StatusUnauthorized)
		return a, false
	}
	if !a.Approved {
		http.Error(w, "your ACE account is still pending approval", http.StatusForbidden)
		return a, false
	}
	return a, true
}

// okfRoot is where bundles and their source documents live. Sibling of the SQLite file so a
// deploy that copies data/ takes the bundles with it.
func (s *Server) okfRoot() string {
	return filepath.Join(s.dataDir(), "okf")
}

func bundleDir(root, name string) (string, error) {
	clean := sanitiseName(name)
	if clean == "" {
		return "", fmt.Errorf("bundle name is required")
	}
	return filepath.Join(root, clean), nil
}

// sanitiseName keeps a bundle name to characters that are safe as a single path segment. A name
// is user input that becomes a directory, so ".." and separators are stripped rather than
// escaped -- there is no legitimate bundle called "../../etc".
func sanitiseName(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == ' ', r == '-', r == '_':
			b.WriteRune('-')
		}
	}
	return strings.Trim(b.String(), "-")
}

// chunkChars is how much source text goes into one distillation call.
//
// Dropped from 24k after a 26-page PDF failed on "Reached max turns": the output is a JSON array
// of whole concepts, so output size tracks input size, and a 24k chunk produced ~20KB of JSON —
// close enough to the ceiling that a denser document tipped over it. Smaller chunks cost more
// calls but each one comfortably finishes, and nothing downstream sees a chunk boundary because
// the concepts are merged afterwards.
const chunkChars = 12000

// ---- build progress ---------------------------------------------------------

type okfBuild struct {
	Bundle    string          `json:"bundle"`
	State     string          `json:"state"` // running | done | error
	Step      string          `json:"step"`
	Docs      int             `json:"docs"`
	DocsDone  int             `json:"docs_done"`
	Chunks    int             `json:"chunks"`
	ChunksDone int            `json:"chunks_done"`
	Concepts  int             `json:"concepts"`
	Rejected  []okf.Rejection `json:"rejected"`
	Flattened int             `json:"flattened_links"`
	Issues    []okf.Issue     `json:"issues"`
	Error     string          `json:"error,omitempty"`
	Started   time.Time       `json:"started"`
	Finished  *time.Time      `json:"finished,omitempty"`
}

var (
	okfMu     sync.Mutex
	okfBuilds = map[string]*okfBuild{}
)

func setBuild(name string, fn func(*okfBuild)) {
	okfMu.Lock()
	defer okfMu.Unlock()
	b := okfBuilds[name]
	if b == nil {
		b = &okfBuild{Bundle: name, Started: time.Now()}
		okfBuilds[name] = b
	}
	fn(b)
}

func getBuild(name string) *okfBuild {
	okfMu.Lock()
	defer okfMu.Unlock()
	if b := okfBuilds[name]; b != nil {
		c := *b
		return &c
	}
	return nil
}

// ---- upload -----------------------------------------------------------------

// okfUpload accepts one or more documents into a bundle's sources/ directory.
//
// The extracted text is written next to the original as .txt. Keeping both is what makes the
// grounding check auditable later: the quote on every concept is checked against this text, and
// a reviewer who doubts a concept can open the source it came from.
func (s *Server) okfUpload(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireApproved(w, r); !ok {
		return
	}

	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		http.Error(w, "could not read upload: "+err.Error(), http.StatusBadRequest)
		return
	}
	dir, err := bundleDir(s.okfRoot(), r.FormValue("bundle"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	src := filepath.Join(dir, "sources")
	if err := os.MkdirAll(src, 0o755); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	type result struct {
		Name  string `json:"name"`
		Kind  string `json:"kind,omitempty"`
		Chars int    `json:"chars,omitempty"`
		Pages int    `json:"pages,omitempty"`
		Error string `json:"error,omitempty"`
	}
	var out []result
	for _, fh := range r.MultipartForm.File["files"] {
		f, err := fh.Open()
		if err != nil {
			out = append(out, result{Name: fh.Filename, Error: err.Error()})
			continue
		}
		raw, err := io.ReadAll(f)
		f.Close()
		if err != nil {
			out = append(out, result{Name: fh.Filename, Error: err.Error()})
			continue
		}
		doc, err := okf.Extract(fh.Filename, raw)
		if err != nil {
			// Report and keep going: one unreadable file in a batch of ten should not
			// cost the other nine.
			out = append(out, result{Name: fh.Filename, Error: err.Error()})
			continue
		}
		base := filepath.Base(fh.Filename)
		os.WriteFile(filepath.Join(src, base), raw, 0o644)
		os.WriteFile(filepath.Join(src, base+".txt"), []byte(doc.Text), 0o644)
		out = append(out, result{Name: base, Kind: doc.Kind, Chars: len(doc.Text), Pages: doc.Pages})
	}
	writeJSON(w, map[string]any{"bundle": filepath.Base(dir), "files": out})
}

// askModel is the one place distillation and answering reach a model.
//
// The hosted API is tried first and the local Claude CLI is the fallback, because the API key
// on this account keeps running out of credit and a 400 for billing looks exactly like a broken
// feature from the UI. The CLI is slower and single-threaded, but it is the difference between
// the console working and not.
func askModel(system, user string, maxTokens, turns int, timeout time.Duration) (string, string, error) {
	if key := anthropicKey(); key != "" {
		out, err := claudeText(key, system, user, maxTokens)
		if err == nil {
			return out, "api", nil
		}
		if !strings.Contains(err.Error(), "credit balance") && !strings.Contains(err.Error(), "anthropic 4") {
			return "", "", err
		}
		// fall through to the CLI for billing/authorisation failures only; a genuine
		// server error should surface rather than be retried on a slower path.
	}
	out, err := claudeLocalTurns(system, user, turns, timeout)
	if err != nil {
		return "", "", err
	}
	return out, "cli", nil
}

// modelAvailable reports whether either path can serve a call.
func modelAvailable() bool {
	if anthropicKey() != "" {
		return true
	}
	_, err := claudeBin()
	return err == nil
}

// ---- build ------------------------------------------------------------------

func (s *Server) okfBuild(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireApproved(w, r); !ok {
		return
	}

	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	name := sanitiseName(r.FormValue("bundle"))
	dir, err := bundleDir(s.okfRoot(), name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !modelAvailable() {
		http.Error(w, "no model available: set ANTHROPIC_API_KEY or install the claude CLI",
			http.StatusServiceUnavailable)
		return
	}
	if b := getBuild(name); b != nil && b.State == "running" {
		writeJSON(w, b)
		return
	}
	okfMu.Lock()
	okfBuilds[name] = &okfBuild{Bundle: name, State: "running", Step: "reading sources", Started: time.Now()}
	okfMu.Unlock()

	// Distillation is minutes of model calls for a 40-page document. Run it in the background
	// and let the UI poll: a synchronous request here would sit past every sane proxy timeout
	// and the user would be told the server was broken when it was working.
	go s.runOKFBuild(name, dir, r.FormValue("title"))
	writeJSON(w, getBuild(name))
}

func (s *Server) runOKFBuild(name, dir, title string) {
	fail := func(err error) {
		now := time.Now()
		setBuild(name, func(b *okfBuild) {
			b.State, b.Error, b.Finished = "error", err.Error(), &now
		})
	}
	srcDir := filepath.Join(dir, "sources")
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		fail(fmt.Errorf("no sources uploaded yet"))
		return
	}
	var docs []*okf.Doc
	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(e.Name(), ".txt") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(srcDir, e.Name()))
		if err != nil {
			continue
		}
		d, err := okf.Extract(e.Name(), raw)
		if err != nil {
			continue
		}
		docs = append(docs, d)
	}
	if len(docs) == 0 {
		fail(fmt.Errorf("no readable documents in %s", srcDir))
		return
	}

	total := 0
	for _, d := range docs {
		total += len(okf.Chunk(d.Text, chunkChars))
	}
	setBuild(name, func(b *okfBuild) { b.Docs, b.Chunks = len(docs), total })

	bundle := okf.New(dir)
	var allRejected []okf.Rejection
	var sources []string

	for _, d := range docs {
		sources = append(sources, d.Name)
		chunks := okf.Chunk(d.Text, chunkChars)
		for i, chunk := range chunks {
			setBuild(name, func(b *okfBuild) {
				b.Step = fmt.Sprintf("distilling %s (part %d/%d)", d.Name, i+1, len(chunks))
			})
			reply, via, err := askModel(okf.DistillPrompt,
				okf.UserPrompt(d.Name, i, len(chunks), chunk, bundle.Paths()), 8000, 6, 10*time.Minute)
			_ = via
			if err != nil {
				fail(fmt.Errorf("model call failed on %s part %d: %w", d.Name, i+1, err))
				return
			}
			drafts, err := okf.ParseDrafts(reply)
			if err != nil {
				// A malformed reply for one chunk is survivable; record it and continue
				// rather than throwing away every concept from the rest of the document.
				allRejected = append(allRejected, okf.Rejection{
					Path: d.Name, Title: fmt.Sprintf("part %d", i+1), Reason: err.Error()})
				setBuild(name, func(b *okfBuild) { b.ChunksDone++ })
				continue
			}
			// Grounded against this chunk, not the whole document: a quote the model took
			// from somewhere else entirely is exactly what we are trying to catch.
			ok, rej := okf.Verify(drafts, chunk)
			okf.Merge(bundle, ok, d)
			allRejected = append(allRejected, rej...)
			setBuild(name, func(b *okfBuild) {
				b.ChunksDone++
				b.Concepts = len(bundle.Concepts)
				b.Rejected = allRejected
			})
		}
		setBuild(name, func(b *okfBuild) { b.DocsDone++ })
	}

	setBuild(name, func(b *okfBuild) { b.Step = "resolving links and writing the index" })
	flattened := okf.PruneLinks(bundle)
	if title == "" {
		title = strings.ToUpper(name[:1]) + name[1:]
	}
	okf.BuildIndex(bundle, title, sources)
	if err := bundle.Write(); err != nil {
		fail(err)
		return
	}
	issues := bundle.Validate()
	now := time.Now()
	setBuild(name, func(b *okfBuild) {
		b.State, b.Step, b.Finished = "done", "ready", &now
		b.Concepts, b.Flattened, b.Issues = len(bundle.Concepts), flattened, issues
	})
}

func (s *Server) okfStatus(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireApproved(w, r); !ok {
		return
	}

	b := getBuild(sanitiseName(r.URL.Query().Get("bundle")))
	if b == nil {
		writeJSON(w, map[string]any{"state": "idle"})
		return
	}
	writeJSON(w, b)
}

// ---- read -------------------------------------------------------------------

func (s *Server) okfBundles(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireApproved(w, r); !ok {
		return
	}

	entries, _ := os.ReadDir(s.okfRoot())
	type row struct {
		Name     string `json:"name"`
		Concepts int    `json:"concepts"`
		Sources  int    `json:"sources"`
		Built    string `json:"built,omitempty"`
	}
	out := []row{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(s.okfRoot(), e.Name())
		b, err := okf.Load(dir)
		n := 0
		if err == nil {
			n = len(b.Concepts)
		}
		srcs, _ := os.ReadDir(filepath.Join(dir, "sources"))
		files := 0
		for _, sf := range srcs {
			if !strings.HasSuffix(sf.Name(), ".txt") {
				files++
			}
		}
		built := ""
		if fi, err := os.Stat(filepath.Join(dir, "index.md")); err == nil {
			built = fi.ModTime().Format(time.RFC3339)
		}
		out = append(out, row{e.Name(), n, files, built})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	writeJSON(w, map[string]any{"bundles": out})
}

func (s *Server) okfConcepts(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireApproved(w, r); !ok {
		return
	}

	dir, err := bundleDir(s.okfRoot(), r.URL.Query().Get("bundle"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	b, err := okf.Load(dir)
	if err != nil {
		http.Error(w, "bundle not built yet", http.StatusNotFound)
		return
	}
	if p := r.URL.Query().Get("path"); p != "" {
		c, ok := b.Get(p)
		if !ok {
			http.Error(w, "no such concept", http.StatusNotFound)
			return
		}
		writeJSON(w, map[string]any{"concept": c, "markdown": string(c.Marshal()),
			"inbound": b.Inbound(c.Path)})
		return
	}
	list := make([]*okf.Concept, 0, len(b.Concepts))
	for _, p := range b.Paths() {
		list = append(list, b.Concepts[p])
	}
	writeJSON(w, map[string]any{"bundle": filepath.Base(dir), "concepts": list,
		"issues": b.Validate()})
}

// ---- ask --------------------------------------------------------------------

const okfScopeSystem = `You are given the index of an Open Knowledge Format bundle and a question.
Choose which concepts to open to answer it.

Reply with ONLY concept paths, one per line, at most 8, most relevant first.
No prose, no numbering, no markdown. If nothing in the index is relevant, reply NONE.`

const okfAnswerSystem = `Answer the question using ONLY the concepts given.

Every concept carries a "source" and often a "page" in its frontmatter. Cite them: write the
claim, then the source in brackets, e.g. (pci-dss.pdf p.12).

If the concepts do not contain the answer, say so plainly and name what is missing. Do not
reason from general knowledge — the point of this bundle is that the answer is traceable to a
document the company uploaded.`

// okfAsk answers by navigating the bundle: read the index, pick concepts, follow their links,
// answer from what was opened.
//
// The link-following step is what makes this more than a two-step lookup. A question about a
// compliance control reaches the technical concept that implements it because the distiller put
// a link between them, not because the two share vocabulary -- which is exactly the case where
// embedding similarity does worst.
func (s *Server) okfAsk(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireApproved(w, r); !ok {
		return
	}

	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	q := strings.TrimSpace(r.FormValue("q"))
	dir, err := bundleDir(s.okfRoot(), r.FormValue("bundle"))
	if err != nil || q == "" {
		http.Error(w, "bundle and q are required", http.StatusBadRequest)
		return
	}
	b, err := okf.Load(dir)
	if err != nil {
		http.Error(w, "bundle not built yet", http.StatusNotFound)
		return
	}
	idx, ok := b.Get("index.md")
	if !ok {
		http.Error(w, "bundle has no index.md to navigate from", http.StatusConflict)
		return
	}
	if !modelAvailable() {
		http.Error(w, "no model available: set ANTHROPIC_API_KEY or install the claude CLI",
			http.StatusServiceUnavailable)
		return
	}

	// 1. scope: which concepts does the index suggest?
	scope, _, err := askModel(okfScopeSystem,
		fmt.Sprintf("QUESTION: %s\n\n--- INDEX ---\n%s", q, idx.Body), 400, 2, 4*time.Minute)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	var opened []string
	seen := map[string]bool{}
	add := func(p string) {
		p = okf.NormalisePath(p)
		if p == "" || seen[p] {
			return
		}
		if _, ok := b.Get(p); !ok {
			return
		}
		seen[p] = true
		opened = append(opened, p)
	}
	for _, line := range strings.Split(scope, "\n") {
		line = strings.TrimSpace(strings.Trim(strings.TrimSpace(line), "-*`"))
		if line == "" || strings.EqualFold(line, "NONE") {
			continue
		}
		add(line)
	}
	// 2. follow one hop of links out of everything the index pointed at
	for _, p := range append([]string(nil), opened...) {
		for _, l := range b.Concepts[p].Links {
			add(l)
		}
	}
	if len(opened) == 0 {
		writeJSON(w, map[string]any{"question": q, "opened": []string{},
			"answer": "Nothing in this bundle's index looked relevant to that question."})
		return
	}

	// 3. answer from the opened concepts only
	var ctx strings.Builder
	for _, p := range opened {
		fmt.Fprintf(&ctx, "\n--- %s ---\n%s\n", p, b.Concepts[p].Marshal())
	}
	answer, via, err := askModel(okfAnswerSystem,
		fmt.Sprintf("QUESTION: %s\n\n--- CONCEPTS ---%s", q, ctx.String()), 1500, 4, 5*time.Minute)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]any{"question": q, "bundle": filepath.Base(dir),
		"opened": opened, "answer": strings.TrimSpace(answer), "via": via})
}
