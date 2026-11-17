package api

import (
	"database/sql"
	"os"
	"testing"

	_ "modernc.org/sqlite"
)

// The real case: Sam onboarded as sam.lee@example.com while committing
// as sam.lee@example.com under the name "Sam Kumar". Exact email failed,
// exact name failed, and the old resolver fell back to the typed "Sam" —
// which matches no committer, so his agent trained on nothing.
func TestResolveGitNameFallbacks(t *testing.T) {
	f, err := os.CreateTemp("", "tl*.db")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(f.Name())
	db, err := sql.Open("sqlite", f.Name())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE people(id INTEGER PRIMARY KEY, name TEXT, email TEXT, commits INT)`); err != nil {
		t.Fatal(err)
	}
	db.Exec(`INSERT INTO people(name,email,commits) VALUES
		('Sam Kumar','sam.lee@example.com',1111),
		('Alex Morgan','alex.morgan@example.com',900),
		('Nisha Verma','nisha.verma@example.com',50)`)
	db.Close()

	s := &Server{src: f.Name()}
	cases := []struct{ email, name, want, why string }{
		{"sam.lee@example.com", "Sam", "Sam Kumar", "same local-part on another domain"},
		{"alex.morgan@example.com", "Alex Morgan", "Alex Morgan", "exact email"},
		{"unknown@example.com", "Sam", "Sam Kumar", "unique name prefix"},
		{"nobody@example.com", "Totally Unknown", "", "no match must return empty, not a false link"},
		{"nobody@example.com", "Nis", "", "ambiguous prefix (Sam/Nisha) must not guess"},
	}
	for _, c := range cases {
		if got := s.resolveGitName(c.email, c.name); got != c.want {
			t.Errorf("resolveGitName(%q,%q) = %q, want %q — %s", c.email, c.name, got, c.want, c.why)
		}
	}
}
