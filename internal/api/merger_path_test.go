package api

import (
	"os"
	"path/filepath"
	"testing"
)

// Which clone the Merger will use, since that alone decides whether the UI
// offers a repo or reports "not on this machine".
func TestMergerRepoPathResolution(t *testing.T) {
	home, _ := os.UserHomeDir()

	t.Run("env var wins outright", func(t *testing.T) {
		t.Setenv("ACE_MERGER_GLOBAL_PATH", "/srv/checkouts/global")
		for _, r := range mergerRepos() {
			if r.Key == "global" && r.Path != "/srv/checkouts/global" {
				t.Fatalf("env var ignored, got %s", r.Path)
			}
		}
	})

	t.Run("an existing legacy clone is preferred over a fresh root", func(t *testing.T) {
		// ~/Documents/core-api is a real clone on this machine; a server
		// that already has one must not be told to re-clone elsewhere.
		legacy := filepath.Join(home, "Documents", "core-api")
		if fi, err := os.Stat(filepath.Join(legacy, ".git")); err != nil || !fi.IsDir() {
			t.Skip("no legacy clone here to exercise the fallback")
		}
		t.Setenv("ACE_MERGER_REPO_ROOT", t.TempDir()) // empty root, so only legacy exists
		for _, r := range mergerRepos() {
			if r.Key == "global" && r.Path != legacy {
				t.Fatalf("existing clone not reused: got %s, want %s", r.Path, legacy)
			}
		}
	})

	t.Run("with nothing present it points at the root the script creates", func(t *testing.T) {
		root := t.TempDir()
		t.Setenv("ACE_MERGER_REPO_ROOT", root)
		t.Setenv("HOME", t.TempDir()) // no legacy clones under this home
		for _, r := range mergerRepos() {
			want := filepath.Join(root, r.Name)
			if r.Path != want {
				t.Fatalf("%s: got %s, want %s", r.Key, r.Path, want)
			}
		}
	})
}
