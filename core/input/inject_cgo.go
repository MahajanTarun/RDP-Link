//go:build cgo

package input

import (
	"fmt"
	"strings"

	"github.com/go-vgo/robotgo"
)

var specialKeys = map[string]string{
	"enter":     "enter",
	"return":    "enter",
	"backspace": "backspace",
	"delete":    "delete",
	"escape":    "escape",
	"esc":       "escape",
	"tab":       "tab",
	"home":      "home",
	"end":       "end",
	"pageup":    "pageup",
	"pagedown":  "pagedown",
	"up":        "up",
	"down":      "down",
	"left":      "left",
	"right":     "right",
	"space":     "space",
}

// modifiers turns the "mods" list of a key event into robotgo arguments.
// Unknown names are ignored.
func modifiers(raw any) []any {
	list, _ := raw.([]any)
	var out []any
	for _, item := range list {
		switch name, _ := item.(string); strings.ToLower(name) {
		case "ctrl", "control":
			out = append(out, "ctrl")
		case "alt", "option":
			out = append(out, "alt")
		case "shift":
			out = append(out, "shift")
		case "meta", "cmd", "command", "win", "super":
			out = append(out, "cmd")
		}
	}
	return out
}

// functionKey reports whether name is f1 … f12.
func functionKey(name string) bool {
	name = strings.ToLower(name)
	if len(name) < 2 || len(name) > 3 || name[0] != 'f' {
		return false
	}
	n := 0
	for _, ch := range name[1:] {
		if ch < '0' || ch > '9' {
			return false
		}
		n = n*10 + int(ch-'0')
	}
	return n >= 1 && n <= 12
}

func Inject(ev map[string]any) error {
	if err := ensurePermission(); err != nil {
		return err
	}
	t, _ := ev["type"].(string)
	switch t {
	case "move":
		x, _ := ev["x"].(float64)
		y, _ := ev["y"].(float64)
		robotgo.Move(int(x), int(y))
	case "click", "down", "up":
		x, _ := ev["x"].(float64)
		y, _ := ev["y"].(float64)
		robotgo.Move(int(x), int(y))
		button := "left"
		if b, ok := ev["button"].(float64); ok && b == 3 {
			button = "right"
		}
		switch t {
		case "down":
			// Keep the button held so a drag can move the pointer before
			// the matching "up" event.
			if err := robotgo.MouseDown(button); err != nil {
				return err
			}
		case "up":
			if err := robotgo.MouseUp(button); err != nil {
				return err
			}
		default:
			if err := robotgo.Click(button, false); err != nil {
				return err
			}
		}
	case "wheel":
		delta, _ := ev["delta"].(float64)
		direction := "up"
		if delta < 0 {
			direction = "down"
		}
		if err := robotgo.ScrollDir(3, direction); err != nil {
			return err
		}
	case "text":
		if s, ok := ev["text"].(string); ok && s != "" {
			robotgo.TypeStr(s)
		}
	case "key":
		s, _ := ev["key"].(string)
		if s == "" {
			return nil
		}
		mods := modifiers(ev["mods"])
		if mapped, ok := specialKeys[s]; ok {
			return robotgo.KeyTap(mapped, mods...)
		}
		if functionKey(s) {
			return robotgo.KeyTap(strings.ToLower(s), mods...)
		}
		if len(mods) > 0 {
			// A shortcut such as Ctrl+C: one key pressed with modifiers.
			// Anything longer than one character is not a key name the
			// host knows, and typing it out would be wrong.
			if key := []rune(strings.ToLower(s)); len(key) == 1 {
				return robotgo.KeyTap(string(key), mods...)
			}
			return fmt.Errorf("%w: key %.32q", ErrBadEvent, s)
		}
		robotgo.TypeStr(s)
	default:
		return fmt.Errorf("%w: %.32q", ErrBadEvent, t)
	}
	return nil
}
