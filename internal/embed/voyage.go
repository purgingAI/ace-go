package embed

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

// Voyage is a real semantic embedder (api.voyageai.com), used for document RAG
// where the local hashing embedder is not good enough: a hashed bag-of-tokens
// cannot tell "the customer was refunded" from "we refunded the customer" any
// better than keyword overlap, which is fine for commit subjects but poor for
// prose.
//
// It is a NETWORK call, so unlike Local it can fail and it costs money. Two
// consequences shape this type:
//   - documents are embedded in BATCHES (one request per 128 chunks, not one
//     per chunk), and
//   - a failed call returns a zero vector rather than panicking, so an ingest
//     never dies halfway; the caller sees the miss in the counters.
type Voyage struct {
	Key     string
	Model   string // e.g. voyage-3-large
	Dims    int    // 256 | 512 | 1024 | 2048 for voyage-3-large (Matryoshka)
	Client  *http.Client
	Tokens  atomic.Int64 // billed tokens observed, for cost visibility
	Calls   atomic.Int64
	Failure atomic.Int64
}

const (
	voyageURL   = "https://api.voyageai.com/v1/embeddings"
	voyageBatch = 128 // API caps inputs per request
)

// NewVoyage builds the embedder, or returns nil when no key is configured so
// callers can fall back to Local without special-casing.
func NewVoyage(model string, dims int) *Voyage {
	key := VoyageKey()
	if key == "" {
		return nil
	}
	if model == "" {
		model = "voyage-3-large"
	}
	if dims == 0 {
		dims = 1024
	}
	return &Voyage{Key: key, Model: model, Dims: dims,
		Client: &http.Client{Timeout: 60 * time.Second}}
}

// VoyageKey resolves the key from the environment or ~/creator-os/.env, the
// same places the Anthropic key lives. Never logged.
func VoyageKey() string {
	if k := os.Getenv("VOYAGE_API_KEY"); k != "" {
		return k
	}
	b, err := os.ReadFile(os.ExpandEnv("$HOME/creator-os/.env"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "VOYAGE_API_KEY=") {
			return strings.Trim(strings.TrimPrefix(line, "VOYAGE_API_KEY="), `"'`)
		}
	}
	return ""
}

func (v *Voyage) Dim() int     { return v.Dims }
func (v *Voyage) Space() string { return fmt.Sprintf("voyage:%s:%d", v.Model, v.Dims) }

// Embed encodes a SEARCH QUERY. Voyage scores query-side and document-side
// encodings against each other, so using the wrong side costs real accuracy.
func (v *Voyage) Embed(text string) []float32 {
	out, err := v.call([]string{text}, "query")
	if err != nil || len(out) == 0 {
		return make([]float32, v.Dims)
	}
	return out[0]
}

// EmbedDoc encodes one stored document.
func (v *Voyage) EmbedDoc(text string) []float32 {
	out, err := v.call([]string{text}, "document")
	if err != nil || len(out) == 0 {
		return make([]float32, v.Dims)
	}
	return out[0]
}

// EmbedDocs encodes many stored documents, batched. This is the path that makes
// ingesting a long document affordable.
func (v *Voyage) EmbedDocs(texts []string) ([][]float32, error) {
	out := make([][]float32, 0, len(texts))
	for i := 0; i < len(texts); i += voyageBatch {
		end := i + voyageBatch
		if end > len(texts) {
			end = len(texts)
		}
		part, err := v.call(texts[i:end], "document")
		if err != nil {
			return out, err
		}
		out = append(out, part...)
	}
	return out, nil
}

func (v *Voyage) call(inputs []string, inputType string) ([][]float32, error) {
	body, _ := json.Marshal(map[string]any{
		"input": inputs, "model": v.Model,
		"input_type": inputType, "output_dimension": v.Dims,
	})
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			// 429 and 5xx are worth retrying; back off so a burst of chunks
			// does not hammer the API.
			time.Sleep(time.Duration(math.Pow(2, float64(attempt))) * 500 * time.Millisecond)
		}
		req, _ := http.NewRequest("POST", voyageURL, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+v.Key)
		req.Header.Set("content-type", "application/json")
		resp, err := v.Client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == 429 || resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("voyage %d", resp.StatusCode)
			continue
		}
		if resp.StatusCode != 200 {
			v.Failure.Add(1)
			return nil, fmt.Errorf("voyage %d: %s", resp.StatusCode, truncate(string(raw), 160))
		}
		var out struct {
			Data []struct {
				Embedding []float32 `json:"embedding"`
				Index     int       `json:"index"`
			} `json:"data"`
			Usage struct {
				TotalTokens int `json:"total_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			v.Failure.Add(1)
			return nil, err
		}
		// The API may return results out of order; index says where each belongs.
		vecs := make([][]float32, len(out.Data))
		for _, d := range out.Data {
			if d.Index >= 0 && d.Index < len(vecs) {
				vecs[d.Index] = l2norm(d.Embedding)
			}
		}
		v.Calls.Add(1)
		v.Tokens.Add(int64(out.Usage.TotalTokens))
		return vecs, nil
	}
	v.Failure.Add(1)
	log.Printf("[voyage] %d inputs failed after retries: %v", len(inputs), lastErr)
	return nil, lastErr
}

// Stats is what the embedder has cost so far, for the systems panel.
func (v *Voyage) Stats() map[string]any {
	return map[string]any{"model": v.Model, "dims": v.Dims,
		"calls": v.Calls.Load(), "tokens": v.Tokens.Load(), "failures": v.Failure.Load()}
}

// l2norm keeps Cosine() valid — the rest of the code assumes unit vectors.
func l2norm(v []float32) []float32 {
	var s float64
	for _, f := range v {
		s += float64(f) * float64(f)
	}
	if s == 0 {
		return v
	}
	n := float32(1 / math.Sqrt(s))
	for i := range v {
		v[i] *= n
	}
	return v
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
