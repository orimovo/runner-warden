// Code synced from orimovo/standards@46521f4848b7 cli/go/clikit by cli/sync.sh. DO NOT EDIT.

package clikit

import (
	"embed"
	"encoding/json"
	"fmt"
	"strings"
)

//go:embed logos/*.json
var logoFS embed.FS

// Logo is a colour grid from cli/logos. A nil pixel is empty.
type Logo struct {
	Name   string
	Width  int
	Height int
	Pixels [][]*RGB
}

// LoadLogo returns the embedded logo NAME at WIDTH pixels, e.g.
// LoadLogo("orimovo", 10).
func LoadLogo(name string, width int) (*Logo, error) {
	b, err := logoFS.ReadFile(fmt.Sprintf("logos/%s-%d.json", name, width))
	if err != nil {
		return nil, fmt.Errorf("clikit: no logo %s at width %d", name, width)
	}
	return ParseLogo(b)
}

// MustLogo is LoadLogo for logos known to be embedded.
func MustLogo(name string, width int) *Logo {
	l, err := LoadLogo(name, width)
	if err != nil {
		panic(err)
	}
	return l
}

// ParseLogo reads the JSON that cli/tools/logo_grid.py writes.
func ParseLogo(b []byte) (*Logo, error) {
	var raw struct {
		Name   string   `json:"name"`
		Width  int      `json:"width"`
		Height int      `json:"height"`
		Rows   []string `json:"rows"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	if len(raw.Rows) != raw.Height || raw.Height%2 != 0 {
		return nil, fmt.Errorf("clikit: logo %s: %d rows, height %d (must match and be even)", raw.Name, len(raw.Rows), raw.Height)
	}
	l := &Logo{Name: raw.Name, Width: raw.Width, Height: raw.Height}
	for i, row := range raw.Rows {
		cells := strings.Fields(row)
		if len(cells) != raw.Width {
			return nil, fmt.Errorf("clikit: logo %s row %d: %d cells, want %d", raw.Name, i, len(cells), raw.Width)
		}
		px := make([]*RGB, raw.Width)
		for x, c := range cells {
			if c != "-" {
				v := Hex(c)
				px[x] = &v
			}
		}
		l.Pixels = append(l.Pixels, px)
	}
	return l, nil
}

// Lines draws the logo with upper half blocks, two pixel rows per line.
// It returns nil when the profile has no colour or no Unicode: a logo is
// decoration, and plain output leaves it out.
func (l *Logo) Lines(p Profile) []string {
	if l == nil || p.Color == NoColor || !p.Unicode {
		return nil
	}
	out := make([]string, 0, l.Height/2)
	for y := 0; y < l.Height; y += 2 {
		var b strings.Builder
		for x := 0; x < l.Width; x++ {
			t, u := l.Pixels[y][x], l.Pixels[y+1][x]
			switch {
			case t == nil && u == nil:
				b.WriteByte(' ')
			case t != nil && u != nil && *t == *u:
				b.WriteString(p.fg(*t) + "█" + reset)
			case t != nil && u != nil:
				b.WriteString(p.fg(*t) + p.bg(*u) + "▀" + reset)
			case t != nil:
				b.WriteString(p.fg(*t) + "▀" + reset)
			default:
				b.WriteString(p.fg(*u) + "▄" + reset)
			}
		}
		out = append(out, strings.TrimRight(b.String(), " "))
	}
	return out
}

// Beside puts text lines to the right of art, vertically centred, with gap
// spaces between. Art lines must be width columns wide when drawn.
func Beside(art []string, width, gap int, text []string) []string {
	if len(art) == 0 {
		return text
	}
	n := max(len(art), len(text))
	top := (len(art) - len(text)) / 2
	if top < 0 {
		top = 0
	}
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		a := ""
		if i < len(art) {
			a = art[i]
		}
		pad := width - visibleWidth(a)
		t := ""
		if j := i - top; j >= 0 && j < len(text) {
			t = text[j]
		}
		if t == "" {
			out = append(out, a)
			continue
		}
		out = append(out, a+strings.Repeat(" ", max(pad, 0)+gap)+t)
	}
	return out
}

// visibleWidth counts runes outside escape sequences. Every rune the kit
// draws is one column wide.
func visibleWidth(s string) int {
	n, esc := 0, false
	for _, r := range s {
		switch {
		case esc:
			if r >= '@' && r <= '~' && r != '[' {
				esc = false
			}
		case r == '\x1b':
			esc = true
		default:
			n++
		}
	}
	return n
}
