package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

// fakeClient puts a shell script named like a Slurm client first on PATH.
func fakeClient(t *testing.T, name, body string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

func TestSampleSstatNamesArrayTasks(t *testing.T) {
	fakeClient(t, "squeue", `printf '639|637_6\n637|637_29\n'`)
	fakeClient(t, "sstat", `printf '639.batch|02:22.000|2048K\n637.batch|02:25.000|1024K\n'`)
	got := sampleSstat([]string{"637"}, taskNames("--me"))
	if len(got) != 2 || got["637_6.batch"].mem != 2048 || got["637_29.batch"].cpu != 145 {
		t.Fatalf("got %v", got)
	}
}

const queueOut = `100_1|RUNNING|1:00:00|23:00:00|8Gn|4|None|node01|gpu-m|101|(null)|glasser
100_2|RUNNING|1:00:00|22:00:00|8Gn|4|None|node02|gpu-m|102|(null)|glasser
100_[3-30%2]|PENDING|0:00|1-00:00:00|8Gn|4|JobArrayTaskLimit|(JobArrayTaskLimit)|gpu-m|100|(null)|glasser
200|RUNNING|2:00|58:00|16G|2|None|node03|cpu-m|200|(null)|a|b
300|PENDING|0:00|1:00:00|4G|1|Dependency|(Dependency)|cpu-m|300|afterok:100_*(unfulfilled),afterok:5|after
`

// fakeSlurm answers like Slurm 20.11 and logs every call.
func fakeSlurm(t *testing.T) (calls func() int) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "calls")
	write := func(name, body string) { fakeClient(t, name, "echo "+name+" >> "+log+"\n"+body) }
	write("squeue", "[ -n \"$DOWN\" ] && { echo 'Unable to contact slurm controller' >&2; exit 1; }\ncat <<'X'\n"+queueOut+"X")
	write("sstat", "cat <<'X'\n101.batch|1|30:00.000|2048M\n102.batch|1|30:00.000|7680M\n102.batch|1|30:00.000|7680M\n200.batch|1|01:00.000|1024M\nX")
	write("sacct", `case "$*" in
*"-j 100"*) printf '100_1|RUNNING|x|0:0|Unknown|p|glasser\n100_31|COMPLETED|x|0:0|2026-01-01T10:00:00|p|glasser\n100_32|FAILED|x|1:0|2026-01-01T10:00:00|p|glasser\n';;
*) printf '401|FAILED|00:01:00|1:0|2026-01-01T09:00:00|p|old\n402|TIMEOUT|00:01:00|0:0|2026-01-01T23:00:00|p|new\n500_1|CANCELLED by 1|x|0:0|x|p|c\n500_2|CANCELLED by 1|x|0:0|x|p|c\n';;
esac`)
	write("scancel", "echo \"$@\" > "+log+".cancel")
	t.Setenv("CANCEL_LOG", log+".cancel")
	return func() int {
		data, _ := os.ReadFile(log)
		return strings.Count(string(data), "\n")
	}
}

func TestSnapshot(t *testing.T) {
	calls := fakeSlurm(t)
	s := takeSnapshot(nil, "", false)
	if n := calls(); n != 4 {
		t.Errorf("first snapshot made %d Slurm calls, want 4", n)
	}
	if s.runN != 3 || s.pendN != 29 || s.cpus != 10 || s.cancelN != 1 {
		t.Errorf("running %d, waiting %d, cpus %d, cancelled %d", s.runN, s.pendN, s.cpus, s.cancelN)
	}
	g := s.groups[0]
	if g.Usage.RSS != 7680*1024 || g.Usage.Cores != 0.5 {
		t.Errorf("array usage %+v: want the highest memory and the mean cores", g.Usage)
	}
	if g.Total != 32 || g.Done != 1 || g.Failed != 1 {
		t.Errorf("array progress %d/%d, %d failed", g.Done, g.Total, g.Failed)
	}
	if s.groups[1].Name != "a|b" || s.groups[2].Dep != "100_*" {
		t.Errorf("name %q, dependency %q", s.groups[1].Name, s.groups[2].Dep)
	}
	if len(s.fails) != 2 || s.fails[0].ID != "402" {
		t.Errorf("failures %v, want the newest first", s.fails)
	}

	before := calls()
	s2 := takeSnapshot(s, "", false)
	if n := calls() - before; n != 1 {
		t.Errorf("a refresh without changes made %d Slurm calls, want 1", n)
	}
	if s2.groups[0].Total != 32 || len(s2.fails) != 2 {
		t.Error("the refresh lost data")
	}

	t.Setenv("DOWN", "1")
	s3 := takeSnapshot(s2, "", false)
	if s3.queueErr == nil || s3.runN != 3 || s3.groups[0].Total != 32 {
		t.Errorf("after a failure: err %v, running %d", s3.queueErr, s3.runN)
	}
	if first := takeSnapshot(nil, "", false); !strings.Contains(headerLines(first)[0], "queue unknown") {
		t.Error("a failed squeue must not look like an empty queue")
	}
}

func TestTUI(t *testing.T) {
	fakeSlurm(t)
	m := &tui{every: time.Hour, width: 80, height: 12}
	run := func(cmd tea.Cmd) {
		if cmd != nil {
			m.Update(cmd())
		}
	}
	view := func() string { return m.View().Content }
	run(m.Init())
	if !strings.Contains(view(), "> 100 ") {
		t.Fatalf("first job is not selected:\n%s", view())
	}
	run(m.key("G"))
	if !strings.Contains(view(), "> 401 ") || strings.Count(view(), "\n") != 11 {
		t.Fatalf("the last failure must scroll into view:\n%s", view())
	}
	run(m.key("x"))
	if m.confirm != "" {
		t.Error("an ended job must not be offered for cancelling")
	}
	run(m.key("g"))
	if !strings.Contains(view(), "RUNNING") {
		t.Errorf("headings must be visible at the top:\n%s", view())
	}
	run(m.key("x"))
	run(m.key("n"))
	if _, err := os.Stat(os.Getenv("CANCEL_LOG")); err == nil {
		t.Fatal("cancelled without a yes")
	}
	run(m.key("enter"))
	if m.screen != screenTasks || !strings.Contains(view(), "> 100_32") {
		t.Fatalf("task screen must start with the failed task:\n%s", view())
	}
	run(m.key("j"))
	run(m.key("x"))
	run(m.key("y"))
	if data, _ := os.ReadFile(os.Getenv("CANCEL_LOG")); string(data) != "100_1\n" {
		t.Errorf("cancelled %q, want 100_1", data)
	}
	run(m.key("esc"))
	if m.screen != screenJobs {
		t.Error("esc must go back")
	}
}

func TestDoneRows(t *testing.T) {
	s := &snapshot{
		groups: []*jobGroup{{Key: "9"}},
		acct: parseAcct(`7_1|COMPLETED|1|0:0|2026-01-01T10:00:00|p|arr
7_2|COMPLETED|1|0:0|2026-01-01T12:00:00|p|arr
7_3|FAILED|1|1:0|2026-01-01T12:00:00|p|arr
8|COMPLETED|1|0:0|2026-01-01T13:00:00|p|single
9_1|COMPLETED|1|0:0|2026-01-01T14:00:00|p|running`),
	}
	rows := doneRows(s)
	if len(rows) != 2 || rows[0].id != "8" || rows[0].array || rows[1].id != "7" || !strings.Contains(rows[1].text, "2 tasks") {
		t.Fatalf("got %+v", rows)
	}
}

func TestPlainLine(t *testing.T) {
	for in, want := range map[string]string{
		"10%\r50%\r":                "50%",
		"\x1b[31mred\x1b[0m\x1b[2J": "red",
		"a\tb\x07":                  "a    b",
		"größe \u2588":              "größe \u2588",
	} {
		if got := plainLine(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestLogOfForgottenJob(t *testing.T) {
	work := t.TempDir()
	dir := filepath.Join(work, "cluster", "slurm", "logs")
	os.MkdirAll(dir, 0o755)
	for _, n := range []string{"x_470_7.out", "x_470_71.out", "y_488.out"} {
		os.WriteFile(filepath.Join(dir, n), nil, 0o644)
	}
	fakeClient(t, "scontrol", "exit 1")
	fakeClient(t, "sacct", "echo '488|"+work+"'")
	if got, err := cmdLogPath("470_7"); err != nil || filepath.Base(got) != "x_470_7.out" {
		t.Errorf("got %q, %v", got, err)
	}
	os.Remove(filepath.Join(dir, "x_470_7.out"))
	if got, err := cmdLogPath("470_7"); err != nil || filepath.Base(got) != "y_488.out" {
		t.Errorf("raw ID: got %q, %v", got, err)
	}
	fakeClient(t, "sacct", `case "$*" in *-j*) echo "488|/nonexistent";; *) echo "`+work+`";; esac`)
	if got, err := cmdLogPath("470_7"); err != nil || filepath.Base(got) != "y_488.out" {
		t.Errorf("submitted from elsewhere: got %q, %v", got, err)
	}
}

func TestParseRangeSize(t *testing.T) {
	for in, want := range map[string]int{"3-30%2": 28, "1,3,5-7": 5, "0-20:4": 6} {
		if got := parseRangeSize(in); got != want {
			t.Errorf("%s: got %d, want %d", in, got, want)
		}
	}
}

func TestQueryTimeout(t *testing.T) {
	fakeClient(t, "squeue", "exec sleep 5")
	if _, err := query(50*time.Millisecond, "squeue"); err == nil {
		t.Fatal("expected a timeout error")
	}
}

func TestLogPathUsesRequestedTask(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"100_7.out", "100_9.out"} {
		os.WriteFile(filepath.Join(dir, n), nil, 0o644)
	}
	os.Chtimes(filepath.Join(dir, "100_7.out"), time.Unix(1, 0), time.Unix(1, 0))
	fakeClient(t, "scontrol", "echo 'ArrayJobId=100 StdErr=/dev/null StdOut="+dir+"/%A_%a.out'")
	for id, want := range map[string]string{"100_7": "100_7.out", "100": "100_9.out"} {
		if got, err := cmdLogPath(id); err != nil || filepath.Base(got) != want {
			t.Errorf("%s: got %q, %v", id, got, err)
		}
	}
}

func TestTruncKeepsWholeCharacters(t *testing.T) {
	if got := trunc("größen", 3); got != "grö" {
		t.Fatalf("got %q", got)
	}
}

func TestElapsedSec(t *testing.T) {
	for in, want := range map[string]int64{"02:22.000": 142, "1-02:03:04": 93784, "213503982334-14:25:51": 0} {
		if got := elapsedSec(in); got != want {
			t.Errorf("%s: got %d, want %d", in, got, want)
		}
	}
}
