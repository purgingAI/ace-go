package okf

import (
	"strings"
	"testing"
)

const src = `Cardholder data must be rendered unreadable anywhere it is stored.
The platform uses HashiCorp Vault KV v2 for key management.
Keys are rotated every 90 days by the Platform team.`

func TestVerifyRejectsUngroundedConcept(t *testing.T) {
	drafts := []Draft{
		{Path: "controls/enc.md", Type: "control", Title: "Encryption", Body: "x",
			Quote: "Cardholder data must be rendered unreadable anywhere it is stored"},
		{Path: "controls/made-up.md", Type: "control", Title: "Quarterly pen test", Body: "x",
			Quote: "A penetration test is performed every quarter by an approved vendor"},
	}
	ok, rej := Verify(drafts, src)
	if len(ok) != 1 || ok[0].Path != "controls/enc.md" {
		t.Fatalf("kept: %+v", ok)
	}
	if len(rej) != 1 || !strings.Contains(rej[0].Reason, "not grounded") {
		t.Fatalf("rejected: %+v", rej)
	}
}

func TestVerifyToleratesLineBreaksAndSmartQuotes(t *testing.T) {
	// the extractor rebuilds lines from glyph positions, so a quote spanning a line break
	// will not match byte-for-byte even when copied perfectly
	drafts := []Draft{{Path: "a.md", Type: "t", Title: "a", Body: "b",
		Quote: "unreadable anywhere it is stored.\n   The platform uses HashiCorp Vault"}}
	ok, rej := Verify(drafts, src)
	if len(ok) != 1 {
		t.Fatalf("a quote crossing a line break must still verify: %+v", rej)
	}
}

func TestVerifyRejectsMalformedDrafts(t *testing.T) {
	drafts := []Draft{
		{Path: "", Type: "t", Body: "b", Quote: "Keys are rotated every 90 days"},
		{Path: "a.md", Type: "", Body: "b", Quote: "Keys are rotated every 90 days"},
		{Path: "b.md", Type: "t", Body: "", Quote: "Keys are rotated every 90 days"},
		{Path: "c.md", Type: "t", Body: "b", Quote: "too short"},
		{Path: "d.md", Type: "t", Body: "b", Quote: "Keys are rotated every 90 days"},
		{Path: "d.md", Type: "t", Body: "b", Quote: "Keys are rotated every 90 days"}, // dupe
	}
	ok, rej := Verify(drafts, src)
	if len(ok) != 1 || ok[0].Path != "d.md" {
		t.Fatalf("kept: %+v", ok)
	}
	if len(rej) != 5 {
		t.Fatalf("expected 5 rejections, got %d: %+v", len(rej), rej)
	}
}

func TestParseDraftsUnwrapsFencedJSON(t *testing.T) {
	reply := "Here are the concepts:\n```json\n[{\"path\":\"a/b.md\",\"type\":\"control\"}]\n```\nDone."
	d, err := ParseDrafts(reply)
	if err != nil || len(d) != 1 || d[0].Path != "a/b.md" {
		t.Fatalf("drafts=%+v err=%v", d, err)
	}
}

func TestPruneLinksFlattensDanglingOnly(t *testing.T) {
	b := New(t.TempDir())
	b.Add(&Concept{Path: "controls/a.md", Type: "control",
		Body: "Implemented by [Vault](../systems/vault.md) and audited by [Nobody](../systems/ghost.md). See [docs](https://x.com/d.md)."})
	b.Add(&Concept{Path: "systems/vault.md", Type: "service", Body: "Vault."})

	if n := PruneLinks(b); n != 1 {
		t.Fatalf("expected 1 flattened link, got %d", n)
	}
	got := b.Concepts["controls/a.md"].Body
	if !strings.Contains(got, "[Vault](../systems/vault.md)") {
		t.Fatalf("a live link must survive: %s", got)
	}
	if strings.Contains(got, "ghost.md") {
		t.Fatalf("dangling link not flattened: %s", got)
	}
	if !strings.Contains(got, "audited by Nobody") {
		t.Fatalf("flattened link must keep its text: %s", got)
	}
	if !strings.Contains(got, "[docs](https://x.com/d.md)") {
		t.Fatalf("an external link is not a concept link and must be left alone: %s", got)
	}
	if len(b.Validate()) != 0 {
		// index.md is missing, so there will be a no-index issue; check no dangling remains
		for _, i := range b.Validate() {
			if i.Kind == "dangling-link" {
				t.Fatalf("dangling link survived pruning: %+v", i)
			}
		}
	}
}

func TestMergeCollapsesSpellingVariantsOfOneConcept(t *testing.T) {
	// a 26-page spec produced both apis/get-balance.md and apis/getbalance.md for one API,
	// because each chunk is a separate call that cannot see what the others named things
	b := New(t.TempDir())
	doc := &Doc{Name: "nrbms.pdf", Kind: "pdf"}
	Merge(b, []Draft{{Path: "apis/get-balance.md", Type: "API endpoint", Body: "Short."}}, doc)
	Merge(b, []Draft{{Path: "apis/getBalance.md", Type: "API endpoint", Body: "A fuller description of the same endpoint."}}, doc)

	if len(b.Concepts) != 1 {
		t.Fatalf("spelling variants must collapse, got %v", b.Paths())
	}
	c, ok := b.Get("apis/get-balance.md")
	if !ok {
		t.Fatalf("the first path must win, so links already written to it still resolve: %v", b.Paths())
	}
	if c.Body != "A fuller description of the same endpoint." {
		t.Fatalf("richer body should win: %q", c.Body)
	}
}

func TestUserPromptListsExistingConcepts(t *testing.T) {
	p := UserPrompt("x.pdf", 1, 3, "text", []string{"apis/get-balance.md", "apis/do-transfer.md"})
	if !strings.Contains(p, "apis/get-balance.md") || !strings.Contains(p, "REUSE its exact path") {
		t.Fatalf("later chunks must be told what already exists:\n%s", p)
	}
	if strings.Contains(UserPrompt("x.pdf", 0, 1, "text", nil), "already created") {
		t.Fatal("a single-chunk document has nothing to reuse")
	}
}

func TestMergeKeepsRicherBodyAndAttachesProvenance(t *testing.T) {
	b := New(t.TempDir())
	doc := &Doc{Name: "pci.pdf", Kind: "pdf"}
	Merge(b, []Draft{{Path: "controls/a.md", Type: "control", Body: "Short.", Page: 4, Quote: "q"}}, doc)
	Merge(b, []Draft{{Path: "controls/a.md", Type: "control", Body: "A much longer definition.", Page: 9}}, doc)

	c, _ := b.Get("controls/a.md")
	if c.Body != "A much longer definition." {
		t.Fatalf("richer body should win: %q", c.Body)
	}
	if c.Extra["source"] != "pci.pdf" {
		t.Fatalf("provenance missing: %v", c.Extra)
	}
	if c.Extra["page"] != "9" {
		t.Fatalf("page provenance: %v", c.Extra)
	}
}

func TestBuildIndexLinksEveryConcept(t *testing.T) {
	b := New(t.TempDir())
	b.Add(&Concept{Path: "controls/a.md", Type: "control", Title: "A", Description: "first"})
	b.Add(&Concept{Path: "systems/v.md", Type: "service", Title: "V", Description: "second"})
	BuildIndex(b, "Test bundle", []string{"pci.pdf"})

	idx, ok := b.Get("index.md")
	if !ok {
		t.Fatal("no index written")
	}
	if len(idx.Links) != 2 {
		t.Fatalf("index must link every concept: %v", idx.Links)
	}
	for _, i := range b.Validate() {
		if i.Kind == "orphan" {
			t.Fatalf("index should leave no orphans: %+v", i)
		}
	}
	if !strings.Contains(idx.Body, "pci.pdf") {
		t.Fatalf("index should name its sources:\n%s", idx.Body)
	}
}
