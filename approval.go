package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"github.com/nusagent/nusagent/internal/agent"
)

// approvalState is the modal shown before a risky tool call runs.
type approvalState struct {
	req   agent.ApprovalRequest
	reply chan agent.Decision
}

// view renders the modal. width is the full terminal width; maxPreview caps
// the number of preview lines so the modal always fits on screen.
func (a *approvalState) view(width, maxPreview int) string {
	title := styleWarn.Render("⚠ Approval required") + "  " + styleBold.Render(a.req.Title)
	keys := styleBold.Render("[Y]") + "es   " +
		styleBold.Render("[N]") + "o   " +
		styleBold.Render("[A]") + "lways allow " + a.req.Tool + " for this session"
	body := lipgloss.JoinVertical(lipgloss.Left,
		title,
		"",
		colorizeDiff(a.req.Preview, maxPreview),
		"",
		keys,
	)
	w := width - 2
	if w < 20 {
		w = 20
	}
	return styleModal.Width(w).Render(body)
}

// colorizeDiff colors a unified diff (or plain text) and keeps at most
// maxLines lines.
func colorizeDiff(s string, maxLines int) string {
	s = strings.ReplaceAll(s, "\t", "    ")
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	extra := 0
	if maxLines > 0 && len(lines) > maxLines {
		extra = len(lines) - maxLines
		lines = lines[:maxLines]
	}
	out := make([]string, 0, len(lines)+1)
	for _, l := range lines {
		switch {
		case strings.HasPrefix(l, "+++ "), strings.HasPrefix(l, "--- "):
			out = append(out, styleDiffMeta.Render(l))
		case strings.HasPrefix(l, "@@"):
			out = append(out, styleDiffHunk.Render(l))
		case strings.HasPrefix(l, "+"):
			out = append(out, styleDiffAdd.Render(l))
		case strings.HasPrefix(l, "-"):
			out = append(out, styleDiffDel.Render(l))
		default:
			out = append(out, l)
		}
	}
	if extra > 0 {
		out = append(out, styleDim.Render(fmt.Sprintf("… %d more lines", extra)))
	}
	return strings.Join(out, "\n")
}
