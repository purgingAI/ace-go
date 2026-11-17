package okf

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/ledongthuc/pdf"
)

// Source document extraction: whatever a company hands us -> plain text for distillation.
//
// The goal is not a faithful rendering, it is text a model can reason over, with enough
// structure left in that section boundaries survive. Headings matter more than fonts: a
// compliance document's sections are what become concepts, and a wall of text with the headings
// flattened out distils into mush. So the DOCX reader keeps heading levels and the PDF reader
// keeps page breaks, and everything else is discarded.

// Doc is an uploaded source document and the text pulled out of it.
type Doc struct {
	Name  string `json:"name"`  // original filename, kept as provenance on every concept
	Kind  string `json:"kind"`  // md | txt | docx | pdf | html
	Text  string `json:"text"`
	Pages int    `json:"pages,omitempty"` // PDF only
}

// Extract turns an uploaded file into text. name is used for the format decision, because the
// bytes of a DOCX and a PDF are both just a container and sniffing them adds nothing here.
func Extract(name string, raw []byte) (*Doc, error) {
	d := &Doc{Name: name, Kind: strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")}
	var err error
	switch d.Kind {
	case "md", "markdown", "txt", "text", "":
		d.Kind = "md"
		if strings.HasSuffix(strings.ToLower(name), ".txt") {
			d.Kind = "txt"
		}
		d.Text = string(raw)
	case "docx":
		d.Text, err = extractDOCX(raw)
	case "pdf":
		d.Text, d.Pages, err = extractPDF(raw)
	case "html", "htm":
		d.Kind = "html"
		d.Text = extractHTML(raw)
	default:
		return nil, fmt.Errorf("%s: unsupported format %q (md, txt, docx, pdf, html)", name, d.Kind)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	d.Text = tidy(d.Text)
	if strings.TrimSpace(d.Text) == "" {
		// A PDF of scanned pages extracts to nothing. Saying so here is much kinder than
		// letting the distiller run on an empty string and produce a confident, empty bundle.
		return nil, fmt.Errorf("%s: no extractable text (a scanned or image-only document needs OCR first)", name)
	}
	return d, nil
}

// --- DOCX -------------------------------------------------------------------
//
// A .docx is a zip; word/document.xml holds the content. Rather than strip tags with a regex,
// this walks the XML so that a paragraph's style is known before its text is emitted, which is
// what lets a Heading 2 come out as "## ".

func extractDOCX(raw []byte) (string, error) {
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return "", fmt.Errorf("not a readable .docx: %w", err)
	}
	var f *zip.File
	for _, zf := range zr.File {
		if zf.Name == "word/document.xml" {
			f = zf
			break
		}
	}
	if f == nil {
		return "", fmt.Errorf("no word/document.xml inside the .docx")
	}
	rc, err := f.Open()
	if err != nil {
		return "", err
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		return "", err
	}

	var out strings.Builder
	var para strings.Builder
	level := 0
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "p":
				para.Reset()
				level = 0
			case "pStyle":
				for _, a := range t.Attr {
					if a.Name.Local == "val" {
						level = headingLevel(a.Value)
					}
				}
			case "tab":
				para.WriteString(" ")
			case "br":
				para.WriteString("\n")
			}
		case xml.CharData:
			para.Write(t)
		case xml.EndElement:
			if t.Name.Local == "p" {
				line := strings.TrimSpace(para.String())
				if line != "" {
					if level > 0 {
						out.WriteString(strings.Repeat("#", level) + " ")
					}
					out.WriteString(line)
					out.WriteString("\n\n")
				}
			}
		}
	}
	return out.String(), nil
}

var headingRe = regexp.MustCompile(`(?i)^heading\s*([1-6])$`)

func headingLevel(style string) int {
	if m := headingRe.FindStringSubmatch(strings.TrimSpace(style)); m != nil {
		return int(m[1][0] - '0')
	}
	if strings.EqualFold(style, "Title") {
		return 1
	}
	return 0
}

// --- PDF --------------------------------------------------------------------

func extractPDF(raw []byte) (string, int, error) {
	r, err := pdf.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return "", 0, fmt.Errorf("not a readable PDF: %w", err)
	}
	n := r.NumPage()
	var out strings.Builder
	for i := 1; i <= n; i++ {
		p := r.Page(i)
		if p.V.IsNull() {
			continue
		}
		text, err := pageText(p)
		if err != nil {
			// One damaged page should not lose the other 89. Note the gap and carry on,
			// so the distiller can still see there was content it did not get.
			fmt.Fprintf(&out, "\n\n[page %d could not be extracted]\n\n", i)
			continue
		}
		// Page markers are kept on purpose: compliance answers get cited back to a page,
		// and a concept that says "p.12" is checkable against the source document.
		fmt.Fprintf(&out, "\n\n<!-- page %d -->\n\n%s", i, text)
	}
	return out.String(), n, nil
}

// pageText rebuilds a page's lines from positioned glyphs.
//
// Neither of the library's convenience readers works here. GetPlainText returns fragments in
// content-stream order with no regard for layout, so a heading like "NRBMS Web Service
// document" arrives as six separate lines and a table loses its rows. GetTextByRow groups by
// row but leaves W and FontSize at zero, so there is no way to tell an inter-word gap from an
// inter-letter one and every glyph ends up space-separated.
//
// Content() is the one that carries the geometry: one Text per glyph, with X, Y, W and
// FontSize all set. Lines are glyphs sharing a baseline, read top-down (PDF's Y grows upward,
// so descending Y is reading order) and left to right.
//
// The gap test is what puts spaces back. A PDF draws "Version 2.6.0" as a run of glyphs with no
// space characters in it at all, so whether two glyphs are one word or two is a question about
// the distance between them. A gap wider than a fifth of the font size is a space: wide enough
// that "Ver|sion" stays one word, narrow enough that "Date:" does not run into the value beside
// it.
func pageText(p pdf.Page) (string, error) {
	// The glyph stream carries zero-width "\n" and "\r" entries at the end of each drawn run.
	// They are artefacts of the content stream, not line breaks in the page -- a heading drawn
	// as one visual line contains several of them -- and writing them through is what turned
	// "NRBMS Web Service document" into seven lines. Real spaces (W > 0) are kept.
	var glyphs []pdf.Text
	for _, g := range p.Content().Text {
		if g.S == "\n" || g.S == "\r" || g.S == "" {
			continue
		}
		glyphs = append(glyphs, g)
	}
	if len(glyphs) == 0 {
		return "", nil
	}
	// Sort by Y alone first. Comparing Y "within a tolerance" inside the comparator looks
	// natural and is a trap: it is not transitive (a~b and b~c does not give a~c), so it is
	// not a strict weak ordering and sort is free to return nonsense. Group into lines after
	// sorting, then order each line by X.
	sort.SliceStable(glyphs, func(a, b int) bool { return glyphs[a].Y > glyphs[b].Y })

	var lines [][]pdf.Text
	cur := []pdf.Text{glyphs[0]}
	for _, g := range glyphs[1:] {
		prev := cur[len(cur)-1]
		if math.Abs(g.Y-prev.Y) > sameLine(g, prev) {
			lines = append(lines, cur)
			cur = nil
		}
		cur = append(cur, g)
	}
	lines = append(lines, cur)

	var out strings.Builder
	for _, line := range lines {
		sort.SliceStable(line, func(a, b int) bool { return line[a].X < line[b].X })
		var b strings.Builder
		prevEnd := 0.0
		for i, g := range line {
			if i > 0 && g.X-prevEnd > gapWidth(g) && !strings.HasSuffix(b.String(), " ") {
				b.WriteString(" ")
			}
			b.WriteString(g.S)
			prevEnd = g.X + g.W
		}
		if s := strings.TrimSpace(b.String()); s != "" {
			out.WriteString(s)
			out.WriteString("\n")
		}
	}
	return out.String(), nil
}

// sameLine is the vertical tolerance for two glyphs being on one baseline: half the larger font,
// which keeps a superscript or a slightly shifted glyph on its own line rather than starting a
// new one.
func sameLine(a, b pdf.Text) float64 {
	size := math.Max(a.FontSize, b.FontSize)
	if size <= 0 {
		size = 10
	}
	return size * 0.5
}

func gapWidth(g pdf.Text) float64 {
	if g.FontSize <= 0 {
		return 1
	}
	return g.FontSize * 0.2
}

// --- HTML -------------------------------------------------------------------

// Go's regexp is RE2: no backreferences, so each container that should be dropped whole gets
// its own expression rather than one pattern with \1.
var (
	htmlDrop = []*regexp.Regexp{
		regexp.MustCompile(`(?is)<script\b.*?</\s*script\s*>`),
		regexp.MustCompile(`(?is)<style\b.*?</\s*style\s*>`),
		regexp.MustCompile(`(?is)<nav\b.*?</\s*nav\s*>`),
		regexp.MustCompile(`(?is)<footer\b.*?</\s*footer\s*>`),
		regexp.MustCompile(`(?is)<!--.*?-->`),
	}
	htmlTag = regexp.MustCompile(`(?s)<[^>]+>`)
	htmlH   = regexp.MustCompile(`(?is)<h([1-6])[^>]*>(.*?)</\s*h[1-6]\s*>`)
)

func extractHTML(raw []byte) string {
	s := string(raw)
	for _, re := range htmlDrop {
		s = re.ReplaceAllString(s, " ")
	}
	s = htmlH.ReplaceAllString(s, "\n\n$1HEADING$2\n\n") // marker survives tag stripping
	s = strings.NewReplacer("<br>", "\n", "<br/>", "\n", "</p>", "\n\n", "</div>", "\n").Replace(s)
	s = htmlTag.ReplaceAllString(s, "")
	s = unescapeEntities(s)
	// turn the markers back into Markdown headings
	for i := 1; i <= 6; i++ {
		s = strings.ReplaceAll(s, fmt.Sprintf("%dHEADING", i), strings.Repeat("#", i)+" ")
	}
	return s
}

func unescapeEntities(s string) string {
	return strings.NewReplacer(
		"&amp;", "&", "&lt;", "<", "&gt;", ">", "&quot;", `"`, "&#39;", "'", "&nbsp;", " ",
	).Replace(s)
}

// --- shared -----------------------------------------------------------------

var manyBlank = regexp.MustCompile(`\n{3,}`)

func tidy(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, " ", " ")
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \t")
	}
	return strings.TrimSpace(manyBlank.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
}

// Chunk splits text into pieces of roughly max runes, breaking on blank lines so a section is
// not cut mid-sentence.
//
// This is not RAG chunking and the difference matters: chunks here are never retrieved or
// embedded, they exist only so a document larger than a model's context can be distilled in
// several passes. Nothing downstream ever sees a chunk boundary -- the concepts are merged
// afterwards -- so the only requirement is that each piece is independently readable.
func Chunk(text string, max int) []string {
	if max <= 0 {
		max = 24000
	}
	paras := strings.Split(text, "\n\n")
	var out []string
	var cur strings.Builder
	for _, p := range paras {
		if cur.Len() > 0 && cur.Len()+len(p)+2 > max {
			out = append(out, strings.TrimSpace(cur.String()))
			cur.Reset()
		}
		if len(p) > max { // a single monster paragraph: hard-split it
			if cur.Len() > 0 {
				out = append(out, strings.TrimSpace(cur.String()))
				cur.Reset()
			}
			for len(p) > max {
				out = append(out, strings.TrimSpace(p[:max]))
				p = p[max:]
			}
		}
		cur.WriteString(p)
		cur.WriteString("\n\n")
	}
	if s := strings.TrimSpace(cur.String()); s != "" {
		out = append(out, s)
	}
	return out
}
