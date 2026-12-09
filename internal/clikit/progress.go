// Code synced from orimovo/standards@563820b701dd cli/go/clikit by cli/sync.sh. DO NOT EDIT.

package clikit

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// Bar shows progress toward a known total. On a terminal it redraws one
// line in place; otherwise it prints the label once and a line at each
// quarter, so logs stay short. Safe for one writer goroutine plus Done.
type Bar struct {
	p       Profile
	label   string
	total   int64
	bytes   bool
	cur     int64
	start   time.Time
	last    time.Time
	quarter int
	mu      sync.Mutex
	done    bool
}

// NewBar starts a bar. Set bytes when total counts bytes, to show sizes
// and a rate.
func NewBar(p Profile, label string, total int64, bytes bool) *Bar {
	b := &Bar{p: p, label: label, total: total, bytes: bytes, start: time.Now()}
	if !b.live() {
		fmt.Fprintf(p.Out, "  %s…\n", label)
	}
	b.draw(true)
	return b
}

func (b *Bar) live() bool { return b.p.TTY }

// Add moves the bar forward by n.
func (b *Bar) Add(n int64) { b.Set(b.cur + n) }

// Set moves the bar to v.
func (b *Bar) Set(v int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.done {
		return
	}
	b.cur = min(v, b.total)
	b.draw(false)
}

// Writer returns an io.Writer that advances the bar by what passes through
// it, for io.Copy(io.MultiWriter(dst, bar.Writer()), src).
func (b *Bar) Writer() io.Writer { return barWriter{b} }

type barWriter struct{ b *Bar }

func (w barWriter) Write(p []byte) (int, error) { w.b.Add(int64(len(p))); return len(p), nil }

// Done finishes the bar with a closing note, such as "done" or "18.1 MB".
func (b *Bar) Done(note string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.done {
		return
	}
	b.done = true
	if b.live() {
		fmt.Fprintf(b.p.Out, "\x1b[2K\x1b[G  %s  %s %s\n", pad(b.label, 10), b.cells(1), b.p.Paint(Palette.OK, note))
		return
	}
	fmt.Fprintf(b.p.Out, "  %s %s %s\n", b.p.Mark("ok"), b.label, note)
}

// Fail finishes the bar with an error note.
func (b *Bar) Fail(note string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.done {
		return
	}
	b.done = true
	if b.live() {
		fmt.Fprint(b.p.Out, "\x1b[2K\x1b[G")
	}
	fmt.Fprintf(b.p.Out, "  %s %s %s\n", b.p.Mark("fail"), b.label, b.p.Paint(Palette.Danger, note))
}

func (b *Bar) frac() float64 {
	if b.total <= 0 {
		return 0
	}
	return float64(b.cur) / float64(b.total)
}

func (b *Bar) draw(first bool) {
	f := b.frac()
	if !b.live() {
		q := int(f * 4)
		if q > b.quarter && q < 4 {
			b.quarter = q
			fmt.Fprintf(b.p.Out, "  %s %d%%\n", b.label, q*25)
		}
		return
	}
	now := time.Now()
	if !first && now.Sub(b.last) < 80*time.Millisecond && b.cur < b.total {
		return
	}
	b.last = now
	info := fmt.Sprintf("%3d%%", int(f*100))
	if b.bytes {
		info += "  " + b.p.Paint(Palette.Muted, fmt.Sprintf("%s/%s", Size(b.cur), Size(b.total)))
		if el := now.Sub(b.start).Seconds(); el > 0.5 {
			info += "  " + b.p.Paint(Palette.Muted, Size(int64(float64(b.cur)/el))+"/s")
		}
	}
	fmt.Fprintf(b.p.Out, "\x1b[2K\x1b[G  %s  %s %s", pad(b.label, 10), b.cells(f), info)
}

// cells is the 20-cell bar itself.
func (b *Bar) cells(f float64) string {
	const w = 20
	n := int(f*w + 0.5)
	full, empty := "█", "░"
	if !b.p.Unicode {
		full, empty = "#", "-"
	}
	return b.p.Paint(Palette.Accent, strings.Repeat(full, n)) + b.p.Paint(Palette.Muted, strings.Repeat(empty, w-n))
}

// Spinner shows that something is happening without a known total. Always
// give the reason: "waiting for build / xcode to finish".
type Spinner struct {
	p    Profile
	msg  string
	stop chan struct{}
	wg   sync.WaitGroup
	once sync.Once
}

// Spin starts a spinner. On a non-terminal it prints the message once.
func Spin(p Profile, msg string) *Spinner {
	s := &Spinner{p: p, msg: msg, stop: make(chan struct{})}
	if !p.TTY {
		fmt.Fprintf(p.Out, "  %s %s\n", p.Mark("wait"), msg)
		return s
	}
	frames := []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
	if !p.Unicode {
		frames = []string{"|", "/", "-", "\\"}
	}
	line := Cut(msg, max(p.Width-5, 10)) // a wrapped line could not be redrawn in place
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		for i := 0; ; i++ {
			fmt.Fprintf(p.Out, "\x1b[2K\x1b[G  %s %s", p.Paint(Palette.Accent, frames[i%len(frames)]), line)
			select {
			case <-s.stop:
				return
			case <-t.C:
			}
		}
	}()
	return s
}

// Stop ends the spinner and prints the outcome with an ok or fail mark. It
// may be called again to print more outcomes under the first.
func (s *Spinner) Stop(ok bool, note string) {
	if s.p.TTY {
		s.once.Do(func() {
			close(s.stop)
			s.wg.Wait()
			fmt.Fprint(s.p.Out, "\x1b[2K\x1b[G")
		})
	}
	mark := s.p.Mark("ok")
	if !ok {
		mark = s.p.Mark("fail")
	}
	fmt.Fprintf(s.p.Out, "  %s %s\n", mark, note)
}

// Size formats bytes in binary units: 512 B, 18.1 MiB, 141.7 GiB.
func Size(n int64) string {
	const k = 1024
	if n < k {
		return fmt.Sprintf("%d B", n)
	}
	v, units := float64(n)/k, []string{"KiB", "MiB", "GiB", "TiB"}
	i := 0
	for v >= k && i < len(units)-1 {
		v /= k
		i++
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}

func pad(s string, n int) string {
	if w := visibleWidth(s); w < n {
		return s + strings.Repeat(" ", n-w)
	}
	return s
}
