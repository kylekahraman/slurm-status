package main

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

type spot struct{ line, x int }

// pick is log text that the mouse selects, on the log screen or in the panel.
type pick struct {
	from, to spot
	held     bool // the button is still down, so the text must stand still
	moved    bool
	side     bool
	panel    []string // the panel as it was at the click
	text     []string // whole log lines behind those in the panel
	row      int      // of the panel, where text begins
	task     string   // whose log a mere click opens
}

// startPick begins a selection in the log. It is none yet if the mouse does
// not move.
func (m *tui) startPick(msg tea.Mouse) {
	p := &pick{held: true, side: m.screen != screenLog}
	if p.side {
		p.panel, p.text, p.row, p.task = m.sideDrawn, m.sideText, m.logRow+1, m.peeks[m.peekID].task
	}
	m.pick = p
	if len(m.pickLines()) == 0 {
		m.pick = nil
		return
	}
	p.from = m.spotAt(msg.X, msg.Y)
	p.to = p.from
}

func (m *tui) pickLines() []string {
	if m.pick.side {
		return m.pick.text
	}
	return m.lines
}

// pickLeft is the screen column where the text begins.
func (m *tui) pickLeft() int {
	if m.pick.side {
		return m.listWidth() + 2
	}
	return 0
}

func (m *tui) spotAt(x, y int) spot {
	line := y - len(m.header())
	if m.pick.side {
		line -= m.pick.row
	} else {
		line = min(max(0, line), m.bodyHeight()-1) + max(0, len(m.lines)-m.scroll-m.bodyHeight())
	}
	return spot{min(max(0, line), len(m.pickLines())-1), max(0, x-m.pickLeft())}
}

// movePick takes the selection to the pointer, and scrolls at the edges.
func (m *tui) movePick(msg tea.Mouse) {
	p := m.pick
	if p == nil || !p.held {
		return
	}
	if !p.side {
		if line := msg.Y - len(m.header()); line < 0 {
			m.keyText("up")
		} else if line >= m.bodyHeight() {
			m.keyText("down")
		}
	}
	p.to = m.spotAt(msg.X, msg.Y)
	p.moved = p.moved || p.to != p.from
}

// endPick copies the selection. Without one it was a click, which opens the
// log of the panel.
func (m *tui) endPick() tea.Cmd {
	p := m.pick
	if p == nil || !p.held {
		return nil
	}
	p.held = false
	if !p.moved {
		m.pick = nil
		if p.side {
			return m.openLog(p.task)
		}
		return nil
	}
	text := m.picked()
	if text == "" {
		m.pick = nil
		return nil
	}
	m.notice = "copied " + plural(utf8.RuneCountInString(text), "character")
	if n := strings.Count(text, "\n"); n > 0 {
		m.notice = fmt.Sprintf("copied %d lines", n+1)
	}
	return tea.SetClipboard(text)
}

// span tells which columns of a line are selected. The last column of the
// screen stands for the rest of the line, which may be cut off there.
func (m *tui) span(line int) (from, to int, ok bool) {
	p := m.pick
	if p == nil || !p.moved {
		return 0, 0, false
	}
	a, b := p.from, p.to
	if b.line < a.line || b.line == a.line && b.x < a.x {
		a, b = b, a
	}
	if line < a.line || line > b.line {
		return 0, 0, false
	}
	to = math.MaxInt32
	if line == a.line {
		from = a.x
	}
	if line == b.line && b.x+m.pickLeft() < m.width-1 {
		to = b.x + 1
	}
	return from, to, true
}

// picked is the selected text. Lines that were only wrapped stay whole.
func (m *tui) picked() string {
	var b strings.Builder
	first := true
	for i, l := range m.pickLines() {
		from, to, ok := m.span(i)
		if !ok {
			continue
		}
		if !first {
			_, begins := slices.BinarySearch(m.log.starts, i)
			if m.pick.side || begins {
				b.WriteByte('\n')
			}
		}
		first = false
		b.WriteString(cutCells(ansi.Strip(l), from, to))
	}
	return b.String()
}

func cutCells(s string, from, to int) string {
	to = min(to, ansi.StringWidth(s))
	if from >= to {
		return ""
	}
	return ansi.Cut(s, from, to)
}

// paintPick marks the selected part of a line that is on screen.
func (m *tui) paintPick(line int, s string) string {
	from, to, ok := m.span(line)
	if !ok {
		return s
	}
	width := ansi.StringWidth(s)
	mid := cutCells(ansi.Strip(s), from, to)
	if mid == "" {
		return s
	}
	return cutCells(s, 0, from) + color("\x1b[30;46m", mid) + cutCells(s, min(to, width), width)
}

// panelLines is the panel, which stands still while text in it is selected.
func (m *tui) panelLines(width, height int) []string {
	if m.pick == nil || !m.pick.side {
		m.sideDrawn = m.side(width, height)
		return m.sideDrawn
	}
	out := slices.Clone(m.pick.panel)
	for i := m.pick.row; i < len(out); i++ {
		out[i] = m.paintPick(i-m.pick.row, out[i])
	}
	return out
}

// dropPick forgets a selection whose text is about to change.
func (m *tui) dropPick() {
	if m.pick != nil && !m.pick.held {
		m.pick = nil
	}
}
