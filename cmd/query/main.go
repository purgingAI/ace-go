// Command query is a dev smoke-test for ACE's GraphRAG retrieval: semantic
// search over the embedded corpus, optionally narrowed to a person's graph
// neighborhood. Usage: query -db data/ace.db "who fixed the citybank bug"
package main

import (
	"flag"
	"fmt"
	"strings"

	"ace/internal/embed"
	"ace/internal/store"
)

func main() {
	db := flag.String("db", "/home/sagar-uniyal/ace-go/data/ace.db", "ace sqlite")
	person := flag.String("person", "", "narrow to this person's OWNS-module neighborhood")
	k := flag.Int("k", 5, "top-k")
	flag.Parse()
	q := strings.Join(flag.Args(), " ")

	st, err := store.Open(*db, embed.Local{})
	if err != nil {
		panic(err)
	}
	defer st.Close()

	var people map[string]bool
	if *person != "" {
		mods, _ := st.Neighbors("person", *person, "OWNS")
		fmt.Printf("%s OWNS modules: %s\n", *person, strings.Join(mods, ", "))
	}

	fmt.Printf("\nQ: %q\n", q)
	hits, err := st.Search(q, people, *k)
	if err != nil {
		panic(err)
	}
	for i, h := range hits {
		who := h.Person
		if who == "" {
			who = "(" + h.Kind + ")"
		}
		fmt.Printf("%d. [%.3f] %-22s %s\n", i+1, h.Score, who, store.Truncate(oneLine(h.Text), 110))
	}
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
