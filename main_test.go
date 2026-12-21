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
*"-j 100"*) printf '100_1|RUNNING|x|0:0|Unknown|p|1|2048K|8Gn|4|01:00:00|/nowhere|glasser\n100_31|COMPLETED|x|0:0|2026-01-01T10:00:00|p|1|2048K|8Gn|4|01:00:00|/nowhere|glasser\n100_32|FAILED|x|1:0|2026-01-01T10:00:00|p|1|2048K|8Gn|4|01:00:00|/nowhere|glasser\n';;
*) printf '401|FAILED|00:01:00|1:0|2026-01-01T09:00:00|p|1|2048K|8Gn|4|01:00:00|/nowhere|old\n402|TIMEOUT|00:01:00|0:0|2026-01-01T23:00:00|p|1|2048K|8Gn|4|01:00:00|/nowhere|new\n500_1|CANCELLED by 1|x|0:0|x|p|1|2048K|8Gn|4|01:00:00|/nowhere|c\n500_2|CANCELLED by 1|x|0:0|x|p|1|2048K|8Gn|4|01:00:00|/nowhere|c\n';;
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
	s := takeSnapshot(nil, "", false, true)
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
	s2 := takeSnapshot(s, "", false, true)
	if n := calls() - before; n != 1 {
		t.Errorf("a refresh without changes made %d Slurm calls, want 1", n)
	}
	if s2.groups[0].Total != 32 || len(s2.fails) != 2 {
		t.Error("the refresh lost data")
	}

	t.Setenv("DOWN", "1")
	s3 := takeSnapshot(s2, "", false, true)
	if s3.queueErr == nil || s3.runN != 3 || s3.groups[0].Total != 32 {
		t.Errorf("after a failure: err %v, running %d", s3.queueErr, s3.runN)
	}
	if first := takeSnapshot(nil, "", false, true); !strings.Contains(headerLines(first)[0], "queue unknown") {
		t.Error("a failed squeue must not look like an empty queue")
	}
}

func TestTUI(t *testing.T) {
	fakeSlurm(t)
	m := &tui{every: time.Hour, width: 80, height: 12, folded: map[string]bool{}, reasons: map[string]string{}, subjects: map[string]string{}}
	var run func(tea.Cmd)
	run = func(cmd tea.Cmd) {
		if cmd == nil {
			return
		}
		msg := cmd()
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, c := range batch {
				run(c)
			}
			return
		}
		m.Update(msg)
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
	run(m.key("s"))
	if !strings.Contains(view(), "> 100_1 ") {
		t.Errorf("s must put the slowest task first:\n%s", view())
	}
	run(m.key("esc"))
	if m.screen != screenJobs {
		t.Error("esc must go back")
	}

	run(m.key("tab"))
	if !strings.Contains(view(), "> 300 ") {
		t.Errorf("tab must go to the queued section:\n%s", view())
	}
	run(m.key("space"))
	if !strings.Contains(view(), "> ▸ QUEUED (1)") || strings.Contains(view(), "after 100") {
		t.Errorf("space must fold the section:\n%s", view())
	}
	run(m.key("x"))
	if m.confirm != "" {
		t.Error("a section title must not be offered for cancelling")
	}
	for _, k := range []string{"/", "N", "e", "w", "enter"} {
		run(m.key(k))
	}
	if !strings.Contains(view(), "402 ") || strings.Contains(view(), "401 ") {
		t.Errorf("filter must keep only job 402:\n%s", view())
	}
	run(m.key("esc"))
	if !strings.Contains(view(), "RUNNING (2)") {
		t.Errorf("esc must clear the filter:\n%s", view())
	}
}

func TestDoneRows(t *testing.T) {
	s := &snapshot{
		groups: []*jobGroup{{Key: "9"}},
		acct: parseAcct(`7_1|COMPLETED|1|0:0|2026-01-01T10:00:00|p|1|2048K|8Gn|4|01:00:00|/nowhere|arr
7_2|COMPLETED|1|0:0|2026-01-01T12:00:00|p|1|2048K|8Gn|4|01:00:00|/nowhere|arr
7_3|FAILED|1|1:0|2026-01-01T12:00:00|p|1|2048K|8Gn|4|01:00:00|/nowhere|arr
8|COMPLETED|1|0:0|2026-01-01T13:00:00|p|1|2048K|8Gn|4|01:00:00|/nowhere|single
9_1|COMPLETED|1|0:0|2026-01-01T14:00:00|p|1|2048K|8Gn|4|01:00:00|/nowhere|running`),
	}
	s.fails = failedEntries(s.acct)
	rows := doneRows(s, listOpts{})
	if len(rows) != 1 || rows[0].id != "8" || rows[0].array || !strings.Contains(rows[0].text, "used 2M of 8G") {
		t.Fatalf("got %+v", rows)
	}
}

func TestErrorLine(t *testing.T) {
	for in, want := range map[string]string{
		"Traceback\nRuntimeError: One PCA component\n1 failed: ec170052": "RuntimeError: One PCA component",
		"x\n/a/b/bin/python: No module named preprocess":                 "python: No module named preprocess",
		"/var/spool/job1/slurm_script: line 31: /x/y.sh: No such file\n": "slurm_script: line 31: /x/y.sh: No such file",
		"RuntimeWarning: tmax\nmne.utils.MyError: bad\n\n":               "mne.utils.MyError: bad",
		"only output": "only output",
		"":            "",
	} {
		if got := errorLine(strings.Split(in, "\n")); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestReqMemPerCPU(t *testing.T) {
	if got := (acctEntry{ReqMem: "4Gc", Cpus: "3"}).reqMem(); got != "12.0G" {
		t.Errorf("got %s", got)
	}
}

func TestBar(t *testing.T) {
	for part, want := range map[int64]string{0: "░░░░", 50: "██░░", 99: "███▉", 100: "████", 200: "████"} {
		if got := bar(part, 100, 4); got != want {
			t.Errorf("%d: got %s, want %s", part, got, want)
		}
	}
}

func TestSubjectsAndTimes(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "logs"), 0o755)
	write := func(name, text string) { os.WriteFile(filepath.Join(dir, "logs", name), []byte(text), 0o644) }
	write("a_7_1.out", "=== Mon sub-lm130479 ===\nsub-other")
	write("a_7_2.out", "preprocess: pnas // ml160216 --overwrite")
	write("a_7_3.out", "nothing here")
	entry := func(id, state, elapsed string) acctEntry {
		return acctEntry{ID: id, State: state, Elapsed: elapsed, WorkDir: dir}
	}
	done := []acctEntry{entry("7_1", "COMPLETED", "00:10:00"), entry("7_2", "COMPLETED", "00:20:00"), entry("7_3", "COMPLETED", "00:12:00")}
	names := loadSubjects(done, done)
	if names["7_1"] != "lm130479" || names["7_2"] != "ml160216" || names["7_3"] != "" {
		t.Fatalf("subjects %v", names)
	}
	s := &snapshot{arrays: map[string][]acctEntry{"7": done},
		groups: []*jobGroup{{Key: "7", Run: 2, Pend: 2, Tasks: []task{{ID: "7_4", Elapsed: "2:00"}, {ID: "7_5", Elapsed: "15:00"}}}}}
	want := "3 done · median 12:00 · fastest 10:00 (lm130479) · slowest 20:00 (ml160216) · about 17:00 to go"
	if got := taskSummary(s, "7", names); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	rows := taskRows(s, "7", taskOpts{slowest: true, subjects: names})
	if rows[1].id != "7_2" || rows[2].id != "7_5" || !strings.Contains(rows[1].text, "ml160216") {
		t.Errorf("slowest first: %+v", rows)
	}
}

func TestEndedNotice(t *testing.T) {
	prev := &snapshot{groups: []*jobGroup{{Key: "1", Name: "a"}, {Key: "2", Name: "b"}, {Key: "3", Name: "c"}}}
	now := &snapshot{groups: prev.groups[2:], fails: []acctEntry{{ID: "2_4"}}}
	if got := endedNotice(prev, now); !strings.Contains(got, "failed: 2 b") || !strings.Contains(got, "ended: 1 a") || strings.Contains(got, "3 c") {
		t.Errorf("got %q", got)
	}
}

func TestHistoryLines(t *testing.T) {
	e := func(id, state, elapsed, end string) acctEntry {
		return acctEntry{ID: id, State: state, Elapsed: elapsed, End: end, Name: "job", ReqMem: "8Gn"}
	}
	rows := []acctEntry{
		e("7_1", "COMPLETED", "00:02:00", "2026-01-01T10:00:00"), e("7_2", "COMPLETED", "00:04:00", "2026-01-01T11:00:00"),
		e("7_3", "TIMEOUT", "00:09:00", "2026-01-01T11:00:00"), e("7_[4-9%2]", "PENDING", "00:00:00", "Unknown"),
		e("8", "CANCELLED", "00:01:00", "2026-01-01T12:00:00"),
	}
	got := historyLines(rows, endedJobs(rows, func(acctEntry) bool { return true }))
	if len(got) != 2 || !strings.Contains(got[0], "~4:00") || !strings.Contains(got[0], "1 failed, 6 waiting, 2 done") ||
		!strings.HasSuffix(got[1], "  cancelled") {
		t.Errorf("got %q", got)
	}
}

func TestPeakMemoryKeepsItsRequest(t *testing.T) {
	rows := []acctEntry{
		{ID: "7_1", State: "COMPLETED", End: "2026-01-01T10:00:00", RSS: 18 << 20, ReqMem: "31Gn"},
		{ID: "7_2", State: "COMPLETED", End: "2026-01-01T11:00:00", RSS: 5 << 20, ReqMem: "12Gn"},
	}
	if got := doneRows(&snapshot{acct: rows}, listOpts{})[0].text; !strings.Contains(got, "used 18.0G of 31G") {
		t.Errorf("got %q", got)
	}
}

func TestParseSbatch(t *testing.T) {
	opts, rest := parseSbatch([]string{"-a", "1-3%2", "--mem=4G", "--time", "10", "--hold", "-pcpu", "job.sh", "--array=9", "x y"})
	if len(opts) != 5 || opts[0].value != "1-3%2" || opts[4].value != "cpu" || strings.Join(rest, "|") != "job.sh|--array=9|x y" {
		t.Errorf("options %+v, rest %q", opts, rest)
	}
}

func TestRunAndRerun(t *testing.T) {
	state, work := t.TempDir(), t.TempDir()
	log := filepath.Join(t.TempDir(), "sbatch")
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("MINT_OUT", "/first run")
	t.Setenv("MY_API_TOKEN", "hunter2")
	fakeClient(t, "sbatch", `pwd > `+log+`; for a in "$@"; do echo "[$a]"; done >> `+log+`
echo "$MINT_OUT,$ADDED_LATER,$MY_API_TOKEN" >> `+log+`; echo 700`)
	fakeClient(t, "sacct", `printf '%s\n' '700_1|FAILED|x|1:0|x|p|1||4Gn|1|x|x|job' '700_2|COMPLETED|x|0:0|x|p|1||4Gn|1|x|x|job' '700_3|TIMEOUT|x|0:0|x|p|1||4Gn|1|x|x|job' '700_4|FAILED|x|0:0|x|p|1||4Gn|1|x|x|job' '700_5|CANCELLED|x|0:0|x|p|1||4Gn|1|x|x|job'`)
	t.Chdir(work)
	if err := cmdRun([]string{"--array=1-5%2", "-d", "afterok:5", "--mem", "4G", "job.sh", "--label", "a b"}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(submissionPath("700"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("saved file: %v, %v", info, err)
	}
	if data, _ := os.ReadFile(submissionPath("700")); strings.Contains(string(data), "hunter2") {
		t.Error("a secret was saved")
	}

	t.Chdir(t.TempDir())
	t.Setenv("MINT_OUT", "/something else")
	t.Setenv("ADDED_LATER", "1")
	p, err := planRerun("700")
	if err != nil {
		t.Fatal(err)
	}
	if want := "sbatch --mem 4G --array=1,3-4%2 job.sh --label 'a b'"; p.command() != want {
		t.Errorf("got  %s\nwant %s", p.command(), want)
	}
	if _, err := p.run(); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(log)
	got := string(data)
	if !strings.Contains(got, work) || !strings.Contains(got, "[a b]") || !strings.HasSuffix(got, "/first run,,hunter2\n") {
		t.Errorf("rerun started with:\n%s", got)
	}
	if p, err := planRerun("700_5"); err != nil || !strings.Contains(p.command(), "--array=5%2") {
		t.Errorf("a cancelled task asked for by name: %v, %v", p, err)
	}
	if _, err := planRerun("700_2"); err == nil {
		t.Error("a completed task must not be rerun")
	}
	if _, err := planRerun("999"); err == nil || !strings.Contains(err.Error(), "slurm run") {
		t.Errorf("unknown job: %v", err)
	}
}

func TestCompactRange(t *testing.T) {
	if got := compactRange([]int{7, 1, 2, 3, 3, 9, 10}); got != "1-3,7,9-10" {
		t.Errorf("got %s", got)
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
