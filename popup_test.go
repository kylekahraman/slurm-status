package main

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestPopupsAndClicks(t *testing.T) {
	fakeSlurm(t)
	m := &tui{every: time.Hour, width: 140, height: 44, folded: map[string]bool{}, all: map[string]bool{}, reasons: map[string]string{}, subjects: map[string]string{}}
	m.snap = takeSnapshot(nil, "", false, true)
	view := func() string { return ansi.Strip(m.View().Content) }
	click := func(text string) tea.Cmd {
		t.Helper()
		for y, line := range strings.Split(view(), "\n") {
			if before, _, ok := strings.Cut(line, text); ok {
				return m.click(tea.Mouse{Button: tea.MouseLeft, X: ansi.StringWidth(before), Y: y})
			}
		}
		t.Fatalf("%q is not on screen:\n%s", text, view())
		return nil
	}
	m.Update(click("? all keys")())
	if got := view(); m.screen != screenText || !strings.Contains(got, "╭─ keys and mouse") || !strings.Contains(got, "SLURM") || !strings.Contains(got, "MOUSE") {
		t.Fatalf("the keys must lie over the list:\n%s", got)
	}
	for y, line := range strings.Split(view(), "\n") {
		if ansi.StringWidth(line) > 140 {
			t.Errorf("line %d is too wide", y)
		}
	}
	click("MOUSE")
	if m.screen != screenText {
		t.Error("a click into the pop-up must not close it")
	}
	m.click(tea.Mouse{Button: tea.MouseLeft, X: 1, Y: 20})
	if m.screen != screenJobs {
		t.Error("a click outside must close it")
	}
	click("2 failed")
	if m.selected().key != "#FAILED" {
		t.Errorf("the top bar must jump to the section, got %q", m.selected().key)
	}
	m.confirm = "100"
	click("n no")
	if m.confirm != "" || m.notice != "not cancelled" {
		t.Error("the no button must answer")
	}
	m.screen, m.array = screenTasks, "100"
	if got := view(); !strings.Contains(got, "OVERVIEW") || !strings.Contains(got, "RUNNING (2)") {
		t.Errorf("task screen:\n%s", got)
	}
	click("▾ RUNNING")
	if !strings.Contains(view(), "▸ RUNNING (2)") || m.folded["RUNNING"] {
		t.Errorf("only the tasks must fold:\n%s", view())
	}
	click("‹ back")
	if m.screen != screenJobs {
		t.Error("back must go back")
	}
}

func TestFormAdvice(t *testing.T) {
	c := testCluster()
	f := newForm(template{dir: t.TempDir(), script: "job.sh"})
	m := &tui{form: f, cluster: c, width: 120, height: 44, snap: &snapshot{acct: []acctEntry{
		{Name: "job.sh", State: "COMPLETED", RSS: 3 << 20, Elapsed: "00:50:00"},
		{Name: "job.sh", State: "COMPLETED", RSS: 5 << 20, Elapsed: "00:20:00"},
		{Name: "job.sh", State: "FAILED", RSS: 50 << 20, Elapsed: "09:00:00"},
		{Name: "other", State: "COMPLETED", RSS: 90 << 20, Elapsed: "08:00:00"}}}}
	m.screen = screenForm
	last := m.lastRuns()
	if last.tasks != 2 || last.mem() != "7G" || last.sec != 3000 {
		t.Errorf("last runs %+v, %s", last, last.mem())
	}
	m.key("ctrl+l")
	if f.setting("mem") != "7G" || last.limit() <= 3000 {
		t.Errorf("taken over: %s, %s", f.setting("mem"), f.setting("time"))
	}
	if text := ansi.Strip(m.View().Content); !strings.Contains(text, "4G  7G  8G") {
		t.Errorf("an unusual value must get its place:\n%s", text)
	}
	for range 10 {
		m.key("down")
	}
	m.Update(tea.PasteMsg{Content: "x"})
	if f.at != submitAt {
		t.Error("down must end at the button")
	}
}

func TestFormFindsPartition(t *testing.T) {
	c := testCluster()
	m := &tui{form: newForm(template{dir: t.TempDir(), script: "job.sh"}), cluster: c, screen: screenForm, width: 120, height: 44, snap: &snapshot{}}
	f := m.form
	f.fields[fieldTime].value = "7:00:00"
	if _, problems, _ := f.rules(c); len(problems) == 0 {
		t.Fatal("the default partition must refuse 7 hours")
	}
	m.key("ctrl+f")
	if _, problems, notes := f.rules(c); len(problems)+len(notes) > 0 || f.setting("partition") == "" {
		t.Errorf("%q does not fit: %q", f.setting("partition"), problems)
	}
	f.fields[fieldCPUs].value = "9999"
	was := f.setting("partition")
	m.key("ctrl+f")
	if f.setting("partition") != was || m.notice == "" {
		t.Error("without a partition that fits nothing must change")
	}
}
