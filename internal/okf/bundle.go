// Package okf implements Google Cloud's Open Knowledge Format (v0.1, June 2026).
//
// An OKF bundle is a directory of Markdown files, one concept per file. There is no database,
// no index to rebuild and no SDK: the filesystem is the addressing scheme, the frontmatter is
// the schema, and ordinary Markdown links are the edges. A bundle can be tarred, committed to
// git or mounted, and an agent reads it by opening index.md and following links from there.
//
// That last property is the reason this package writes real files rather than rows. A bundle
// that only existed inside ACE's SQLite store would be a knowledge graph with OKF-shaped
// column names -- it could not be handed to another team's agent, diffed in a merge request,
// or reviewed by the compliance officer who owns the source document. Materialising the
// directory is the format.
package okf

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
)

// Concept is one OKF concept file.
//
// Path is the identity -- "tables/orders.md" names the concept, not any field inside it -- so
// renaming a file is renaming the concept and breaks inbound links by design. It is always
// slash-separated and relative to the bundle root, whatever the host filesystem uses.
type Concept struct {
	Path string `json:"path"`

	// Type is the only frontmatter field OKF v0.1 requires. It is free text by design
	// ("BigQuery Table", "control", "runbook") -- the spec reserves the key, not its values.
	Type        string            `json:"type"`
	Title       string            `json:"title,omitempty"`
	Description string            `json:"description,omitempty"`
	Resource    string            `json:"resource,omitempty"`
	Tags        []string          `json:"tags,omitempty"`
	Extra       map[string]string `json:"extra,omitempty"` // producer-defined keys, preserved verbatim

	Body string `json:"body"`

	// Links are outbound concept paths resolved against this file's directory. Derived from
	// Body on parse; not stored in the file, because the links in the prose are the edges.
	Links []string `json:"links,omitempty"`
}

// Bundle is a directory of concepts, keyed by path.
type Bundle struct {
	Root     string              `json:"root"`
	Concepts map[string]*Concept `json:"concepts"`
}

// New returns an empty bundle rooted at dir.
func New(dir string) *Bundle {
	return &Bundle{Root: dir, Concepts: map[string]*Concept{}}
}

// Add stores a concept, indexing it by its own Path.
func (b *Bundle) Add(c *Concept) {
	if b.Concepts == nil {
		b.Concepts = map[string]*Concept{}
	}
	c.Path = NormalisePath(c.Path)
	c.Links = ExtractLinks(c.Body, c.Path)
	b.Concepts[c.Path] = c
}

// Get returns a concept by path.
func (b *Bundle) Get(p string) (*Concept, bool) {
	c, ok := b.Concepts[NormalisePath(p)]
	return c, ok
}

// Paths returns every concept path, sorted, so output is stable across runs. A bundle that
// reorders itself between builds produces a noisy diff and defeats reviewing it in git.
func (b *Bundle) Paths() []string {
	out := make([]string, 0, len(b.Concepts))
	for p := range b.Concepts {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// NormalisePath puts a concept path in canonical form: slash-separated, relative, .md suffixed.
func NormalisePath(p string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	p = strings.TrimPrefix(path.Clean("/"+p), "/")
	if p != "" && !strings.HasSuffix(p, ".md") {
		p += ".md"
	}
	return p
}

// mdLink matches an inline Markdown link: [text](target). Reference-style links and bare URLs
// are deliberately not edges -- OKF resolves links by path, and a bare URL has no path to
// resolve against the bundle.
var mdLink = regexp.MustCompile(`\[[^\]]*\]\(([^)\s]+)(?:\s+"[^"]*")?\)`)

// ExtractLinks returns the concept paths that body links to, resolved against the directory of
// the file it appears in -- "../tables/orders.md" inside "metrics/wau.md" is "tables/orders.md".
//
// External links (http, mailto, anything with a scheme) and pure anchors are skipped: they are
// perfectly good Markdown but they do not address a concept, and counting them as edges would
// make every dangling-link check cry wolf over a URL that is working fine.
func ExtractLinks(body, from string) []string {
	dir := path.Dir(NormalisePath(from))
	if dir == "." {
		dir = ""
	}
	seen := map[string]bool{}
	var out []string
	for _, m := range mdLink.FindAllStringSubmatch(body, -1) {
		target := strings.TrimSpace(m[1])
		if target == "" || strings.HasPrefix(target, "#") || hasScheme(target) {
			continue
		}
		if i := strings.IndexByte(target, '#'); i >= 0 { // drop a section anchor
			target = target[:i]
		}
		if target == "" {
			continue
		}
		if !strings.HasPrefix(target, "/") {
			target = path.Join(dir, target)
		}
		target = NormalisePath(target)
		if target == "" || seen[target] {
			continue
		}
		seen[target] = true
		out = append(out, target)
	}
	return out
}

func hasScheme(s string) bool {
	i := strings.IndexByte(s, ':')
	if i <= 0 {
		return false
	}
	for _, r := range s[:i] {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '+' || r == '-' || r == '.') {
			return false
		}
	}
	return true
}

// Inbound returns the concepts that link to p. OKF stores only outbound links, so this is
// computed per call; bundles are small enough (hundreds of files) that indexing it would be
// premature, and a stale index is worse than a scan.
func (b *Bundle) Inbound(p string) []string {
	p = NormalisePath(p)
	var out []string
	for _, from := range b.Paths() {
		for _, l := range b.Concepts[from].Links {
			if l == p {
				out = append(out, from)
				break
			}
		}
	}
	return out
}

// Issue is one validation finding.
type Issue struct {
	Path    string `json:"path"`
	Kind    string `json:"kind"` // missing-type | dangling-link | orphan | no-index
	Detail  string `json:"detail"`
	Blocker bool   `json:"blocker"`
}

// Validate checks the bundle against what OKF v0.1 actually mandates, and flags the rest as
// advice. Only a missing `type` and a link to a concept that does not exist are blockers: the
// first violates the spec, the second silently strands a reader mid-traversal, which is the one
// failure an agent cannot recover from because it has no search to fall back on.
//
// Orphans are reported but never block. A concept nothing links to is unreachable by navigation
// and usually a distillation mistake, but a legitimately standalone policy is not an error.
func (b *Bundle) Validate() []Issue {
	var issues []Issue
	if _, ok := b.Get("index.md"); !ok {
		issues = append(issues, Issue{Path: "index.md", Kind: "no-index",
			Detail: "bundle has no index.md, so an agent has no entry point to start from"})
	}
	linked := map[string]bool{}
	for _, p := range b.Paths() {
		c := b.Concepts[p]
		if strings.TrimSpace(c.Type) == "" {
			issues = append(issues, Issue{Path: p, Kind: "missing-type", Blocker: true,
				Detail: "type is the one frontmatter field OKF v0.1 requires"})
		}
		for _, l := range c.Links {
			linked[l] = true
			if _, ok := b.Get(l); !ok {
				issues = append(issues, Issue{Path: p, Kind: "dangling-link", Blocker: true,
					Detail: fmt.Sprintf("links to %s, which is not in the bundle", l)})
			}
		}
	}
	for _, p := range b.Paths() {
		if p == "index.md" || p == "log.md" || linked[p] {
			continue
		}
		issues = append(issues, Issue{Path: p, Kind: "orphan",
			Detail: "nothing links here, so navigation cannot reach it"})
	}
	return issues
}

// Blockers reports whether any issue would break traversal.
func Blockers(issues []Issue) int {
	n := 0
	for _, i := range issues {
		if i.Blocker {
			n++
		}
	}
	return n
}
