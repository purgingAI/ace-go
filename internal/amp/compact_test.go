package amp

import "testing"

func TestCapsuleRoundTrip(t *testing.T) {
	sec := "hub-secret"
	ctx := "task: cross-border discount\nknowledge: [1] PS-810 incentive engine reserve lifecycle"
	c, err := Pack(ctx, "req_abc123", []string{"agent_a", "agent_b"}, sec)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Authentic(sec) {
		t.Fatal("capsule should be authentic")
	}
	got, err := Unpack_(c, sec)
	if err != nil || got != ctx {
		t.Fatalf("round-trip failed: %v / %q", err, got)
	}
	if len(c.Blob) == 0 || c.Trace != "req_abc123" {
		t.Fatal("blob/trace not set")
	}
	if g := c.Gibberish(5); g == "" || g == ctx {
		t.Fatalf("gibberish looks wrong: %q", g)
	}
	// wrong secret must not authenticate
	if _, err := Unpack_(c, "other"); err == nil {
		t.Fatal("expected tag mismatch under a different secret")
	}
	// tampered blob must fail the digest check
	bad := c
	bad.Blob = bad.Blob[:len(bad.Blob)-4] + "AAAA"
	if _, err := Unpack_(bad, sec); err == nil {
		t.Fatal("expected failure on tampered blob")
	}
	// re-pointing the capsule at another trace must fail the tag
	moved := c
	moved.Trace = "req_other"
	if moved.Authentic(sec) {
		t.Fatal("trace rebinding should break the tag")
	}
}

func Unpack_(c Capsule, sec string) (string, error) { return c.Unpack(sec) }
