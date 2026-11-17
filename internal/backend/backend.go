// Package backend selects a store.Store implementation from flags, so cmd/ace
// and cmd/migrate share one place that knows about both backends.
package backend

import (
	"fmt"

	"ace/internal/arcade"
	"ace/internal/embed"
	"ace/internal/store"
)

// Config is the resolved backend selection.
type Config struct {
	Kind       string // "embedded" | "arcade"
	DBPath     string // embedded sqlite path
	ArcadeURL  string
	ArcadeDB   string
	ArcadeUser string
	ArcadePass string
}

// Open returns a ready store.Store for the chosen backend.
func Open(c Config) (store.Store, error) {
	emb := embed.Local{}
	switch c.Kind {
	case "", "embedded":
		return store.Open(c.DBPath, emb)
	case "arcade", "arcadedb":
		return arcade.Open(c.ArcadeURL, c.ArcadeDB, c.ArcadeUser, c.ArcadePass, emb)
	default:
		return nil, fmt.Errorf("unknown backend %q (use embedded|arcade)", c.Kind)
	}
}
