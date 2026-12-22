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

func TestShortNode(t *testing.T) {
	defer nodeStart.Store(nodeStart.Load())
	for _, x := range [][3]string{ // all nodes, one name, what is shown
		{"bic-svhpcppc[01-25],bic-svhpcx86[01-06]", "bic-svhpcppc01", "ppc01"},
		{"bic-svhpcppc[01-25],bic-svhpcx86[01-06]", "bic-svhpcx86[01-06]", "x86[01-06]"},
		{"bic-svhpcppc[01-25],bic-svhpcx86[01-06]", "bic-svhpcppc01,bic-svhpcx8601", "ppc01,x8601"},
		{"node[01-04,07]", "node01", "node01"},
		{"cpu[01-04],cgpu[1,3]", "cgpu1", "cgpu1"},
		{"hpc-node[01-99]", "hpc-node01", "node01"},
		{"r1-01,r1-02", "r1-01", "r1-01"},
		{"n[1-3]", "n1.cluster.org", "n1"},
		{"bic-ppc[1-2],other5", "bic-ppc1", "bic-ppc1"},
		{"node1", "", ""},
	} {
		start := findNodeStart(x[0])
		nodeStart.Store(&start)
		if got := shortNode(x[1]); got != x[2] {
			t.Errorf("%s of %s: got %s, want %s", x[1], x[0], got, x[2])
		}
	}
}

func TestPartitionKeepsProcessor(t *testing.T) {
	c := testCluster()
	c.parts[2].up, c.parts[2].prio = true, "999"
	c.nodes[0].arch, c.nodes[1].arch, c.nodes[2].arch = "ppc64le", "ppc64le", "x86_64"
	f := newForm(template{dir: t.TempDir(), script: "job.sh"})
	f.fields[fieldTime].value = "7:00:00"
	if p := f.better(c); p == nil || p.name != "long" {
		t.Errorf("a job must stay on its processor type, got %+v", p)
	}
}
