package api

import (
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// The Cosmos payload: the whole knowledge graph as one set of nodes and edges,
// for the fullscreen 3D constellation.
//
// Nothing here is new knowledge — it is the same people / projects / modules /
// agents / signals the rest of ACE already serves, assembled once so the client
// does not have to make one request per person. Building it walks every
// person's OWNS and CONTRIBUTES edges, so it is cached: the graph only changes
// when the ingest poller runs (every 30 minutes).
type cosmosNode struct {
	ID     string  `json:"id"`
	Label  string  `json:"label"`
	Kind   string  `json:"kind"`   // person | project | module | agent | signal
	Weight float64 `json:"weight"` // drives size; commits for people, degree otherwise
	Active bool    `json:"active,omitempty"`
	Detail string  `json:"detail,omitempty"`
	Sev    string  `json:"sev,omitempty"` // signals only
}

type cosmosEdge struct {
	A    string  `json:"a"`
	B    string  `json:"b"`
	Kind string  `json:"kind"` // owns | contributes | speaks_for | concerns
	W    float64 `json:"w"`
}

type cosmosPayload struct {
	Nodes []cosmosNode `json:"nodes"`
	Edges []cosmosEdge `json:"edges"`
	Built string       `json:"built"`
	Stats map[string]int `json:"stats"`
}

var (
	cosmosMu    sync.Mutex
	cosmosCache *cosmosPayload
	cosmosAt    time.Time
)

const cosmosTTL = 5 * time.Minute

func (s *Server) cosmos(w http.ResponseWriter, r *http.Request) {
	cosmosMu.Lock()
	if cosmosCache != nil && time.Since(cosmosAt) < cosmosTTL {
		p := cosmosCache
		cosmosMu.Unlock()
		writeJSON(w, p)
		return
	}
	cosmosMu.Unlock()

	p := s.buildCosmos()

	cosmosMu.Lock()
	cosmosCache, cosmosAt = p, time.Now()
	cosmosMu.Unlock()
	writeJSON(w, p)
}

func (s *Server) buildCosmos() *cosmosPayload {
	nodes := map[string]*cosmosNode{}
	var edges []cosmosEdge
	deg := map[string]float64{}

	add := func(id, label, kind string, weight float64, active bool, detail string) {
		if id == "" {
			return
		}
		if n, ok := nodes[id]; ok {
			if weight > n.Weight {
				n.Weight = weight
			}
			return
		}
		nodes[id] = &cosmosNode{ID: id, Label: label, Kind: kind, Weight: weight,
			Active: active, Detail: detail}
	}
	join := func(a, b, kind string, w float64) {
		if a == "" || b == "" {
			return
		}
		edges = append(edges, cosmosEdge{A: a, B: b, Kind: kind, W: w})
		deg[a]++
		deg[b]++
	}

	people, _ := s.st.ListPeople(false)
	// Biggest contributors first, and cap the roster: past a few dozen people
	// the constellation stops being readable and starts being noise.
	sort.Slice(people, func(i, j int) bool { return people[i].Commits > people[j].Commits })
	if len(people) > 45 {
		people = people[:45]
	}
	for _, p := range people {
		pid := "person:" + p.Name
		add(pid, p.Name, "person", float64(p.Commits), p.Active, "")
		mods, _ := s.st.Neighbors("person", p.Name, "OWNS")
		for _, m := range trim(mods, 12) {
			mid := "module:" + m
			add(mid, m, "module", 0, true, "")
			join(pid, mid, "owns", 1.6)
		}
		projs, _ := s.st.Neighbors("person", p.Name, "CONTRIBUTES")
		for _, pr := range trim(projs, 12) {
			prid := "project:" + pr
			add(prid, pr, "project", 0, true, "")
			join(pid, prid, "contributes", 1)
		}
	}

	// onboarded agents, tied to the person they speak for
	if accs, err := s.st.ListAccounts(); err == nil {
		for _, a := range accs {
			if a.AgentID == "" || !a.Approved {
				continue
			}
			aid := "agent:" + a.AgentID
			add(aid, a.Name, "agent", 6, true, a.Department)
			if gn := s.gitNameOf(a); gn != "" {
				if _, ok := nodes["person:"+gn]; ok {
					join(aid, "person:"+gn, "speaks_for", 2.2)
				}
			}
		}
	}

	// ambient signals, attached to the module they are about
	for _, sig := range s.currentSignals() {
		sid := "signal:" + sig.ID
		n := &cosmosNode{ID: sid, Label: sig.Title, Kind: "signal", Weight: 5,
			Active: true, Detail: sig.Detail, Sev: sig.Severity}
		nodes[sid] = n
		// Signals are computed over ALL committers while the roster above is
		// capped, so a signal's module is often missing. Add it rather than
		// leaving the signal floating unattached to anything.
		if sig.Module != "" {
			mid := "module:" + sig.Module
			add(mid, sig.Module, "module", 1, true, "")
			join(sid, mid, "concerns", 1.4)
		}
	}

	out := &cosmosPayload{Built: now(), Stats: map[string]int{}}
	for _, n := range nodes {
		if n.Kind != "person" && n.Weight == 0 {
			n.Weight = deg[n.ID] // modules/projects are sized by how connected they are
		}
		out.Nodes = append(out.Nodes, *n)
		out.Stats[n.Kind]++
	}
	sort.Slice(out.Nodes, func(i, j int) bool { return out.Nodes[i].ID < out.Nodes[j].ID })
	out.Edges = edges
	out.Stats["edges"] = len(edges)
	return out
}

// cosmosSignal is the subset of a Signal the constellation needs. Signal has no
// Module field — the module it concerns is carried in Tag (see computeSignals),
// except for the overload signal, whose Tag is a person.
type cosmosSignal struct {
	ID, Title, Detail, Severity, Module string
}

func (s *Server) currentSignals() []cosmosSignal {
	var out []cosmosSignal
	for _, sg := range s.computeSignals() {
		mod := ""
		if sg.Kind == "departed" || sg.Kind == "busfactor" {
			mod = strings.TrimSpace(sg.Tag)
		}
		out = append(out, cosmosSignal{
			ID: sg.ID, Title: sg.Title, Detail: sg.Detail,
			Severity: sg.Severity, Module: mod,
		})
	}
	return out
}
