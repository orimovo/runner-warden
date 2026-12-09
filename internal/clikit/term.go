// Code synced from orimovo/standards@fd45c74e2aa2 cli/go/clikit by cli/sync.sh. DO NOT EDIT.

package clikit

import (
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

// ColorLevel is how much colour the output can show.
type ColorLevel int

// Colour levels, from none to 24-bit.
const (
	NoColor   ColorLevel = iota // plain text
	Color256                    // the xterm 256-colour palette
	TrueColor                   // 24-bit colour
)

// Profile says what an output stream can do. Build it once with Detect and
// pass it to every helper.
type Profile struct {
	Out         io.Writer
	In          *os.File // nil: nothing to read answers from
	Color       ColorLevel
	Unicode     bool
	TTY         bool // stdout is a terminal: redraw lines in place
	Interactive bool // stdin and stdout are both terminals: menus and prompts
	Width       int  // columns; 80 when unknown
}

// Options let flags override detection.
type Options struct {
	NoColor bool // --no-color
	Plain   bool // --plain: no colour, no redraws, no prompts
	Env     func(string) string
}

// Detect inspects in and out and the environment (NO_COLOR, FORCE_COLOR,
// COLORTERM, TERM, LANG/LC_ALL).
func Detect(in, out *os.File, o Options) Profile {
	env := o.Env
	if env == nil {
		env = os.Getenv
	}
	p := Profile{Out: out, Width: 80}
	outTTY := out != nil && term.IsTerminal(int(out.Fd()))
	inTTY := in != nil && term.IsTerminal(int(in.Fd()))
	if inTTY {
		p.In = in
	}
	if outTTY {
		if w, _, err := term.GetSize(int(out.Fd())); err == nil && w > 0 {
			p.Width = w
		}
	}
	p.TTY = outTTY && !o.Plain
	p.Interactive = outTTY && inTTY && !o.Plain
	p.Unicode = unicodeLocale(env)
	p.Color = colorLevel(outTTY, env)
	if o.NoColor || o.Plain {
		p.Color = NoColor
	}
	return p
}

func colorLevel(tty bool, env func(string) string) ColorLevel {
	if env("NO_COLOR") != "" {
		return NoColor
	}
	force := env("FORCE_COLOR")
	if !tty && (force == "" || force == "0") {
		return NoColor
	}
	t := env("TERM")
	if tty && t == "dumb" {
		return NoColor
	}
	ct := strings.ToLower(env("COLORTERM"))
	if ct == "truecolor" || ct == "24bit" || force == "3" {
		return TrueColor
	}
	switch env("TERM_PROGRAM") {
	case "iTerm.app", "WezTerm", "vscode", "ghostty":
		return TrueColor
	}
	return Color256
}

func unicodeLocale(env func(string) string) bool {
	for _, k := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		if v := env(k); v != "" {
			v = strings.ToUpper(v)
			return strings.Contains(v, "UTF-8") || strings.Contains(v, "UTF8")
		}
	}
	// No locale set: modern terminals (and Windows Terminal) speak UTF-8.
	return env("TERM") != "linux"
}
