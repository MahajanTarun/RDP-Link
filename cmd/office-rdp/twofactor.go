package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/MahajanTarun/Remote-Setu/core/host"
	"rsc.io/qr"
)

func twoFactorPath() string {
	return filepath.Join(filepath.Dir(hostPasswordPath()), "two-factor.json")
}

// runTwoFactor serves --two-factor. "new" and "save" are for the launcher:
// new prints a secret with its QR code as JSON, and save reads the secret and
// a code from standard input, so neither shows up in the process list.
func runTwoFactor(action, account string, in io.Reader, out io.Writer) int {
	path := twoFactorPath()
	lines := bufio.NewScanner(in)
	ask := func(prompt string) string {
		fmt.Fprint(out, prompt)
		if !lines.Scan() {
			return ""
		}
		return strings.TrimSpace(lines.Text())
	}
	fail := func(err error) int {
		fmt.Fprintln(out, "error:", err)
		return 1
	}
	switch action {
	case "status":
		if host.TwoFactorOn(path) {
			fmt.Fprintln(out, "on")
		} else {
			fmt.Fprintln(out, "off")
		}
	case "off":
		if err := host.DisableTwoFactor(path); err != nil {
			return fail(err)
		}
		fmt.Fprintln(out, "Two-factor login is off.")
	case "new":
		secret, link, err := host.NewTwoFactorSecret(account)
		if err != nil {
			return fail(err)
		}
		rows, err := qrRows(link)
		if err != nil {
			return fail(err)
		}
		if err := json.NewEncoder(out).Encode(map[string]any{"secret": secret, "qr": rows}); err != nil {
			return 1
		}
	case "save":
		secret, code := ask(""), ask("")
		if err := host.EnableTwoFactor(path, secret, code); err != nil {
			return fail(err)
		}
		fmt.Fprintln(out, "on")
	case "on":
		if host.TwoFactorOn(path) {
			fmt.Fprintln(out, "Two-factor login is on already. Use --two-factor off first to set up another phone.")
			return 1
		}
		secret, link, err := host.NewTwoFactorSecret(account)
		if err != nil {
			return fail(err)
		}
		rows, err := qrRows(link)
		if err != nil {
			return fail(err)
		}
		fmt.Fprintln(out, "Scan this with your authenticator app:")
		printQR(out, rows)
		fmt.Fprintln(out, "Or type this key:", secret)
		for tries := 0; tries < 3; tries++ {
			code := ask("Six-digit code from the app: ")
			if code == "" {
				break
			}
			if err := host.EnableTwoFactor(path, secret, code); err == nil {
				fmt.Fprintln(out, "Two-factor login is on. If you lose the phone, run this here: office-rdp --two-factor off")
				return 0
			}
			fmt.Fprintln(out, "That code is not right. Check that the clock on both devices is correct.")
		}
		fmt.Fprintln(out, "Nothing was changed.")
		return 1
	default:
		fmt.Fprintln(out, "--two-factor takes on, off or status")
		return 2
	}
	return 0
}

// qrRows renders text as rows of "1" (dark) and "0", with the quiet border.
func qrRows(text string) ([]string, error) {
	code, err := qr.Encode(text, qr.M)
	if err != nil {
		return nil, err
	}
	const border = 4
	var rows []string
	for y := -border; y < code.Size+border; y++ {
		var row strings.Builder
		for x := -border; x < code.Size+border; x++ {
			if code.Black(x, y) {
				row.WriteByte('1')
			} else {
				row.WriteByte('0')
			}
		}
		rows = append(rows, row.String())
	}
	return rows, nil
}

// printQR draws two rows per line, light on dark, which phones read in any
// terminal theme.
func printQR(out io.Writer, rows []string) {
	for y := 0; y < len(rows); y += 2 {
		var line strings.Builder
		line.WriteString("\x1b[30;47m")
		for x := range rows[y] {
			top, bottom := rows[y][x] == '1', y+1 < len(rows) && rows[y+1][x] == '1'
			switch {
			case top && bottom:
				line.WriteRune('█')
			case top:
				line.WriteRune('▀')
			case bottom:
				line.WriteRune('▄')
			default:
				line.WriteByte(' ')
			}
		}
		line.WriteString("\x1b[0m")
		fmt.Fprintln(out, line.String())
	}
}
