// Code synced from orimovo/standards@563820b701dd cli/go/clikit by cli/sync.sh. DO NOT EDIT.

package clikit

import (
	"fmt"
	"strings"
)

// RGB is a 24-bit colour.
type RGB struct{ R, G, B uint8 }

// Hex parses "rrggbb" or "#rrggbb". It panics on bad input: palettes are
// constants.
func Hex(s string) RGB {
	var c RGB
	if _, err := fmt.Sscanf(strings.TrimPrefix(s, "#"), "%02x%02x%02x", &c.R, &c.G, &c.B); err != nil {
		panic("clikit: bad colour " + s)
	}
	return c
}

// Palette is the standard's colour tokens (cli/palette.json). Use the
// token for its meaning, never for its look.
var Palette = struct {
	Accent, Select, OK, Warn, Danger, Muted, Strong RGB
}{
	Accent: Hex("22e0f2"), // progress, links, names you can type
	Select: Hex("7c3cff"), // the highlighted menu row
	OK:     Hex("7ee0a1"),
	Warn:   Hex("ffd166"),
	Danger: Hex("ff6f59"),
	Muted:  Hex("6b73a3"), // hints, units, secondary text
	Strong: Hex("ffffff"),
}

// Brand is a tool's own accent and select colours, from its glass icon
// (palette.json "products").
type Brand struct{ Accent, Select string }

// UseBrand sets the accent and select tokens to the tool's product colours.
// Call it once at start, before drawing anything. The other tokens stay shared.
func UseBrand(b Brand) {
	Palette.Accent = Hex(b.Accent)
	Palette.Select = Hex(b.Select)
}

func (p Profile) fg(c RGB) string {
	switch p.Color {
	case TrueColor:
		return fmt.Sprintf("\x1b[38;2;%d;%d;%dm", c.R, c.G, c.B)
	case Color256:
		return fmt.Sprintf("\x1b[38;5;%dm", xterm256(c))
	}
	return ""
}

func (p Profile) bg(c RGB) string {
	switch p.Color {
	case TrueColor:
		return fmt.Sprintf("\x1b[48;2;%d;%d;%dm", c.R, c.G, c.B)
	case Color256:
		return fmt.Sprintf("\x1b[48;5;%dm", xterm256(c))
	}
	return ""
}

const reset = "\x1b[0m"

// Paint colours s, or returns it unchanged when colour is off.
func (p Profile) Paint(c RGB, s string) string {
	if p.Color == NoColor || s == "" {
		return s
	}
	return p.fg(c) + s + reset
}

// Bold makes s bold when colour is on.
func (p Profile) Bold(s string) string {
	if p.Color == NoColor || s == "" {
		return s
	}
	return "\x1b[1m" + s + reset
}

// Highlight draws s on the selection colour, for the current menu row.
func (p Profile) Highlight(s string) string {
	if p.Color == NoColor {
		return s
	}
	return p.bg(Palette.Select) + p.fg(Palette.Strong) + s + reset
}

// Mark returns a status mark: ok, warn, fail, wait, item.
func (p Profile) Mark(kind string) string {
	u := map[string]string{"ok": "✓", "warn": "!", "fail": "✗", "wait": "…", "item": "•", "pick": "›"}
	a := map[string]string{"ok": "+", "warn": "!", "fail": "x", "wait": "...", "item": "*", "pick": ">"}
	c := map[string]RGB{"ok": Palette.OK, "warn": Palette.Warn, "fail": Palette.Danger, "wait": Palette.Muted, "item": Palette.Muted, "pick": Palette.Accent}
	m := a[kind]
	if p.Unicode {
		m = u[kind]
	}
	return p.Paint(c[kind], m)
}

// xterm256 maps a colour to the nearest entry of the xterm 6x6x6 cube or
// the grey ramp.
func xterm256(c RGB) int {
	steps := []int{0, 95, 135, 175, 215, 255}
	near := func(v uint8) int {
		best, bi := 1<<30, 0
		for i, s := range steps {
			if d := (int(v) - s) * (int(v) - s); d < best {
				best, bi = d, i
			}
		}
		return bi
	}
	r, g, b := near(c.R), near(c.G), near(c.B)
	cube := 16 + 36*r + 6*g + b
	dist := func(x, y, z int) int {
		return (int(c.R)-x)*(int(c.R)-x) + (int(c.G)-y)*(int(c.G)-y) + (int(c.B)-z)*(int(c.B)-z)
	}
	dc := dist(steps[r], steps[g], steps[b])
	avg := (int(c.R) + int(c.G) + int(c.B)) / 3
	gi := (avg - 8) / 10
	if gi < 0 {
		gi = 0
	}
	if gi > 23 {
		gi = 23
	}
	gv := 8 + gi*10
	if dist(gv, gv, gv) < dc {
		return 232 + gi
	}
	return cube
}
