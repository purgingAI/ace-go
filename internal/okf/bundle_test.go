package okf

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseConceptReservedFields(t *testing.T) {
	// the example from the OKF v0.1 announcement, verbatim
	raw := []byte(`---
type: BigQuery Table
title: Orders
description: One row per completed customer order.
resource: https://console.cloud.google.com/bigquery?p=acme&d=sales&t=orders
tags: [sales, revenue]
---

One row per order. Joins to [customers](customers.md).
`)
	c, err := ParseConcept("tables/orders.md", raw)
	if err != nil {
		t.Fatal(err)
	}
	if c.Type != "BigQuery Table" || c.Title != "Orders" {
		t.Fatalf("type/title: %q %q", c.Type, c.Title)
	}
	// a value containing ":" must survive -- the naive split on the first colon loses the URL
	if !strings.HasPrefix(c.Resource, "https://console.cloud.google.com/") {
		t.Fatalf("resource truncated: %q", c.Resource)
	}
	if len(c.Tags) != 2 || c.Tags[0] != "sales" || c.Tags[1] != "revenue" {
		t.Fatalf("tags: %v", c.Tags)
	}
	// link resolves against the concept's own directory, not the bundle root
	if len(c.Links) != 1 || c.Links[0] != "tables/customers.md" {
		t.Fatalf("links: %v", c.Links)
	}
}

func TestParseConceptBlockListAndProducerFields(t *testing.T) {
	raw := []byte(`---
type: control
owner: Platform team
tags:
  - pci
  - encryption
---
Body.
`)
	c, err := ParseConcept("controls/pci-3-4.md", raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Tags) != 2 || c.Tags[1] != "encryption" {
		t.Fatalf("block list tags: %v", c.Tags)
	}
	if c.Extra["owner"] != "Platform team" {
		t.Fatalf("producer field dropped: %v", c.Extra)
	}
}

func TestParseConceptRejectsNestedFrontmatter(t *testing.T) {
	raw := []byte("---\ntype: control\nmeta:\n  owner: x\n---\nBody\n")
	if _, err := ParseConcept("a.md", raw); err == nil {
		t.Fatal("nested frontmatter must fail loudly, not be half-parsed")
	}
}

func TestParseConceptUnclosedFrontmatter(t *testing.T) {
	if _, err := ParseConcept("a.md", []byte("---\ntype: x\nbody with no fence\n")); err == nil {
		t.Fatal("unclosed frontmatter must be an error")
	}
}

func TestExtractLinksIgnoresNonConcepts(t *testing.T) {
	body := `See [spec](https://example.com/x.md), [anchor](#section),
[mail](mailto:a@b.c), [up](../tables/orders.md), [sect](orders.md#cols).`
	got := ExtractLinks(body, "metrics/wau.md")
	want := map[string]bool{"tables/orders.md": true, "metrics/orders.md": true}
	if len(got) != 2 {
		t.Fatalf("expected only the two path links, got %v", got)
	}
	for _, g := range got {
		if !want[g] {
			t.Fatalf("unexpected link %q in %v", g, got)
		}
	}
}

func TestMarshalRoundTripIsByteIdentical(t *testing.T) {
	raw := []byte(`---
type: control
title: Encryption at rest
description: Cardholder data is unreadable on disk.
tags: [pci, crypto]
owner: Platform team
---

Implemented by [vault](../systems/vault.md).
`)
	c, err := ParseConcept("controls/enc.md", raw)
	if err != nil {
		t.Fatal(err)
	}
	once := c.Marshal()
	again, err := ParseConcept("controls/enc.md", once)
	if err != nil {
		t.Fatal(err)
	}
	if string(again.Marshal()) != string(once) {
		t.Fatalf("round trip not stable:\n--- first ---\n%s\n--- second ---\n%s", once, again.Marshal())
	}
}

func TestValidateFlagsDanglingAndOrphanAndType(t *testing.T) {
	b := New(t.TempDir())
	b.Add(&Concept{Path: "index.md", Type: "index", Body: "[a](controls/a.md)"})
	b.Add(&Concept{Path: "controls/a.md", Type: "control", Body: "see [b](b.md)"}) // b.md missing
	b.Add(&Concept{Path: "controls/c.md", Body: "nothing links here"})             // no type, orphan

	issues := b.Validate()
	kinds := map[string]int{}
	for _, i := range issues {
		kinds[i.Kind]++
	}
	if kinds["dangling-link"] != 1 {
		t.Fatalf("dangling: %v", issues)
	}
	if kinds["missing-type"] != 1 {
		t.Fatalf("missing-type: %v", issues)
	}
	if kinds["orphan"] != 1 {
		t.Fatalf("orphan: %v", issues)
	}
	if Blockers(issues) != 2 { // dangling + missing-type; the orphan is advice
		t.Fatalf("blockers: %d in %v", Blockers(issues), issues)
	}
}

func TestWriteThenLoad(t *testing.T) {
	dir := t.TempDir()
	b := New(dir)
	b.Add(&Concept{Path: "index.md", Type: "index", Title: "Root", Body: "[o](tables/orders.md)"})
	b.Add(&Concept{Path: "tables/orders.md", Type: "BigQuery Table", Title: "Orders", Body: "Rows."})
	if err := b.Write(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "tables", "orders.md")); err != nil {
		t.Fatalf("nested concept not written: %v", err)
	}
	got, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Concepts) != 2 {
		t.Fatalf("loaded %d concepts", len(got.Concepts))
	}
	c, ok := got.Get("tables/orders.md")
	if !ok || c.Title != "Orders" {
		t.Fatalf("round trip lost the concept: %+v", c)
	}
	if len(got.Inbound("tables/orders.md")) != 1 {
		t.Fatalf("inbound links not resolved: %v", got.Inbound("tables/orders.md"))
	}
}

func TestNormalisePath(t *testing.T) {
	for in, want := range map[string]string{
		"tables/orders":      "tables/orders.md",
		"/tables/orders.md":  "tables/orders.md",
		`tables\orders.md`:   "tables/orders.md",
		"./a/../tables/o.md": "tables/o.md",
	} {
		if got := NormalisePath(in); got != want {
			t.Errorf("NormalisePath(%q) = %q, want %q", in, got, want)
		}
	}
}
