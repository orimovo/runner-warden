// Code synced from orimovo/standards@fd45c74e2aa2 cli/go/clikit by cli/sync.sh. DO NOT EDIT.

package clikit

import (
	"fmt"
	"strings"
)

// Product names an orimovo CLI for its header and about screen. Logo is
// the base name of its grids in cli/logos (name-14.json, name-24.json);
// leave it empty for a CLI without one yet.
type Product struct {
	Name    string
	Version string
	Tagline string
	Logo    string
}

// Fact is one label and value on the about screen.
type Fact struct{ Label, Value string }

const orgURL = "github.com/orimovo"

// Header prints the menu header: the small product logo with the name,
// version and a status line beside it, and the Part of Orimovo line.
func Header(p Profile, prod Product, status string) {
	for _, l := range HeaderLines(p, prod, status, false) {
		fmt.Fprintln(p.Out, l)
	}
	fmt.Fprintln(p.Out)
}

// HeaderLines is Header as lines. compact drops the logo, for a short
// terminal: name, version and status on one line.
func HeaderLines(p Profile, prod Product, status string, compact bool) []string {
	text := []string{p.Bold(prod.Name) + " " + p.Paint(Palette.Muted, prod.Version)}
	if compact {
		l := "  " + text[0]
		if status != "" {
			l += "  " + status
		}
		return []string{l}
	}
	if status != "" {
		text = append(text, status)
	}
	art := logoLines(p, prod.Logo, 14)
	var out []string
	if art == nil {
		for _, t := range text {
			out = append(out, "  "+t)
		}
		return append(out, "  "+p.Paint(Palette.Muted, "Part of Orimovo"))
	}
	text = append(text, "", p.Paint(Palette.Muted, "Part of ")+p.Bold("Orimovo"))
	for _, l := range Beside(art, 14, 3, text) {
		out = append(out, "  "+l)
	}
	return out
}

// About prints the about screen: large logo, name and version, tagline,
// facts in two columns, then the Orimovo mark small, as a credit line.
func About(p Profile, prod Product, facts []Fact) {
	if art := logoLines(p, prod.Logo, 24); art != nil {
		fmt.Fprintln(p.Out)
		for _, l := range art {
			fmt.Fprintln(p.Out, "  "+l)
		}
	}
	fmt.Fprintln(p.Out)
	fmt.Fprintf(p.Out, "  %s %s\n", p.Bold(prod.Name), p.Paint(Palette.Accent, prod.Version))
	if prod.Tagline != "" {
		fmt.Fprintln(p.Out, "  "+prod.Tagline)
	}
	lw := 0
	for _, f := range facts {
		lw = max(lw, len(f.Label))
	}
	for _, f := range facts {
		fmt.Fprintf(p.Out, "  %s  %s\n", p.Paint(Palette.Muted, pad(f.Label, lw)), f.Value)
	}
	fmt.Fprintln(p.Out)
	Footnote(p)
}

// Footnote prints the small Orimovo mark with "Part of Orimovo". It is
// the only place the Orimovo mark appears.
func Footnote(p Profile) {
	line := p.Paint(Palette.Muted, "Part of ") + p.Bold("Orimovo") + "  " + p.Paint(Palette.Muted, orgURL)
	art := logoLines(p, "orimovo", 10)
	if art == nil {
		fmt.Fprintln(p.Out, "  "+line)
		return
	}
	for _, l := range Beside(art, 10, 3, []string{line}) {
		fmt.Fprintln(p.Out, "  "+strings.TrimRight(l, " "))
	}
}

func logoLines(p Profile, name string, width int) []string {
	if name == "" {
		return nil
	}
	l, err := LoadLogo(name, width)
	if err != nil {
		return nil
	}
	return l.Lines(p)
}
