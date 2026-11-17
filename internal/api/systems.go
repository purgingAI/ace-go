package api

import (
	"fmt"
	"net/http"
)

// Connected Systems — the real data sources & services ACE unifies (analogous
// to Mesa's Salesforce/Jira tiles, but honest: these are ACE's actual inputs).
// Status is live where it can be (key present, backend active, counts > 0).

func (s *Server) systems(w http.ResponseWriter, r *http.Request) {
	ov, _ := s.st.Overview()
	iv := func(k string) int {
		if n, ok := ov[k].(int); ok {
			return n
		}
		return 0
	}
	backend := s.st.GetMeta("backend")
	hasClaude := anthropicKey() != ""
	hasVoice := elevenKey() != ""

	type sys struct {
		Code     string `json:"code"`
		Name     string `json:"name"`
		Category string `json:"category"`
		Detail   string `json:"detail"`
		Online   bool   `json:"online"`
		Color    string `json:"color"`
	}
	systems := []sys{
		{"GIT", "Git Repositories", "Source of truth", fmt.Sprintf("%d projects · %d modules mapped", iv("projects"), iv("modules")), iv("projects") > 0, "#f59e0b"},
		{"TL", "TeamLens", "Ingestion", "Mines git history → people, commits, focus summaries", s.src != "", "#a855f7"},
		{"ADB", "ArcadeDB", "Graph + Vector store", fmt.Sprintf("%d people · %d ownership edges", iv("people_total"), iv("ownership_edges")), backend == "arcadedb", "#8b5cf6"},
		{"VEC", "Vector Corpus", "Embeddings", fmt.Sprintf("%d documents · 256-dim hashed", iv("corpus_docs")), iv("corpus_docs") > 0, "#c026d3"},
		{"CLD", "Anthropic Claude", "Reasoning", "GraphRAG synthesis · agent replies · training", hasClaude, "#7c5cff"},
		{"11L", "ElevenLabs", "Voice", "Mesh-core briefing (voice: George)", hasVoice, "#60a5fa"},
		{"NOTE", "Institutional Notes", "Knowledge", "Engineering notes woven into the graph", true, "#a855f7"},
	}
	online := 0
	for _, x := range systems {
		if x.Online {
			online++
		}
	}
	writeJSON(w, map[string]any{"systems": systems, "online": online, "total": len(systems), "backend": backend})
}
