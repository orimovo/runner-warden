package configsync

import (
	"fmt"
	"strings"
)

// maxDiffLines bounds what Diff prints; config files are a few hundred
// lines, so the full table below is cheap.
const maxDiffLines = 80

// Diff shows the lines of b that differ from a, as "- " and "+ " lines
// with a line of context either side and "@@ line N" headers. "" means
// they are the same.
func Diff(a, b string) string {
	if a == b {
		return ""
	}
	x, y := strings.Split(a, "\n"), strings.Split(b, "\n")
	// Longest common subsequence, from the end.
	lcs := make([][]int, len(x)+1)
	for i := range lcs {
		lcs[i] = make([]int, len(y)+1)
	}
	for i := len(x) - 1; i >= 0; i-- {
		for j := len(y) - 1; j >= 0; j-- {
			if x[i] == y[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	type op struct {
		kind byte // ' ', '-', '+'
		text string
		line int // line in b ('+', ' ') or a ('-')
	}
	var ops []op
	i, j := 0, 0
	for i < len(x) || j < len(y) {
		switch {
		case i < len(x) && j < len(y) && x[i] == y[j]:
			ops = append(ops, op{' ', x[i], j + 1})
			i, j = i+1, j+1
		case i < len(x) && (j == len(y) || lcs[i+1][j] >= lcs[i][j+1]):
			ops = append(ops, op{'-', x[i], i + 1})
			i++
		default:
			ops = append(ops, op{'+', y[j], j + 1})
			j++
		}
	}
	show := make([]bool, len(ops))
	for k, o := range ops {
		if o.kind != ' ' {
			for c := max(k-1, 0); c <= min(k+1, len(ops)-1); c++ {
				show[c] = true
			}
		}
	}
	var out strings.Builder
	n, gap := 0, true
	for k, o := range ops {
		if !show[k] {
			gap = true
			continue
		}
		if n == maxDiffLines {
			out.WriteString("  … more changes not shown\n")
			break
		}
		if gap {
			fmt.Fprintf(&out, "@@ line %d\n", o.line)
			gap = false
		}
		fmt.Fprintf(&out, "%c %s\n", o.kind, o.text)
		n++
	}
	return out.String()
}
