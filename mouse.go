package main

import (
	"strings"

	tea "charm.land/bubbletea/v2"
)

const wheelStep = 3

// click selects the line under the pointer. A click on the selected job opens
// it, a click on a section title folds it, and a right click goes back.
func (m *tui) click(msg tea.Mouse) tea.Cmd {
	if m.ask != nil || m.confirm != "" {
		return nil // only a key may answer a question
	}
	if msg.Button == tea.MouseRight {
		if m.screen == screenJobs {
			return nil
		}
		return m.key("esc")
	}
	line := msg.Y - len(m.header())
	if m.hasPanel() && msg.X >= m.listWidth() {
		return nil
	}
	if msg.Button != tea.MouseLeft || line < 0 || line >= m.bodyHeight() {
		return nil
	}
	if m.screen == screenForm {
		if line < len(m.form.fields) {
			m.form.at = line
		}
		return nil
	}
	if !m.isList() {
		return nil
	}
	rows := m.rows()
	at := m.top[m.screen] + line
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
	for range wheelStep {
		m.key(k)
	}
	return nil
}
