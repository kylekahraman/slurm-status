package main

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

const wheelStep = 3

// drag moves the line between the list and the panel.
func (m *tui) drag(x int) {
	if m.dragging && m.hasPanel() {
		m.resize(x * 100 / m.width)
	}
}

func (m *tui) resize(percent int) { m.split = min(75, max(25, percent)) }

// click selects the line under the pointer. A click on the selected job opens
// it, a click on a section title folds it, and a right click goes back.
func (m *tui) click(msg tea.Mouse) tea.Cmd {
	word := m.wordAt(msg.X, msg.Y)
	if msg.Button == tea.MouseLeft {
		m.pick = nil
	}
	if m.ask != nil || m.confirm != "" {
		// Only a button answers a question, not a click somewhere else.
		if msg.Button == tea.MouseLeft && m.box.has(msg.X, msg.Y) && (word == "y yes" || word == "n no") {
			return m.key(word[:1])
		}
		return nil
	}
	if m.screen == screenText {
		if msg.Button == tea.MouseRight || !m.box.has(msg.X, msg.Y) {
			return m.key("esc")
		}
		return nil
	}
	if msg.Button == tea.MouseRight {
		if m.screen == screenJobs {
			return nil
		}
		return m.key("esc")
	}
	if msg.Button == tea.MouseLeft && msg.Y < len(m.header()) {
		return m.clickTop(word)
	}
	if msg.Button == tea.MouseLeft && msg.Y == m.height-1 {
		return m.clickHint(word)
	}
	line := msg.Y - len(m.header())
	if m.hasPanel() && msg.X >= m.listWidth()-1 {
		m.dragging = msg.Button == tea.MouseLeft && msg.X <= m.listWidth()+1
		if log := msg.Y - len(m.header()) - m.logRow; !m.dragging && msg.Button == tea.MouseLeft && m.logRow >= 0 && log >= 0 && msg.Y < m.height-2 {
			if log > 0 {
				m.startPick(msg) // without a move it opens the log
				return nil
			}
			return m.openLog(m.peeks[m.peekID].task)
		}
		return nil
	}
	if msg.Button != tea.MouseLeft || line < 0 || line >= m.bodyHeight() {
		return nil
	}
	if m.screen == screenLog {
		m.startPick(msg)
		return nil
	}
	if m.screen == screenForm {
		return m.clickForm(line, word)
	}
	if !m.isList() {
		return nil
	}
	rows := m.rows()
	at := m.top[m.screen] + line
	if at < len(rows) && m.screen == screenTasks && strings.HasPrefix(ansi.Strip(rows[at].text), "TASK ") {
		return m.key("s")
	}
	if at >= len(rows) || rows[at].key == "" {
		return nil
	}
	m.notice, m.typing = "", false
	if strings.HasPrefix(rows[at].key, "#") {
		m.fold(rows, at)
		return nil
	}
	if section, ok := strings.CutPrefix(rows[at].key, "+"); ok {
		m.showAll(section, at)
		return nil
	}
	if m.locate(rows) == at {
		return m.key("enter")
	}
	m.sel[m.screen], m.pos[m.screen] = rows[at], at
	return nil
}

func (m *tui) wheel(msg tea.Mouse) tea.Cmd {
	k := "down"
	if msg.Button == tea.MouseWheelUp {
		k = "up"
	} else if msg.Button != tea.MouseWheelDown {
		return nil
	}
	if m.ask != nil || m.confirm != "" {
		return nil
	}
	if m.hasPanel() && msg.X > m.listWidth() {
		step := wheelStep
		if k == "up" {
			step = -step
		}
		m.pick = nil
		m.scrollSide(step)
		return nil
	}
	for range wheelStep {
		if m.screen == screenLog {
			m.keyText(k) // keeps the selected text
			continue
		}
		m.key(k)
	}
	return nil
}
