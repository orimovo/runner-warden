// Code synced from orimovo/standards@fab479bca7a4 cli/go/clikit by cli/sync.sh. DO NOT EDIT.

package clikit

import (
	"bufio"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/term"
)

// ErrNotInteractive means a question was asked with no terminal to answer
// it. Commands turn it into "pass --yes" or "name it with --delete".
var ErrNotInteractive = errors.New("no terminal to ask on; pass the answer as a flag")

// ErrCancelled means the person quit a prompt or menu (q, Esc, Ctrl-C).
// Exit with status 130 for it.
var ErrCancelled = errors.New("cancelled")

func readLine(p Profile) (string, error) {
	if !p.Interactive {
		return "", ErrNotInteractive
	}
	s, err := bufio.NewReader(p.In).ReadString('\n')
	if err != nil && s == "" {
		return "", ErrCancelled
	}
	return strings.TrimSpace(s), nil
}

// Confirm asks a yes/no question. def is the answer Enter gives: true for
// safe steps ([Y/n]), false for anything that removes or stops something
// ([y/N]).
func Confirm(p Profile, question string, def bool) (bool, error) {
	hint := "[y/N]"
	if def {
		hint = "[Y/n]"
	}
	fmt.Fprintf(p.Out, "  %s %s ", question, p.Bold(hint))
	s, err := readLine(p)
	if err != nil {
		if errors.Is(err, ErrNotInteractive) {
			fmt.Fprintln(p.Out)
		}
		return false, err
	}
	switch strings.ToLower(s) {
	case "":
		return def, nil
	case "y", "yes":
		return true, nil
	default:
		return false, nil
	}
}

// ConfirmTyped guards a step that cannot be undone: the person must type
// name exactly. Enter alone skips. --yes never answers it; a command that
// runs without a terminal takes the names in a flag instead.
func ConfirmTyped(p Profile, what, name, why string) (bool, error) {
	fmt.Fprintf(p.Out, "\n  %s %s? %s\n", p.Paint(Palette.Danger, "Delete "+what), p.Bold(name), why)
	fmt.Fprintf(p.Out, "  Type its name to delete, or press Enter to skip: ")
	s, err := readLine(p)
	if err != nil {
		return false, err
	}
	return s == name, nil
}

// Item is one menu entry. Command is the plain command it runs, shown in
// the footer so people learn it.
type Item struct {
	Label   string
	Hint    string
	Command string
}

// Select shows a menu and returns the chosen item's index. Keys: arrows or
// j/k move, Enter picks, digits jump, / filters, q or Esc quits.
func Select(p Profile, title string, items []Item) (int, error) {
	if !p.Interactive {
		return -1, ErrNotInteractive
	}
	fd := int(p.In.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		return -1, err
	}
	defer term.Restore(fd, old) //nolint:errcheck // best effort on the way out
	fmt.Fprint(p.Out, "\x1b[?25l")
	defer fmt.Fprint(p.Out, "\x1b[?25h")

	cur, filter, filtering, drawn := 0, "", false, 0
	visible := func() []int {
		var v []int
		for i, it := range items {
			if filter == "" || strings.Contains(strings.ToLower(it.Label+" "+it.Hint), strings.ToLower(filter)) {
				v = append(v, i)
			}
		}
		return v
	}
	draw := func() {
		if drawn > 0 {
			fmt.Fprintf(p.Out, "\x1b[%dA", drawn)
		}
		var lines []string
		lines = append(lines, "  "+title, "")
		v := visible()
		if cur >= len(v) {
			cur = max(len(v)-1, 0)
		}
		lw := 0
		for _, it := range items {
			lw = max(lw, len(it.Label))
		}
		for j, i := range v {
			it := items[i]
			row := " " + pad(it.Label, lw+3) + p.Paint(Palette.Muted, it.Hint) + " "
			if j == cur {
				lines = append(lines, "  "+p.Mark("pick")+p.Highlight(" "+pad(it.Label, lw+3)+it.Hint+" "))
			} else {
				lines = append(lines, "   "+row)
			}
		}
		if len(v) == 0 {
			lines = append(lines, "   "+p.Paint(Palette.Muted, "nothing matches"))
		}
		lines = append(lines, "")
		foot := "↑↓ move   enter open   / filter   q quit"
		if !p.Unicode {
			foot = "up/down move   enter open   / filter   q quit"
		}
		if filtering {
			foot = "filter: " + filter + "_   enter keep   esc clear"
		} else if len(v) > 0 && items[v[cur]].Command != "" {
			foot += "   " + p.Paint(Palette.Accent, items[v[cur]].Command)
		}
		lines = append(lines, "  "+p.Paint(Palette.Muted, foot))
		for i, l := range lines {
			fmt.Fprint(p.Out, "\r\x1b[2K"+l)
			if i < len(lines)-1 {
				fmt.Fprint(p.Out, "\r\n")
			}
		}
		// Clear what a longer earlier frame left below.
		fmt.Fprint(p.Out, "\x1b[J")
		drawn = len(lines) - 1
	}
	finish := func() { fmt.Fprint(p.Out, "\r\n") }

	buf := make([]byte, 8)
	draw()
	for {
		n, err := p.In.Read(buf)
		if err != nil || n == 0 {
			finish()
			return -1, ErrCancelled
		}
		k := string(buf[:n])
		v := visible()
		if filtering {
			switch {
			case k == "\r" || k == "\n":
				filtering = false
			case k == "\x1b":
				filtering, filter = false, ""
			case k == "\x7f" || k == "\b":
				if filter != "" {
					filter = filter[:len(filter)-1]
				}
			case k == "\x03":
				finish()
				return -1, ErrCancelled
			case len(k) == 1 && k[0] >= ' ':
				filter += k
				cur = 0
			}
			draw()
			continue
		}
		switch k {
		case "\x1b[A", "k":
			cur = (cur - 1 + len(v)) % max(len(v), 1)
		case "\x1b[B", "j":
			cur = (cur + 1) % max(len(v), 1)
		case "\r", "\n":
			if len(v) > 0 {
				finish()
				return v[cur], nil
			}
		case "/":
			filtering = true
		case "q", "\x1b", "\x03":
			finish()
			return -1, ErrCancelled
		default:
			if len(k) == 1 && k[0] >= '1' && k[0] <= '9' && int(k[0]-'1') < len(v) {
				cur = int(k[0] - '1')
			}
		}
		draw()
	}
}
