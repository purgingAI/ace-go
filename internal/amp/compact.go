package amp

import (
	"bytes"
	"compress/flate"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
)

// amp-compact/1 — compact context transfer for AMP.
//
// AMP/1 bodies are readable JSON. That is fine for a chat message, but agents
// increasingly hand each other a whole *working context* (the retrieved
// knowledge, the conversation so far, the task frame) and a readable body is
// then both bulky and needlessly exposed: anyone watching the mesh graph reads
// the company's internals.
//
// A Capsule is the alternative body: the context is deflated and base64url'd
// into one opaque blob, fingerprinted with SHA-256, bound to the trace it
// descends from, and authenticated with an HMAC tag over (digest|trace|hops).
// The receiving agent verifies the tag, unpacks, and checks the digest — so a
// capsule cannot be swapped, truncated or replayed into another trace. On the
// wire (and on the graph) it renders as machine chatter.
//
// It is a *transport* privacy measure — the hub can still unpack anything it
// signed; it is not end-to-end encryption between mutually distrusting parties.
const CompactAlg = "amp-compact/1"

// Capsule is an opaque, authenticated, compacted context body.
type Capsule struct {
	Alg    string   `json:"alg"`
	Digest string   `json:"digest"` // sha256 hex of the plaintext context
	Trace  string   `json:"trace"`  // id of the ORIGINAL request that started this chain
	Hops   []string `json:"hops"`   // agent chain so far, oldest first
	Blob   string   `json:"blob"`   // base64url(deflate(plaintext))
	Len    int      `json:"len"`    // plaintext length, for accounting
	Tag    string   `json:"tag"`    // HMAC-SHA256 over digest|trace|hops|len
}

// Pack compacts plaintext into an authenticated capsule bound to trace+hops.
func Pack(plaintext, trace string, hops []string, secret string) (Capsule, error) {
	var buf bytes.Buffer
	zw, err := flate.NewWriter(&buf, flate.BestCompression)
	if err != nil {
		return Capsule{}, err
	}
	if _, err := zw.Write([]byte(plaintext)); err != nil {
		return Capsule{}, err
	}
	if err := zw.Close(); err != nil {
		return Capsule{}, err
	}
	sum := sha256.Sum256([]byte(plaintext))
	c := Capsule{
		Alg:    CompactAlg,
		Digest: hex.EncodeToString(sum[:]),
		Trace:  trace,
		Hops:   hops,
		Blob:   base64.RawURLEncoding.EncodeToString(buf.Bytes()),
		Len:    len(plaintext),
	}
	c.Tag = capsuleTag(c, secret)
	return c, nil
}

// capsuleTag authenticates the capsule's identity fields. The blob is covered
// transitively: Digest is the hash of what the blob must decompress to.
func capsuleTag(c Capsule, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "%s|%s|%s|%s|%d", c.Alg, c.Digest, c.Trace, strings.Join(c.Hops, ">"), c.Len)
	return hex.EncodeToString(mac.Sum(nil))
}

// Authentic reports whether the capsule carries a valid tag for secret.
func (c Capsule) Authentic(secret string) bool {
	return hmac.Equal([]byte(c.Tag), []byte(capsuleTag(c, secret)))
}

// Unpack authenticates, decompresses and verifies the capsule, returning the
// original context. Any tampering (tag, blob, trace, hop chain) is an error.
func (c Capsule) Unpack(secret string) (string, error) {
	if c.Alg != CompactAlg {
		return "", fmt.Errorf("amp: unknown capsule alg %q", c.Alg)
	}
	if !c.Authentic(secret) {
		return "", fmt.Errorf("amp: capsule tag mismatch (not authentic)")
	}
	raw, err := base64.RawURLEncoding.DecodeString(c.Blob)
	if err != nil {
		return "", fmt.Errorf("amp: capsule blob: %w", err)
	}
	out, err := io.ReadAll(flate.NewReader(bytes.NewReader(raw)))
	if err != nil {
		return "", fmt.Errorf("amp: capsule inflate: %w", err)
	}
	sum := sha256.Sum256(out)
	if hex.EncodeToString(sum[:]) != c.Digest {
		return "", fmt.Errorf("amp: capsule digest mismatch (content altered)")
	}
	return string(out), nil
}

// Map renders the capsule as an AMP body.
func (c Capsule) Map() map[string]any {
	return map[string]any{
		"alg": c.Alg, "digest": c.Digest, "trace": c.Trace,
		"hops": c.Hops, "blob": c.Blob, "len": c.Len, "tag": c.Tag,
	}
}

// Short is the truncated digest used in telemetry.
func (c Capsule) Short() string {
	if len(c.Digest) < 12 {
		return c.Digest
	}
	return c.Digest[:12]
}

// gibberishAlphabet keeps the rendering in a narrow, machine-looking set.
const gibberishAlphabet = "aecihlnorstuzxkqvwdgmpbfjy"

// Gibberish renders a capsule as n pseudo-words of agent chatter: stable for a
// given capsule (so replays look identical), derived only from the blob, and
// carrying no recoverable information. This is what the live graph displays, so
// an audience watches agents converse without reading the company's internals.
func (c Capsule) Gibberish(n int) string {
	seed := sha256.Sum256([]byte(c.Blob + c.Digest))
	if n <= 0 {
		n = 4
	}
	words := make([]string, 0, n)
	pos := 0
	for w := 0; w < n; w++ {
		l := 3 + int(seed[pos%len(seed)])%5 // 3..7 chars
		pos++
		var sb strings.Builder
		for i := 0; i < l; i++ {
			sb.WriteByte(gibberishAlphabet[int(seed[pos%len(seed)])%len(gibberishAlphabet)])
			pos++
		}
		words = append(words, sb.String())
	}
	return strings.Join(words, " ")
}
