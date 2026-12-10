//go:build cgo

package input

import "testing"

func TestModifiersAndFunctionKeys(t *testing.T) {
	got := modifiers([]any{"ctrl", "Shift", "bogus", 7, "meta"})
	if len(got) != 3 || got[0] != "ctrl" || got[1] != "shift" || got[2] != "cmd" {
		t.Fatalf("modifiers = %v", got)
	}
	if modifiers(nil) != nil || modifiers("ctrl") != nil {
		t.Fatal("anything but a list yields no modifiers")
	}
	for name, want := range map[string]bool{
		"f1": true, "F12": true, "f5": true, "f0": false, "f13": false,
		"f": false, "fx": false, "foo": false, "f123": false,
	} {
		if functionKey(name) != want {
			t.Errorf("functionKey(%q) != %v", name, want)
		}
	}
}
