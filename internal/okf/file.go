package okf

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Frontmatter parsing and file I/O.
//
// The YAML here is parsed by hand rather than with a library, and that is a deliberate limit,
// not an oversight. This binary ships as a single static file to a host with no runtime, and
// the module has exactly one non-stdlib dependency (the pure-Go SQLite driver); adding a YAML
// parser for six flat keys would not earn its place. What is supported is the flat subset OKF
// v0.1 describes: scalar values, and lists written either inline ([a, b]) or as a block of
// "- item" lines. Nested maps are not supported and are reported as an error rather than
// silently dropped -- a concept whose frontmatter was half-read is worse than one that failed
// to load, because nothing downstream can tell.

const fence = "---"

// ParseConcept reads one concept file. p is its path relative to the bundle root.
func ParseConcept(p string, raw []byte) (*Concept, error) {
	c := &Concept{Path: NormalisePath(p), Extra: map[string]string{}}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")

	if !strings.HasPrefix(text, fence+"\n") {
		// No frontmatter at all. Legal Markdown, but not a legal concept: Validate will
		// report the missing type. Keep the body so the content is not lost.
		c.Body = text
		return c, nil
	}
	rest := text[len(fence)+1:]
	end := strings.Index(rest, "\n"+fence)
	if end < 0 {
		return nil, fmt.Errorf("%s: frontmatter opened with --- but never closed", p)
	}
	front := rest[:end]
	body := rest[end+len(fence)+1:]
	c.Body = strings.TrimPrefix(body, "\n")

	if err := c.parseFrontmatter(front); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	c.Links = ExtractLinks(c.Body, c.Path)
	return c, nil
}

func (c *Concept) parseFrontmatter(front string) error {
	var listKey string
	sc := bufio.NewScanner(strings.NewReader(front))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		// a "- item" continuation of the previous key's block list
		if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, "- ") && listKey != "" {
			c.set(listKey, unquote(strings.TrimSpace(trimmed[2:])), true)
			continue
		}
		i := strings.IndexByte(line, ':')
		if i < 0 {
			return fmt.Errorf("frontmatter line is neither key: value nor - item: %q", line)
		}
		key := strings.TrimSpace(line[:i])
		val := strings.TrimSpace(line[i+1:])
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			return fmt.Errorf("nested frontmatter is not supported (key %q); OKF v0.1 uses flat keys", key)
		}
		if val == "" { // a block list follows, or an empty value
			listKey = key
			c.set(key, "", false)
			continue
		}
		listKey = ""
		c.set(key, val, false)
	}
	return sc.Err()
}

// set assigns one frontmatter key. append is true when the value came from a "- item" line.
func (c *Concept) set(key, val string, appendItem bool) {
	switch strings.ToLower(key) {
	case "type":
		c.Type = unquote(val)
	case "title":
		c.Title = unquote(val)
	case "description":
		c.Description = unquote(val)
	case "resource":
		c.Resource = unquote(val)
	case "tags":
		if appendItem {
			if val != "" {
				c.Tags = append(c.Tags, val)
			}
			return
		}
		c.Tags = parseList(val)
	default:
		if c.Extra == nil {
			c.Extra = map[string]string{}
		}
		if appendItem {
			if prev := c.Extra[key]; prev != "" {
				c.Extra[key] = prev + ", " + val
			} else {
				c.Extra[key] = val
			}
			return
		}
		c.Extra[key] = unquote(val)
	}
}

func parseList(v string) []string {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	v = strings.TrimSuffix(strings.TrimPrefix(v, "["), "]")
	var out []string
	for _, part := range strings.Split(v, ",") {
		if s := unquote(strings.TrimSpace(part)); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func unquote(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

// Marshal renders the concept back to file bytes: frontmatter then body.
//
// Reserved keys are emitted in the spec's order and producer-defined keys after them, sorted,
// so a concept that is rebuilt without changing produces a byte-identical file. Bundles are
// meant to live in git; a formatter that reshuffles keys would put noise in every diff and
// make a genuine change impossible to spot in review.
func (c *Concept) Marshal() []byte {
	var b strings.Builder
	b.WriteString(fence + "\n")
	writeKV(&b, "type", c.Type)
	writeKV(&b, "title", c.Title)
	writeKV(&b, "description", c.Description)
	writeKV(&b, "resource", c.Resource)
	if len(c.Tags) > 0 {
		fmt.Fprintf(&b, "tags: [%s]\n", strings.Join(c.Tags, ", "))
	}
	keys := make([]string, 0, len(c.Extra))
	for k := range c.Extra {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		writeKV(&b, k, c.Extra[k])
	}
	b.WriteString(fence + "\n\n")
	b.WriteString(strings.TrimLeft(c.Body, "\n"))
	if !strings.HasSuffix(c.Body, "\n") {
		b.WriteString("\n")
	}
	return []byte(b.String())
}

// writeKV quotes only when the value would otherwise change meaning on the way back in.
func writeKV(b *strings.Builder, k, v string) {
	if strings.TrimSpace(v) == "" {
		return
	}
	if strings.ContainsAny(v, ":#\n") || strings.HasPrefix(v, "[") || strings.HasPrefix(v, "- ") {
		fmt.Fprintf(b, "%s: %q\n", k, strings.ReplaceAll(v, "\n", " "))
		return
	}
	fmt.Fprintf(b, "%s: %s\n", k, v)
}

// Load reads a bundle from disk. Non-Markdown files are ignored rather than rejected: a bundle
// is a directory people also keep the source PDF and a README in, and refusing to load because
// of a stray file would make the format annoying to live with.
func Load(root string) (*Bundle, error) {
	b := New(root)
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") && p != root {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.EqualFold(filepath.Ext(p), ".md") {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		c, err := ParseConcept(rel, raw)
		if err != nil {
			return err
		}
		b.Concepts[c.Path] = c
		return nil
	})
	if err != nil {
		return nil, err
	}
	return b, nil
}

// Write materialises the bundle to disk under b.Root.
func (b *Bundle) Write() error {
	for _, p := range b.Paths() {
		full := filepath.Join(b.Root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(full, b.Concepts[p].Marshal(), 0o644); err != nil {
			return err
		}
	}
	return nil
}
