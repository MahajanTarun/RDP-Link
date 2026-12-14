package host

import "testing"

func TestPasswordIgnoresDashesAndCase(t *testing.T) {
	a := &Agent{Password: "7KQM-3XWP-9HTD"}
	for _, p := range []string{"7KQM-3XWP-9HTD", "7kqm3xwp9htd", "7KQM 3XWP 9HTD"} {
		if !a.passwordMatches(p) {
			t.Fatalf("%q was refused", p)
		}
	}
	for _, p := range []string{"", "7KQM3XWP9HTE", "7KQM-3XWP"} {
		if a.passwordMatches(p) {
			t.Fatalf("%q was accepted", p)
		}
	}
	// A password somebody chose themselves must match exactly.
	a.Password = "My-own Password"
	if !a.passwordMatches("My-own Password") || a.passwordMatches("my-own password") {
		t.Fatal("a custom password must match exactly")
	}
}
