package okf

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Distillation: a source document becomes a set of OKF concepts.
//
// This is the step OKF itself does not describe. The format assumes a human wrote each concept
// by hand; here a model writes them from a PDF nobody has read. That difference is the whole
// risk of the approach, because a bundle has no retrieval fallback -- if a concept is wrong or
// invented, an agent traversing the bundle has no way to notice, and there is no chunk of source
// text sitting behind it to check against.
//
// Three things follow from that, and they shape everything below:
//
//   - Every concept carries its source document and the page it came from, as frontmatter.
//     An answer built from concepts can then be traced back to a page of the original, which is
//     the only thing that makes a compliance answer defensible.
//   - The model is asked to quote, not to summarise freely. A concept body that reuses the
//     document's own wording is checkable; a paraphrase is an assertion.
//   - Nothing is trusted on the way out. Every concept the model proposes is checked against
//     the source text before it enters the bundle (see Verify), and links to concepts that were
//     never created are dropped rather than left dangling.

// Draft is one concept as proposed by the model, before checking.
type Draft struct {
	Path        string   `json:"path"`
	Type        string   `json:"type"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Tags        []string `json:"tags"`
	Body        string   `json:"body"`
	Page        int      `json:"page"`
	Quote       string   `json:"quote"` // a short span copied from the source, used to verify
}

// DistillPrompt is the system prompt. It is deliberately strict about paths, because the path
// is the concept's identity in OKF and a model left to its own devices will produce
// "Compliance/PCI DSS 3.4.md" one call and "controls/pci_dss_3_4.md" the next, which silently
// creates two concepts for one idea.
const DistillPrompt = `You convert a source document into Open Knowledge Format (OKF) concepts.

OKF: a bundle is a directory of Markdown files, one CONCEPT per file. The file path is the
concept's identity. Concepts reference each other with ordinary Markdown links.

Return ONLY a JSON array. Each element:
  path        lowercase, kebab-case, "<folder>/<name>.md". Folder groups by kind:
              controls/ systems/ apis/ policies/ processes/ data/ terms/ roles/
  type        short noun phrase for what it is: "control", "API endpoint", "policy",
              "service", "data field", "process", "term", "role"
  title       human-readable name
  description one sentence, what it is
  tags        2-5 lowercase tags
  body        Markdown. Explain the concept USING THE DOCUMENT'S OWN WORDING wherever possible.
              Link to other concepts you are also creating, by relative path from this file's
              folder, e.g. from controls/x.md to systems/y.md write [Vault](../systems/vault.md).
              Do NOT link to a concept you are not creating in this same response.
  page        the page number this came from, or 0 if the document has no page markers
  quote       8-20 words copied EXACTLY from the source document that this concept rests on

Rules:
- One idea per concept. A concept a reader would look up by name.
- Do NOT invent. If the document does not say it, it does not go in.
- Do NOT create a concept for document furniture: title pages, tables of contents,
  page headers and footers, revision history, "this page intentionally blank".
- Prefer 5-25 concepts per chunk. Fewer, well-formed concepts beat many thin ones.
- quote must be copied character-for-character from the text you were given.`

// UserPrompt frames one chunk for the model.
//
// existing is the paths already created for this document. Each chunk is a separate call with no
// memory of the last, so without this the same API gets a concept per chunk under whatever
// spelling the model reached for that time — a 26-page spec produced both apis/get-balance.md and
// apis/getbalance.md. Showing what exists lets it reuse the path instead of coining a new one.
func UserPrompt(docName string, chunkIndex, chunkCount int, text string, existing []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Source document: %s\n", docName)
	if chunkCount > 1 {
		fmt.Fprintf(&b, "Part %d of %d.\n", chunkIndex+1, chunkCount)
	}
	if len(existing) > 0 {
		sorted := append([]string(nil), existing...)
		sort.Strings(sorted)
		b.WriteString("\nConcepts already created for this document. If this part describes one of\n" +
			"these, REUSE its exact path (return it again only if you can add something the\n" +
			"existing one lacks). Never create a second path for the same thing:\n")
		for _, p := range sorted {
			fmt.Fprintf(&b, "  %s\n", p)
		}
	}
	b.WriteString("\n--- BEGIN DOCUMENT ---\n")
	b.WriteString(text)
	b.WriteString("\n--- END DOCUMENT ---\n")
	return b.String()
}

// jsonArray pulls the JSON array out of a model reply that may be wrapped in prose or a fenced
// block. Asking for "only JSON" is a request, not a guarantee.
var fence3 = regexp.MustCompile("(?s)```(?:json)?\\s*(.*?)```")

func ParseDrafts(reply string) ([]Draft, error) {
	s := strings.TrimSpace(reply)
	if m := fence3.FindStringSubmatch(s); m != nil {
		s = strings.TrimSpace(m[1])
	}
	if i := strings.IndexByte(s, '['); i > 0 {
		s = s[i:]
	}
	if j := strings.LastIndexByte(s, ']'); j >= 0 && j < len(s)-1 {
		s = s[:j+1]
	}
	var drafts []Draft
	if err := json.Unmarshal([]byte(s), &drafts); err != nil {
		return nil, fmt.Errorf("model reply was not a JSON array of concepts: %w", err)
	}
	return drafts, nil
}

// Rejection records a draft that did not make it into the bundle, and why. Kept and surfaced
// rather than silently dropped: the count of rejected concepts is the most useful single signal
// of whether a document distilled well, and a bundle that quietly lost half its concepts looks
// exactly like one that was thin to begin with.
type Rejection struct {
	Path   string `json:"path"`
	Title  string `json:"title"`
	Reason string `json:"reason"`
}

// Verify checks drafts against the source text and returns the ones that hold up.
//
// The test is the quote: every concept must rest on a span the model copied from the document,
// and that span must actually appear there. This does not prove the body is faithful -- nothing
// cheap does -- but it does catch the failure that matters most, a concept about something the
// document never mentioned, and it costs one string search.
//
// Whitespace is normalised before comparing because the extractors rebuild lines from glyph
// positions and page breaks, so a quote spanning a line break will not match byte-for-byte even
// when the model copied it perfectly.
func Verify(drafts []Draft, sourceText string) (ok []Draft, rejected []Rejection) {
	hay := normaliseForMatch(sourceText)
	seen := map[string]bool{}
	for _, d := range drafts {
		p := NormalisePath(d.Path)
		switch {
		case p == "":
			rejected = append(rejected, Rejection{d.Path, d.Title, "empty path"})
			continue
		case strings.TrimSpace(d.Type) == "":
			rejected = append(rejected, Rejection{p, d.Title, "no type (the one field OKF requires)"})
			continue
		case strings.TrimSpace(d.Body) == "":
			rejected = append(rejected, Rejection{p, d.Title, "empty body"})
			continue
		case seen[p]:
			rejected = append(rejected, Rejection{p, d.Title, "duplicate path in the same response"})
			continue
		}
		q := normaliseForMatch(d.Quote)
		if len(q) < 12 {
			rejected = append(rejected, Rejection{p, d.Title, "quote too short to verify against the source"})
			continue
		}
		if !strings.Contains(hay, q) {
			rejected = append(rejected, Rejection{p, d.Title,
				"quote does not appear in the source document — concept not grounded"})
			continue
		}
		seen[p] = true
		d.Path = p
		ok = append(ok, d)
	}
	return ok, rejected
}

var spaces = regexp.MustCompile(`\s+`)

func normaliseForMatch(s string) string {
	s = strings.ToLower(s)
	s = strings.NewReplacer("‘", "'", "’", "'", "“", `"`, "”", `"`,
		"–", "-", "—", "-").Replace(s)
	return strings.TrimSpace(spaces.ReplaceAllString(s, " "))
}

// canonKey is the identity two paths share when they differ only in punctuation or case:
// "apis/do-bkash-transfer.md" and "apis/doBkashTransfer.md" both reduce to "apis/dobkashtransfer".
// Used only to detect a duplicate concept; the path itself is never rewritten, because the path
// is the concept's identity and silently renaming it would break links the model already wrote.
func canonKey(p string) string {
	p = strings.ToLower(strings.TrimSuffix(NormalisePath(p), ".md"))
	var b strings.Builder
	for _, r := range p {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '/' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// CanonIndex maps every concept in the bundle to its canonical key.
func CanonIndex(b *Bundle) map[string]string {
	out := map[string]string{}
	for _, p := range b.Paths() {
		out[canonKey(p)] = p
	}
	return out
}

// Merge folds verified drafts into a bundle, attaching provenance and pruning links that point
// at concepts nobody created.
//
// Link pruning is why this runs after every chunk is distilled rather than during. A concept in
// part 1 may legitimately link to one created in part 3, so a link can only be judged dangling
// once the whole document has been through. Rather than delete the reference -- which loses the
// fact that the document connected the two ideas -- the link is flattened to plain text, so the
// prose still reads and traversal is not stranded.
func Merge(b *Bundle, drafts []Draft, doc *Doc) {
	canon := CanonIndex(b)
	for _, d := range drafts {
		c := &Concept{
			Path:        d.Path,
			Type:        d.Type,
			Title:       d.Title,
			Description: d.Description,
			Tags:        d.Tags,
			Body:        strings.TrimSpace(d.Body),
			Extra:       map[string]string{"source": doc.Name},
		}
		if d.Page > 0 {
			c.Extra["page"] = fmt.Sprint(d.Page)
		}
		if q := strings.TrimSpace(d.Quote); q != "" {
			c.Extra["quote"] = q
		}
		// A concept seen twice across chunks: keep the longer body rather than the later one.
		// Later chunks often mention a concept in passing that an earlier chunk defined fully.
		// The match is on the canonical key, not the literal path, so a second spelling of the
		// same concept updates the first rather than sitting beside it as a near-duplicate.
		if existing, ok := canon[canonKey(c.Path)]; ok {
			prev := b.Concepts[existing]
			if len(prev.Body) >= len(c.Body) {
				continue
			}
			c.Path = existing // keep the path already linked to
		}
		b.Add(c)
		canon[canonKey(c.Path)] = c.Path
	}
}

// PruneLinks flattens links to concepts that do not exist, and reports how many it flattened.
func PruneLinks(b *Bundle) int {
	n := 0
	for _, p := range b.Paths() {
		c := b.Concepts[p]
		body := mdLink.ReplaceAllStringFunc(c.Body, func(m string) string {
			sub := mdLink.FindStringSubmatch(m)
			target := strings.TrimSpace(sub[1])
			if target == "" || strings.HasPrefix(target, "#") || hasScheme(target) {
				return m
			}
			resolved := ExtractLinks(m, c.Path)
			if len(resolved) == 0 {
				return m
			}
			if _, ok := b.Get(resolved[0]); ok {
				return m
			}
			n++
			text := m[1:strings.Index(m, "]")] // the [text] part
			return text
		})
		c.Body = body
		c.Links = ExtractLinks(body, c.Path)
	}
	return n
}

// BuildIndex writes the bundle's index.md: the entry point an agent reads first.
//
// OKF calls this progressive disclosure -- the index is not a file listing, it is the map that
// lets a reader decide where to go without loading everything. Grouping by type and showing each
// concept's one-line description is what makes that decision possible from the index alone.
//
// It also guarantees every concept has at least one inbound link, which is what keeps the orphan
// check meaningful: after this, an unreachable concept is a real bug rather than a consequence of
// nobody having written a link to it yet.
func BuildIndex(b *Bundle, title string, sources []string) {
	byType := map[string][]*Concept{}
	for _, p := range b.Paths() {
		if p == "index.md" || p == "log.md" {
			continue
		}
		c := b.Concepts[p]
		t := strings.TrimSpace(c.Type)
		if t == "" {
			t = "other"
		}
		byType[t] = append(byType[t], c)
	}
	types := make([]string, 0, len(byType))
	listed := 0
	for t := range byType {
		types = append(types, t)
		listed += len(byType[t])
	}
	sort.Strings(types)

	var body strings.Builder
	fmt.Fprintf(&body, "# %s\n\n", title)
	if len(sources) > 0 {
		sort.Strings(sources)
		body.WriteString("Distilled from:\n\n")
		for _, s := range sources {
			fmt.Fprintf(&body, "- %s\n", s)
		}
		body.WriteString("\n")
	}
	// Count what is actually listed. len(b.Concepts)-1 was wrong in both directions: index.md
	// is not in the map yet on a first build, and log.md is excluded from the listing too.
	fmt.Fprintf(&body, "%d concepts. Start here, pick a section, follow the links.\n\n", listed)
	for _, t := range types {
		fmt.Fprintf(&body, "## %s\n\n", t)
		cs := byType[t]
		sort.Slice(cs, func(i, j int) bool { return cs[i].Title < cs[j].Title })
		for _, c := range cs {
			name := c.Title
			if name == "" {
				name = c.Path
			}
			fmt.Fprintf(&body, "- [%s](%s)", name, c.Path)
			if c.Description != "" {
				fmt.Fprintf(&body, " — %s", c.Description)
			}
			body.WriteString("\n")
		}
		body.WriteString("\n")
	}
	b.Add(&Concept{
		Path: "index.md", Type: "index", Title: title,
		Description: "Entry point for this knowledge bundle.",
		Body:        strings.TrimSpace(body.String()),
	})
}
