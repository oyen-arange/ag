package tools

import (
	"fmt"
	"strings"
)

type diffOp struct {
	kind  byte // ' ', '-', '+'
	text  string
	oldNo int
	newNo int
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}

// UnifiedDiff renders a git-style unified diff (3 lines of context) between
// oldText and newText. isNew labels the old side as /dev/null.
func UnifiedDiff(path, oldText, newText string, isNew bool) string {
	if oldText == newText {
		return "(no changes)"
	}
	a, b := splitLines(oldText), splitLines(newText)

	// Trim the common prefix/suffix so the LCS only runs on the changed core.
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	midA, midB := a[pre:len(a)-suf], b[pre:len(b)-suf]

	const ctx = 3
	startCtx := pre - ctx
	if startCtx < 0 {
		startCtx = 0
	}
	var ops []diffOp
	for _, l := range a[startCtx:pre] {
		ops = append(ops, diffOp{kind: ' ', text: l})
	}
	ops = append(ops, lcsOps(midA, midB)...)
	endCtx := len(a) - suf + ctx
	if endCtx > len(a) {
		endCtx = len(a)
	}
	for _, l := range a[len(a)-suf : endCtx] {
		ops = append(ops, diffOp{kind: ' ', text: l})
	}

	// Number the lines.
	oi, ni := startCtx+1, startCtx+1
	for i := range ops {
		ops[i].oldNo, ops[i].newNo = oi, ni
		switch ops[i].kind {
		case ' ':
			oi++
			ni++
		case '-':
			oi++
		case '+':
			ni++
		}
	}

	// Group changes into hunks with context.
	type span struct{ lo, hi int }
	var spans []span
	for i, op := range ops {
		if op.kind == ' ' {
			continue
		}
		lo, hi := i-ctx, i+ctx
		if lo < 0 {
			lo = 0
		}
		if hi > len(ops)-1 {
			hi = len(ops) - 1
		}
		if n := len(spans); n > 0 && lo <= spans[n-1].hi+1 {
			spans[n-1].hi = hi
		} else {
			spans = append(spans, span{lo, hi})
		}
	}

	var sb strings.Builder
	if isNew {
		sb.WriteString("--- /dev/null\n")
	} else {
		fmt.Fprintf(&sb, "--- a/%s\n", path)
	}
	fmt.Fprintf(&sb, "+++ b/%s\n", path)
	for _, sp := range spans {
		oc, nc := 0, 0
		for _, op := range ops[sp.lo : sp.hi+1] {
			if op.kind != '+' {
				oc++
			}
			if op.kind != '-' {
				nc++
			}
		}
		fmt.Fprintf(&sb, "@@ -%d,%d +%d,%d @@\n", ops[sp.lo].oldNo, oc, ops[sp.lo].newNo, nc)
		for _, op := range ops[sp.lo : sp.hi+1] {
			sb.WriteByte(op.kind)
			sb.WriteString(op.text)
			sb.WriteByte('\n')
		}
	}
	return strings.TrimRight(sb.String(), "\n")
}

// lcsOps computes a minimal line diff with a classic LCS table. For very large
// inputs it degrades to "delete everything, add everything".
func lcsOps(a, b []string) []diffOp {
	n, m := len(a), len(b)
	if n == 0 && m == 0 {
		return nil
	}
	if n*m > 4_000_000 {
		ops := make([]diffOp, 0, n+m)
		for _, l := range a {
			ops = append(ops, diffOp{kind: '-', text: l})
		}
		for _, l := range b {
			ops = append(ops, diffOp{kind: '+', text: l})
		}
		return ops
	}
	w := m + 1
	dp := make([]int32, (n+1)*w)
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i*w+j] = dp[(i+1)*w+j+1] + 1
			} else if dp[(i+1)*w+j] >= dp[i*w+j+1] {
				dp[i*w+j] = dp[(i+1)*w+j]
			} else {
				dp[i*w+j] = dp[i*w+j+1]
			}
		}
	}
	ops := make([]diffOp, 0, n+m)
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			ops = append(ops, diffOp{kind: ' ', text: a[i]})
			i++
			j++
		case dp[(i+1)*w+j] >= dp[i*w+j+1]:
			ops = append(ops, diffOp{kind: '-', text: a[i]})
			i++
		default:
			ops = append(ops, diffOp{kind: '+', text: b[j]})
			j++
		}
	}
	for ; i < n; i++ {
		ops = append(ops, diffOp{kind: '-', text: a[i]})
	}
	for ; j < m; j++ {
		ops = append(ops, diffOp{kind: '+', text: b[j]})
	}
	return ops
}
