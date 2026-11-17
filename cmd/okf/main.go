// Command okf is the workbench for the Open Knowledge Format pipeline.
//
// It exists so each stage can be run and eyeballed on its own against a real document, which
// matters more here than usual: distillation is a generation step, and the only way to know a
// bundle is faithful to its source is to read both.
//
//	okf extract <file>...                 # what we manage to read out of a document
//	okf validate <bundle-dir>             # spec + traversal checks on a bundle
//	okf show <bundle-dir> <concept>       # one concept, with its inbound and outbound links
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"ace/internal/okf"
)

func main() {
	log := flag.Bool("v", false, "print the extracted text, not just the summary")
	flag.Parse()
	args := flag.Args()
	if len(args) == 0 {
		usage()
	}
	switch args[0] {
	case "extract":
		cmdExtract(args[1:], *log)
	case "validate":
		cmdValidate(args[1:])
	case "show":
		cmdShow(args[1:])
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: okf [-v] extract <file>... | validate <dir> | show <dir> <concept>")
	os.Exit(2)
}

func cmdExtract(files []string, verbose bool) {
	if len(files) == 0 {
		usage()
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			fmt.Printf("%-44s  ERROR  %v\n", filepath.Base(f), err)
			continue
		}
		d, err := okf.Extract(filepath.Base(f), raw)
		if err != nil {
			fmt.Printf("%-44s  ERROR  %v\n", filepath.Base(f), err)
			continue
		}
		headings := 0
		for _, line := range strings.Split(d.Text, "\n") {
			if strings.HasPrefix(line, "#") {
				headings++
			}
		}
		fmt.Printf("%-44s  %-5s %7d chars  %3d headings  %3d pages  %2d chunks\n",
			truncate(d.Name, 44), d.Kind, len(d.Text), headings, d.Pages, len(okf.Chunk(d.Text, 24000)))
		if verbose {
			fmt.Printf("----- %s -----\n%s\n----- end -----\n", d.Name, d.Text)
		}
	}
}

func cmdValidate(args []string) {
	if len(args) != 1 {
		usage()
	}
	b, err := okf.Load(args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "load:", err)
		os.Exit(1)
	}
	issues := b.Validate()
	fmt.Printf("%d concepts, %d issues (%d blocking)\n", len(b.Concepts), len(issues), okf.Blockers(issues))
	for _, i := range issues {
		mark := " "
		if i.Blocker {
			mark = "!"
		}
		fmt.Printf(" %s %-28s %-14s %s\n", mark, i.Path, i.Kind, i.Detail)
	}
	if okf.Blockers(issues) > 0 {
		os.Exit(1)
	}
}

func cmdShow(args []string) {
	if len(args) != 2 {
		usage()
	}
	b, err := okf.Load(args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "load:", err)
		os.Exit(1)
	}
	c, ok := b.Get(args[1])
	if !ok {
		fmt.Fprintf(os.Stderr, "no concept %q in %s\n", args[1], args[0])
		os.Exit(1)
	}
	fmt.Printf("%s\n\n", c.Marshal())
	fmt.Println("outbound:", strings.Join(c.Links, ", "))
	fmt.Println("inbound: ", strings.Join(b.Inbound(c.Path), ", "))
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}
