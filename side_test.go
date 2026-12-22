package main

import (
	"fmt"
	"os"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func sideTUI() *tui {
	s := &snapshot{}
	for i := range 6 {
		s.acct = append(s.acct, acctEntry{ID: fmt.Sprintf("7_%d", i), State: "FAILED", Elapsed: "01:00:00", Cpus: "2", End: "2", Name: "big"})
	}
	s.acct = append(s.acct, acctEntry{ID: "8", State: "TIMEOUT", Limit: "10:00", Elapsed: "00:10:00", Cpus: "1", End: "3", Name: "slow"},
		acctEntry{ID: "9", State: "COMPLETED", Elapsed: "00:10:00", Cpus: "1", End: "3", Name: "fine", RSS: 1 << 20, ReqMem: "14000Mn"})
	s.summarise()
	return &tui{snap: s, width: 200, height: 40, folded: map[string]bool{}, all: map[string]bool{}, reasons: map[string]string{"7_0": "KeyError: x"}, peeks: map[string]peek{}}
}

func TestSectionStatistics(t *testing.T) {
	m := sideTUI()
	m.key("g")
	if m.target() != "section FAILED" {
		t.Fatalf("target %q", m.target())
	}
	text := strings.Join(m.side(90, 30), "\n")
	first, second := strings.Index(text, "6 tasks in 1 job"), strings.Index(text, "1 task in 1 job")
	if first < 0 || second < first || !strings.Contains(text, "88%") || !strings.Contains(text, "12.2 CPU hours") || !strings.Contains(text, "KeyError: x") {
		t.Errorf("most common error first:\n%s", text)
	}
	m.key("tab")
	m.key("up")
	if text := strings.Join(m.side(90, 30), "\n"); !strings.Contains(text, "BY JOB NAME") || !strings.Contains(text, "1G/13.6G") {
		t.Errorf("done:\n%s", text)
	}
}

func TestPanelScrollsAndResizes(t *testing.T) {
	m := sideTUI()
	var log []string
	for i := range 100 {
		log = append(log, fmt.Sprintf("line %d.", i))
	}
	m.sel[screenJobs] = row{key: "done 9", id: "9"}
	m.peekID = "9"
	m.peeks["9"] = peek{task: "9", path: "/x/9.out", log: log, use: "-"}
	view := func() string { return m.View().Content }
	if !strings.Contains(view(), "line 99.") {
		t.Fatalf("the end of the log first:\n%s", view())
	}
	m.wheel(tea.Mouse{Button: tea.MouseWheelUp, X: 150})
	if strings.Contains(view(), "line 99.") || !strings.Contains(view(), "line 96.") || !strings.Contains(view(), "3 lines below") {
		t.Errorf("the wheel must scroll the log:\n%s", view())
	}
	m.Update(peekMsg{"9", peek{task: "9", path: "/x/9.out", log: append(log, "new"), use: "-"}})
	if !strings.Contains(view(), "line 96.") || strings.Contains(view(), "line 97.") {
		t.Errorf("a growing log must stay in place:\n%s", view())
	}
	for range 60 {
		m.key("K")
	}
	view()
	m.key("J")
	if !strings.Contains(view(), "line 3.") || strings.Contains(view(), "line 2.") {
		t.Errorf("scrolling must stop at the top:\n%s", view())
	}

	from := m.listWidth()
	m.click(tea.Mouse{Button: tea.MouseLeft, X: from, Y: 5})
	m.drag(130)
	m.Update(tea.MouseReleaseMsg{})
	m.drag(60)
	if m.listWidth() != 130 {
		t.Errorf("dragged to 130, got %d", m.listWidth())
	}
	other := &tui{}
	if other.recall(); other.split != 65 {
		t.Errorf("the width must be remembered, got %d", other.split)
	}
	for range 30 {
		m.key(">")
	}
	if strings.Count(view(), "\n") != 39 || m.width-m.listWidth() < 40 {
		t.Errorf("the panel must keep some room")
	}
	m.key("=")
	if m.listWidth() != from {
		t.Error("= must go back to the normal width")
	}
	os.Remove(savedPath())
}

func TestNodePicker(t *testing.T) {
	m := sideTUI()
	m.openNodes()
	m.cluster = testCluster()
	if view := m.View().Content; !strings.Contains(view, "> n1 ") || m.target() != "node n1" {
		t.Fatalf("first node must be selected:\n%s", view)
	}
	for _, k := range []string{"/", "l", "o", "n", "g", "enter"} {
		m.key(k)
	}
	if view := m.View().Content; m.target() != "part long" || !strings.Contains(view, "24 CPUs, 187.5G memory") {
		t.Errorf("filter and partition:\n%s", view)
	}
	m.key("esc")
	if m.screen != screenJobs || m.filter != "" {
		t.Error("esc must go back to the jobs")
	}

	text := nodeText("NodeName=n1 CPUAlloc=8 CPUTot=64 CPULoad=7.7 RealMemory=256000 AllocMem=16000 FreeMem=1000 State=MIXED+DRAIN Partitions=a,b Reason=bad disk [root@x]",
		"1|me|4|8000M|1:00|2:00|small|a|b\n2|bob|4|8000M|1:00|2:00|small|c\n", "me")
	for _, want := range []string{"mixed+drain", "bad disk [root@x]", "8 of 64", "15.6G of 250G", "a|b", "bob", "a, b"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in\n%s", want, text)
		}
	}
}

func TestFormSteps(t *testing.T) {
	x := field{long: "mem", fromScript: "12G"}
	x.step(true)
	if x.value != "16G" {
		t.Errorf("got %s", x.value)
	}
	x.value = "5000"
	x.step(false)
	if x.value != "4G" {
		t.Errorf("got %s", x.value)
	}
	x = field{long: "time", value: "24:00:00"}
	x.step(true)
	if x.value != "24:00:00" {
		t.Errorf("got %s", x.value)
	}
}

func TestHeaderFitsTheScreen(t *testing.T) {
	s := &snapshot{runN: 2, cpus: 17, runMem: 45 << 20, doneN: 1581, cpuState: "46/5266/0/5312\n", fs: "flash 37% full, 1.2T free"}
	if got := headerLines(s, 200); len(got) != 1 || !strings.Contains(got[0], "5266 of 5312 CPUs free") {
		t.Errorf("%q", got)
	}
	for _, l := range headerLines(s, 80) {
		if len([]rune(l)) > 80 {
			t.Errorf("too long: %q", l)
		}
	}
}
