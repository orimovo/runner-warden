// Code synced from orimovo/standards@e45ccd948393 cli/go/clikit by cli/sync.sh. DO NOT EDIT.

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

// Select shows a menu inline and returns the chosen item's index. Keys:
// arrows or j/k move, Enter picks, digits jump, / filters, q or Esc quits.
// A full-screen program uses Screen.Menu instead.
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

	m := &menu{p: p, title: title, items: items}
	drawn := 0
	draw := func() {
		if drawn > 0 {
			fmt.Fprintf(p.Out, "\x1b[%dA", drawn)
		}
		lines := append(m.lines(0), "", "  "+m.footer())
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
	buf := make([]byte, 8)
	draw()
	for {
		n, err := p.In.Read(buf)
		if err != nil || n == 0 {
			fmt.Fprint(p.Out, "\r\n")
			return -1, ErrCancelled
		}
		for in := string(buf[:n]); in != ""; {
			var k string
			k, in = splitKey(in)
			if pick, done := m.key(k); done {
				fmt.Fprint(p.Out, "\r\n")
				if pick < 0 {
					return -1, ErrCancelled
				}
				return pick, nil
			}
		}
		draw()
	}
}

// menu is Select's and Screen.Menu's state: the cursor, the filter, and
// what each key does.
type menu struct {
	p         Profile
	title     string
	items     []Item
	cur       int
	filter    string
	filtering bool
}

func (m *menu) visible() []int {
	var v []int
	for i, it := range m.items {
		if m.filter == "" || strings.Contains(strings.ToLower(it.Label+" "+it.Hint), strings.ToLower(m.filter)) {
			v = append(v, i)
		}
	}
	return v
}

// lines is the title and the rows. With maxRows > 0 only that many rows
// show, scrolled to keep the cursor in view.
func (m *menu) lines(maxRows int) []string {
	p := m.p
	lines := []string{"  " + m.title, ""}
	v := m.visible()
	if m.cur >= len(v) {
		m.cur = max(len(v)-1, 0)
	}
	lw := 0
	for _, it := range m.items {
		lw = max(lw, len(it.Label))
	}
	first, last := 0, len(v)
	if maxRows > 0 && len(v) > maxRows {
		first = min(max(m.cur-maxRows/2, 0), len(v)-maxRows)
		last = first + maxRows
	}
	for j := first; j < last; j++ {
		it := m.items[v[j]]
		if j == m.cur {
			lines = append(lines, "  "+p.Mark("pick")+p.Highlight(" "+pad(it.Label, lw+3)+it.Hint+" "))
		} else {
			lines = append(lines, "    "+pad(it.Label, lw+3)+p.Paint(Palette.Muted, it.Hint)+" ")
		}
	}
	if len(v) == 0 {
		lines = append(lines, "   "+p.Paint(Palette.Muted, "nothing matches"))
	}
	return lines
}

func (m *menu) footer() string {
	p := m.p
	foot := "↑↓ move   enter open   / filter   q quit"
	if !p.Unicode {
		foot = "up/down move   enter open   / filter   q quit"
	}
	v := m.visible()
	if m.filtering {
		foot = "filter: " + m.filter + "_   enter keep   esc clear"
	} else if len(v) > 0 && m.cur < len(v) && m.items[v[m.cur]].Command != "" {
		return p.Paint(Palette.Muted, foot) + "   " + p.Paint(Palette.Accent, m.items[v[m.cur]].Command)
	}
	return p.Paint(Palette.Muted, foot)
}

// key applies one key. done is true when the menu is over: pick is the
// chosen item, or -1 when the person quit.
func (m *menu) key(k string) (pick int, done bool) {
	v := m.visible()
	if m.filtering {
		switch {
		case k == "\r" || k == "\n":
			m.filtering = false
		case k == "\x1b":
			m.filtering, m.filter = false, ""
		case k == "\x7f" || k == "\b":
			if m.filter != "" {
				m.filter = m.filter[:len(m.filter)-1]
			}
		case k == "\x03":
			return -1, true
		case len(k) == 1 && k[0] >= ' ':
			m.filter += k
			m.cur = 0
		}
		return 0, false
	}
	switch k {
	case "\x1b[A", "\x1bOA", "k":
		m.cur = (m.cur - 1 + len(v)) % max(len(v), 1)
	case "\x1b[B", "\x1bOB", "j":
		m.cur = (m.cur + 1) % max(len(v), 1)
	case "\r", "\n":
		if len(v) > 0 {
			return v[m.cur], true
		}
	case "/":
		m.filtering = true
	case "q", "\x1b", "\x03":
		return -1, true
	default:
		if len(k) == 1 && k[0] >= '1' && k[0] <= '9' && int(k[0]-'1') < len(v) {
			m.cur = int(k[0] - '1')
		}
	}
	return 0, false
}
