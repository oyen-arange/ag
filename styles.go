package tui

import "github.com/charmbracelet/lipgloss"

// Adaptive colors work on both light and dark terminals.
var (
	cAccent = lipgloss.AdaptiveColor{Light: "#6D28D9", Dark: "#A78BFA"}
	cDim    = lipgloss.AdaptiveColor{Light: "#6B7280", Dark: "#8B95A5"}
	cGreen  = lipgloss.AdaptiveColor{Light: "#15803D", Dark: "#4ADE80"}
	cRed    = lipgloss.AdaptiveColor{Light: "#B91C1C", Dark: "#F87171"}
	cYellow = lipgloss.AdaptiveColor{Light: "#B45309", Dark: "#FBBF24"}
	cCyan   = lipgloss.AdaptiveColor{Light: "#0E7490", Dark: "#22D3EE"}
)

var (
	styleHeader   = lipgloss.NewStyle().Bold(true).Foreground(cAccent)
	styleDim      = lipgloss.NewStyle().Foreground(cDim)
	styleBold     = lipgloss.NewStyle().Bold(true)
	styleUserMark = lipgloss.NewStyle().Bold(true).Foreground(cAccent)
	styleAsstMark = lipgloss.NewStyle().Bold(true).Foreground(cGreen)
	styleTool     = lipgloss.NewStyle().Bold(true).Foreground(cYellow)
	styleError    = lipgloss.NewStyle().Foreground(cRed)
	styleInfo     = lipgloss.NewStyle().Foreground(cDim).Italic(true)
	styleWarn     = lipgloss.NewStyle().Bold(true).Foreground(cYellow)
	styleYolo     = lipgloss.NewStyle().Bold(true).Foreground(cRed)

	styleInputBox = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(cAccent).
			Padding(0, 1)

	styleModal = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(cYellow).
			Padding(0, 1)

	stylePicker = lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(cAccent).
			Padding(0, 1)

	styleDiffAdd  = lipgloss.NewStyle().Foreground(cGreen)
	styleDiffDel  = lipgloss.NewStyle().Foreground(cRed)
	styleDiffHunk = lipgloss.NewStyle().Foreground(cCyan)
	styleDiffMeta = lipgloss.NewStyle().Bold(true).Foreground(cDim)
	styleSelected = lipgloss.NewStyle().Bold(true).Foreground(cAccent)
)
