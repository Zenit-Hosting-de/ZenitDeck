package firewall

import (
	"fmt"
	"strings"
)

// maxDiffLines bounds per-side input lines and maxDiffCells bounds the LCS
// table size ((n+1)*(m+1) int32 entries, at most ~1 MiB); larger inputs fall
// back to a bounded replacement diff.
const (
	maxDiffLines = 4000
	maxDiffCells = 250_000
)

// unifiedDiff returns a unified diff (3 lines of context) of a and b, or ""
// if they are equal.
func unifiedDiff(nameA, nameB, a, b string) string {
	if a == b {
		return ""
	}
	la, lb := splitLines(a), splitLines(b)
	ops := diffOps(la, lb)
	var out strings.Builder
	fmt.Fprintf(&out, "--- %s\n+++ %s\n", nameA, nameB)
	const ctx = 3
	i := 0
	for i < len(ops) {
		if ops[i].kind == ' ' {
			i++
			continue
		}
		start := max(i-ctx, 0)
		end := i
		for end < len(ops) {
			if ops[end].kind != ' ' {
				end++
				continue
			}
			run := end
			for run < len(ops) && ops[run].kind == ' ' {
				run++
			}
			if run-end > 2*ctx || run == len(ops) {
				end = min(end+ctx, len(ops))
				break
			}
			end = run
		}
		aStart, bStart, aLen, bLen := 0, 0, 0, 0
		for k := 0; k < start; k++ {
			if ops[k].kind != '+' {
				aStart++
			}
			if ops[k].kind != '-' {
				bStart++
			}
		}
		for k := start; k < end; k++ {
			if ops[k].kind != '+' {
				aLen++
			}
			if ops[k].kind != '-' {
				bLen++
			}
		}
		fmt.Fprintf(&out, "@@ -%d,%d +%d,%d @@\n", aStart+1, aLen, bStart+1, bLen)
		for k := start; k < end; k++ {
			out.WriteByte(ops[k].kind)
			out.WriteString(ops[k].line)
			out.WriteByte('\n')
		}
		i = end
	}
	return out.String()
}

type diffOp struct {
	kind byte
	line string
}

func splitLines(s string) []string {
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func fallbackDiff(a, b []string) []diffOp {
	na := min(len(a), maxDiffLines)
	nb := min(len(b), maxDiffLines)
	ops := make([]diffOp, 0, na+nb+2)
	for _, l := range a[:na] {
		ops = append(ops, diffOp{'-', l})
	}
	if len(a) > na {
		ops = append(ops, diffOp{'-', fmt.Sprintf("... (%d lines truncated)", len(a)-na)})
	}
	for _, l := range b[:nb] {
		ops = append(ops, diffOp{'+', l})
	}
	if len(b) > nb {
		ops = append(ops, diffOp{'+', fmt.Sprintf("... (%d lines truncated)", len(b)-nb)})
	}
	return ops
}

func diffOps(a, b []string) []diffOp {
	n, m := len(a), len(b)
	if n > maxDiffLines || m > maxDiffLines || (n+1)*(m+1) > maxDiffCells {
		return fallbackDiff(a, b)
	}
	width := m + 1
	lcs := make([]int32, (n+1)*width)
	for i := n - 1; i >= 0; i-- {
		row := i * width
		nextRow := row + width
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[row+j] = lcs[nextRow+j+1] + 1
			} else {
				lcs[row+j] = max(lcs[nextRow+j], lcs[row+j+1])
			}
		}
	}
	var ops []diffOp
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			ops = append(ops, diffOp{' ', a[i]})
			i++
			j++
		case lcs[(i+1)*width+j] >= lcs[i*width+j+1]:
			ops = append(ops, diffOp{'-', a[i]})
			i++
		default:
			ops = append(ops, diffOp{'+', b[j]})
			j++
		}
	}
	for ; i < n; i++ {
		ops = append(ops, diffOp{'-', a[i]})
	}
	for ; j < m; j++ {
		ops = append(ops, diffOp{'+', b[j]})
	}
	return ops
}
