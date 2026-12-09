// Code synced from orimovo/standards@563820b701dd cli/go/clikit by cli/sync.sh. DO NOT EDIT.

package clikit

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"time"

	"golang.org/x/term"
)

// ScreenEnv is set for a command a Screen runs, so it draws into the
// screen it is given instead of opening its own (see InScreen).
const ScreenEnv = "CLIKIT_SCREEN"

// InScreen reports whether this process runs inside a Screen: a live view
// then skips entering and leaving the alternate screen itself.
func InScreen() bool { return os.Getenv(ScreenEnv) == "1" }

// Screen takes over the whole terminal, as full-screen tools do: the
// alternate screen (the scrollback is left as it was), no cursor, keys read
// one at a time, a redraw when the window is resized. Close puts the
// terminal back as it was.
type Screen struct {
	p       Profile
	fd      int
	old     *term.State
	resized chan os.Signal
	pending string // keys read but not handed out yet
}

// OpenScreen takes over the terminal. It needs an interactive terminal.
func OpenScreen(p Profile) (*Screen, error) {
	if !p.Interactive {
		return nil, ErrNotInteractive
	}
	s := &Screen{p: p, fd: int(p.In.Fd()), resized: make(chan os.Signal, 1)}
	if err := s.raw(); err != nil {
		return nil, err
	}
	notifyResize(s.resized)
	fmt.Fprint(p.Out, "\x1b[?1049h\x1b[?25l\x1b[H\x1b[2J")
	return s, nil
}

func (s *Screen) raw() error {
	old, err := term.MakeRaw(s.fd)
	if err != nil {
		return err
	}
	s.old = old
	return nil
}

func (s *Screen) cooked() {
	if s.old != nil {
		_ = term.Restore(s.fd, s.old)
		s.old = nil
	}
}

// Close leaves the alternate screen and restores the terminal.
func (s *Screen) Close() {
	s.cooked()
	signal.Stop(s.resized)
	fmt.Fprint(s.p.Out, "\x1b[?25h\x1b[?1049l")
}

// Size is the terminal's width and height (80x24 when unknown).
func (s *Screen) Size() (w, h int) {
	fd := s.fd
	if f, ok := s.p.Out.(*os.File); ok {
		fd = int(f.Fd())
	}
	w, h, err := term.GetSize(fd)
	if err != nil || w <= 0 || h <= 0 {
		return 80, 24
	}
	return w, h
}

// Draw paints a whole frame: top lines from the top, bottom lines pinned to
// the last rows, every line cut to the width and the rest cleared. It writes
// once, so the frame never flickers.
func (s *Screen) Draw(top, bottom []string) {
	w, h := s.Size()
	if len(top)+len(bottom) > h {
		top = top[:max(h-len(bottom), 0)]
	}
	var b strings.Builder
	b.WriteString("\x1b[H")
	for _, l := range top {
		b.WriteString(Cut(l, w) + "\x1b[K\r\n")
	}
	b.WriteString("\x1b[J")
	for i, l := range bottom {
		fmt.Fprintf(&b, "\x1b[%d;1H%s\x1b[K", h-len(bottom)+i+1, Cut(l, w))
	}
	fmt.Fprint(s.p.Out, b.String())
}

// Resize is the key Key returns when the window changed size.
const Resize = "\x00resize"

// Key waits for a key and returns it, or Resize when the window changed
// size. Arrow keys come as their escape sequences ("\x1b[A").
func (s *Screen) Key() (string, error) {
	buf := make([]byte, 64)
	for {
		if s.pending != "" {
			k, rest := splitKey(s.pending)
			s.pending = rest
			return k, nil
		}
		select {
		case <-s.resized:
			return Resize, nil
		default:
		}
		ready, err := waitInput(s.fd, 100*time.Millisecond)
		if err != nil {
			return "", err
		}
		if !ready {
			continue
		}
		n, err := s.p.In.Read(buf)
		if err != nil || n == 0 {
			return "", ErrCancelled
		}
		s.pending += string(buf[:n])
	}
}

// splitKey takes the first key off a run of input: an escape sequence
// (arrows are "\x1b[A" or "\x1bOA"), or one character.
func splitKey(in string) (key, rest string) {
	if len(in) >= 3 && in[0] == '\x1b' && (in[1] == '[' || in[1] == 'O') {
		for i := 2; i < len(in); i++ {
			if c := in[i]; (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '~' {
				return in[:i+1], in[i+1:]
			}
		}
		return in, ""
	}
	for i := range in {
		if i > 0 {
			return in[:i], in[i:]
		}
	}
	return in, ""
}

// Menu shows a full-screen menu under header and returns the chosen item's
// index, or ErrCancelled. On a short terminal the header loses its logo and
// the rows scroll.
func (s *Screen) Menu(header func(compact bool) []string, title string, items []Item) (int, error) {
	m := &menu{p: s.p, title: title, items: items}
	for {
		_, h := s.Size()
		head := header(false)
		if len(head)+len(items)+6 > h {
			head = header(true)
		}
		top := append(append([]string{""}, head...), "")
		rows := max(h-len(top)-2-3, 1) // title + gap, footer + gap
		top = append(top, m.lines(rows)...)
		s.Draw(top, []string{"", "  " + m.footer()})
		k, err := s.Key()
		if err != nil {
			return -1, err
		}
		if k == Resize {
			continue
		}
		if pick, done := m.key(k); done {
			if pick < 0 {
				return -1, ErrCancelled
			}
			return pick, nil
		}
	}
}

// Run runs a command inside the screen: the screen is cleared and handed
// to it with the cursor on, then, when it ends, the person reads its output
// and presses Enter to go back (true) or q to quit (false). Ctrl-C stops
// the command, not this program. The command gets ScreenEnv, so a live view
// draws here instead of opening its own screen.
//
// When the command fails, the last line it wrote to stderr (or why it
// could not start) is pinned above the footer in the danger colour, so the reason
// stays on screen even if the command cleared it or printed nothing else.
func (s *Screen) Run(cmd *exec.Cmd) (back bool, err error) {
	s.cooked()
	fmt.Fprint(s.p.Out, "\x1b[H\x1b[2J\x1b[?25h")
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = append(cmd.Env, ScreenEnv+"=1")
	tail := &tailWriter{}
	if cmd.Stdin == nil {
		cmd.Stdin, cmd.Stdout, cmd.Stderr = s.p.In, s.p.Out, io.MultiWriter(s.p.Out, tail)
	}
	ints := make(chan os.Signal, 1)
	signal.Notify(ints, os.Interrupt)
	runErr := cmd.Run()
	signal.Stop(ints)
	// Keep what the command printed on screen. (Re-entering the alternate
	// screen here would clear it: ?1049h wipes the alternate buffer even
	// when already on it, which left a blank page with only the footer.)
	fmt.Fprint(s.p.Out, "\x1b[?25l")
	if err := s.raw(); err != nil {
		return false, err
	}
	foot := s.p.Paint(Palette.Muted, "enter back to the menu   q quit")
	failed := failure(runErr, tail.last())
	for {
		w, h := s.Size()
		if failed != "" {
			fmt.Fprintf(s.p.Out, "\x1b[%d;1H\x1b[2K  %s %s", h-1, s.p.Mark("fail"), s.p.Paint(Palette.Danger, Cut(failed, max(w-6, 10))))
		}
		fmt.Fprintf(s.p.Out, "\x1b[%d;1H\x1b[2K  %s", h, foot)
		k, err := s.Key()
		if err != nil {
			return false, err
		}
		switch k {
		case "\r", "\n", " ", "\x1b", "b":
			return true, nil
		case "q", "\x03":
			return false, nil
		}
	}
}

// failure is what to pin on screen after a command: its last stderr line
// when it failed, why it could not start, or "".
func failure(runErr error, lastStderr string) string {
	if runErr == nil {
		return ""
	}
	if lastStderr != "" {
		return lastStderr
	}
	var exit *exec.ExitError
	if errors.As(runErr, &exit) {
		return "" // it said why on stdout, or chose its exit status
	}
	return runErr.Error()
}

// tailWriter keeps the end of what was written to it.
type tailWriter struct{ b []byte }

const tailMax = 4096

func (t *tailWriter) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > tailMax {
		t.b = t.b[len(t.b)-tailMax:]
	}
	return len(p), nil
}

// last is the last line with text in it, without colour codes or the
// carriage returns of redrawn lines.
func (t *tailWriter) last() string {
	lines := strings.Split(strings.ReplaceAll(string(t.b), "\r", "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(stripANSI(lines[i])); l != "" {
			return l
		}
	}
	return ""
}

func stripANSI(s string) string {
	var b strings.Builder
	esc := false
	for _, r := range s {
		switch {
		case esc:
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
				esc = false
			}
		case r == '\x1b':
			esc = true
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Cut shortens s to width visible cells, keeping its colour codes, and
// resets colour after a cut.
func Cut(s string, width int) string {
	if visibleWidth(s) <= width {
		return s
	}
	var b strings.Builder
	n, esc := 0, false
	for _, r := range s {
		switch {
		case esc:
			b.WriteRune(r)
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
				esc = false
			}
			continue
		case r == '\x1b':
			esc = true
			b.WriteRune(r)
			continue
		}
		if n >= width {
			continue
		}
		b.WriteRune(r)
		n++
	}
	return b.String() + "\x1b[0m"
}
