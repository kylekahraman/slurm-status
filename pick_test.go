package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// dragOver selects and returns what went to the clipboard.
func dragOver(m *tui, x1, y1, x2, y2 int) string {
	m.View()
	m.Update(tea.MouseClickMsg{Button: tea.MouseLeft, X: x1, Y: y1})
	m.Update(tea.MouseMotionMsg{Button: tea.MouseLeft, X: x2, Y: y2})
	cmd := m.endPick()
	if cmd == nil {
		return ""
	}
	return fmt.Sprint(cmd())
}

func TestSelectInLog(t *testing.T) {
	initColors(true)
	defer initColors(false)
	m := &tui{width: 40, height: 12, screen: screenLog, logPath: "/x/a.out"}
	long := "Error: " + strings.Repeat("abcdefghi ", 6) + "end"
	m.log = logView{raw: []string{"first line", long, "grün 日本 x"}, hit: -1}
	m.layout()
	top := len(m.header())
	if got := dragOver(m, 6, top, 5, top+1); got != "line\nError:" {
		t.Errorf("two lines: %q", got)
	}
	view := m.View().Content
	if !strings.Contains(view, "\x1b[30;46mline") || !strings.Contains(ansi.Strip(view), "first line\nError: abc") || !strings.Contains(m.notice, "copied 2 lines") {
		t.Errorf("mark: %q, notice %q", view, m.notice)
	}
	if after := strings.Split(view, "\n")[top+1]; !strings.Contains(after, "\x1b[31m") {
		t.Errorf("the rest of the line must stay red: %q", after)
	}
	m.key("esc")
	if m.pick != nil || m.screen != screenLog {
		t.Error("esc must first remove the mark")
	}
	if got := dragOver(m, 5, top+1, 0, top+1); got != "Error:" {
		t.Errorf("backwards: %q", got)
	}
	if got := dragOver(m, 0, top+1, 39, top+1); got != long {
		t.Errorf("the right edge takes the rest: %q", got)
	}
	if got := dragOver(m, 5, top+2, 8, top+2); got != "日本" {
		t.Errorf("wide letters: %q", got)
	}
	m.key("w")
	if got := dragOver(m, 0, top+1, 39, top+2); got != long {
		t.Errorf("a wrapped line is one line: %q", got)
	}
	if got := dragOver(m, 3, top, 3, top); got != "" || m.pick != nil {
		t.Errorf("a click selects nothing: %q", got)
	}

	// The log stands still only while the button is down.
	m.click(tea.Mouse{Button: tea.MouseLeft, X: 0, Y: top})
	grown := logMsg{path: "/x/a.out", size: 9, written: time.Now(), lines: []string{"a", "b"}}
	m.showLog(grown)
	if len(m.log.raw) != 3 {
		t.Error("the log changed under the pointer")
	}
	m.Update(tea.MouseReleaseMsg{})
	m.showLog(grown)
	if len(m.log.raw) != 2 {
		t.Error("the log must go on")
	}
}

func TestSelectInPanel(t *testing.T) {
	m := sideTUI()
	long := strings.Repeat("0123456789", 20)
	m.sel[screenJobs] = row{key: "done 9", id: "9"}
	m.peekID = "9"
	m.peeks["9"] = peek{task: "9", path: "/x/9.out", log: []string{"one two", long, "last"}, use: "-"}
	m.View()
	x, y := m.listWidth()+2, len(m.header())+m.logRow+1
	if got := dragOver(m, x+4, y, x+3, y+2); got != "two\n"+long+"\nlast" {
		t.Errorf("got %q", got)
	}
	if m.screen != screenJobs {
		t.Error("selecting must not open the log")
	}
	m.Update(tea.MouseClickMsg{Button: tea.MouseLeft, X: x, Y: y})
	m.Update(tea.MouseReleaseMsg{})
	if m.screen != screenLog {
		t.Error("a click must open the log")
	}
}
