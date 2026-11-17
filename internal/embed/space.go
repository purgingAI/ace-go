package embed

import (
	"crypto/sha1"
	"encoding/hex"
)

// LocalSpace names the offline hashing embedder's vector space. Vectors stored
// before the space column existed carry no name and are local by definition.
const LocalSpace = "local-v1"

// Namer is implemented by an embedder that can identify its own vector space.
// Two embedders can produce vectors of the SAME dimension that are completely
// unrelated, so a vector is only ever compared with others from its own space.
type Namer interface{ Space() string }

// DocEmbedder is implemented by embedders that treat a stored document
// differently from a search query. Voyage does (input_type document|query,
// which measurably improves retrieval); the local hashing embedder does not.
type DocEmbedder interface {
	EmbedDoc(text string) []float32
	EmbedDocs(texts []string) ([][]float32, error)
}

// SpaceOf returns the vector-space name of an embedder.
func SpaceOf(e Embedder) string {
	if n, ok := e.(Namer); ok {
		return n.Space()
	}
	return LocalSpace
}

// EmbedDocument embeds text as a STORED DOCUMENT, using the document-side
// encoder when the embedder has one and falling back to the plain query-side
// encoder when it does not.
func EmbedDocument(e Embedder, text string) []float32 {
	if d, ok := e.(DocEmbedder); ok {
		return d.EmbedDoc(text)
	}
	return e.Embed(text)
}

// TextHash identifies the exact text a vector was produced from, so unchanged
// text is never re-embedded (and, with a paid embedder, never re-billed).
func TextHash(text string) string {
	sum := sha1.Sum([]byte(text))
	return hex.EncodeToString(sum[:8])
}
