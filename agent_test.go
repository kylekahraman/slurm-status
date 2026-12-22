package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// project writes a small project and returns its folder.
func project(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range files {
		path := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

const jobScript = `#!/usr/bin/env bash
#SBATCH --mem=1G
script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
project_dir=${SLURM_SUBMIT_DIR:-$(cd -- "${script_dir}/.." && pwd)}
export PYTHONPATH="${project_dir}/src:${project_dir}${PYTHONPATH:+:${PYTHONPATH}}"
source "${project_dir}/jobs/cache.sh"
subject=$(python3 - <<'PY'
import not_a_real_module
PY
)
python3 -m tool decode \
  --subject "${subject}" "$@"
`

func goodProject() map[string]string {
	return map[string]string{
		"jobs/run.sh":            jobScript,
		"jobs/cache.sh":          "true\n",
		"src/tool/__init__.py":   "",
		"src/tool/__main__.py":   "from tool.cli import main\nif __name__ == '__main__':\n    main()\n",
		"src/tool/cli.py":        "TABLE = {'decode': 'tool.decode.cli', 'broken': 'tool.broken'}\ndef main(): pass\n",
		"src/tool/broken.py":     "from tool.features import never_there\n",
		"src/tool/decode/cli.py": "from ..features import (\n    load,\n    LIMIT,\n)\nfrom tool import features\ntry:\n    from tool.features import optional\nexcept ImportError:\n    pass\n",
		"src/tool/features.py":   "if True:\n    def load(): pass\nLIMIT, OTHER = 1, 2\n",
	}
}

func TestCheckScript(t *testing.T) {
	t.Setenv("PYTHONPATH", "")
	check := func(change map[string]string, args ...string) string {
		files := goodProject()
		for name, text := range change {
			if files[name] = text; text == "" {
				delete(files, name)
			}
		}
		problems, notes := checkScript(project(t, files), "jobs/run.sh", args, os.Environ())
		return strings.Join(append(problems, notes...), "\n")
	}
	if got := check(nil, "--x"); got != "" {
		t.Errorf("a good job, and a broken command that it does not use: %s", got)
	}
	for want, change := range map[string]map[string]string{
		"src/tool/decode/cli.py:1 imports load, which src/tool/features.py does not define": {"src/tool/features.py": "LIMIT = 1\n"},
		"there is no file":        {"jobs/cache.sh": ""},
		"which does not exist":    {"src/tool/features.py": ""},
		"there is no such module": {"jobs/run.sh": strings.Replace(jobScript, "-m tool", "-m tool.nope", 1)},
		"syntax error":            {"jobs/run.sh": "#!/bin/bash\nif true; then\n"},
		"there is no folder":      {"jobs/run.sh": "#!/bin/bash\ncd /not/there\n"},
	} {
		got := check(change)
		if !strings.Contains(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	// Whatever cannot be known must stay without a complaint.
	for _, script := range []string{
		"#!/bin/bash\ndir=$(mktemp -d)\nsource \"$dir/x.sh\"\n",
		"#!/bin/bash\nif [ -f a ]; then\n  source /not/there.sh\nfi\n",
		"#!/bin/bash\nX=/a\nX=/b\nsource $X/c.sh\n",
		"#!/bin/bash\nsource \"${UNKNOWN_THING}/c.sh\"\n",
		"#!/bin/bash\npython3 \"$SLURM_ARRAY_TASK_ID.py\"\n",
	} {
		if got := check(map[string]string{"jobs/run.sh": script}); got != "" {
			t.Errorf("%s\ngave %s", script, got)
		}
	}
	// Code that changes sys.path may find its modules elsewhere.
	if got := check(map[string]string{"src/tool/features.py": "", "src/tool/cli.py": "import sys\nsys.path.append('x')\nTABLE = {'decode': 'tool.decode.cli'}\ndef main(): pass\n"}); got != "" {
		t.Errorf("sys.path: %s", got)
	}
}

func TestSubmitRefusesBrokenJob(t *testing.T) {
	log := filepath.Join(t.TempDir(), "log")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fakeClient(t, "sbatch", "echo x >> "+log+"; echo 900")
	fakeClient(t, "sinfo", "exit 1")
	files := goodProject()
	t.Chdir(project(t, files))
	if err := cmdSubmit([]string{"--parsable", "jobs/run.sh"}); err != nil {
		t.Fatal(err)
	}
	os.Remove("jobs/cache.sh")
	if err := cmdSubmit([]string{"--parsable", "jobs/run.sh"}); err == nil || !strings.Contains(err.Error(), "cache.sh") {
		t.Errorf("got %v", err)
	}
	if data, _ := os.ReadFile(log); string(data) != "x\n" {
		t.Errorf("sbatch ran %d times, want 1", strings.Count(string(data), "x"))
	}
}

func TestCauses(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	trace := "Traceback (most recent call last):\n  File \"%s/src/a.py\", line 7, in run\n    go()\n  File \"/x/site-packages/numpy/b.py\", line 9, in go\n    boom()\nValueError: shape 12\nbye\n"
	work := project(t, map[string]string{"logs/j_70_1.out": trace, "logs/j_70_2.out": strings.Replace(trace, "12", "15", 1), "logs/j_70_3.out": "KeyError: 'x'\n"})
	for _, n := range []string{"1", "2"} {
		p := filepath.Join(work, "logs/j_70_"+n+".out")
		data, _ := os.ReadFile(p)
		os.WriteFile(p, []byte(strings.ReplaceAll(string(data), "%s", work)), 0o644)
	}
	e := func(id, state string) acctEntry {
		return acctEntry{ID: id, Raw: id, State: state, End: "2026-01-01T00:00:0" + id[len(id)-1:], WorkDir: work, Name: "j", ExitCode: "1:0", ReqMem: "4Gn", Limit: "1:00:00"}
	}
	causes := findCauses([]acctEntry{e("70_1", "FAILED"), e("70_2", "FAILED"), e("70_3", "FAILED"), e("70_4", "COMPLETED"), e("80", "OUT_OF_MEMORY")})
	text := causeText(causes)
	for _, want := range []string{"ValueError: shape 15\n   at src/a.py:7\n   70 j, tasks 1-2 (2 of 4)", "KeyError: 'x'\n   70 j, tasks 3 (1 of 4)", "ran out of memory, asked for 4G\n   80 j"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in\n%s", want, text)
		}
	}
	if len(causes) != 3 {
		t.Errorf("%d causes, want 3", len(causes))
	}
}

func TestWait(t *testing.T) {
	old := waitPause
	waitPause = time.Millisecond
	defer func() { waitPause = old }()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	n := filepath.Join(t.TempDir(), "n")
	fakeClient(t, "scontrol", "exit 1")
	acct := func(states ...string) {
		out := ""
		for i, s := range states {
			out += "'9_" + string(rune('1'+i)) + "|" + s + "|00:01:00|1:0|2026-01-01T00:00:00|p|1||4Gn|1|x|/nowhere|job' "
		}
		fakeClient(t, "sacct", "printf '%s\\n' "+out)
	}
	run := func(limit time.Duration) (string, bool) {
		text, good, err := waitFor([]string{"9"}, limit)
		if err != nil {
			t.Fatal(err)
		}
		return text, good
	}

	acct("COMPLETED", "COMPLETED")
	fakeClient(t, "squeue", "echo x >> "+n+"; [ $(wc -l < "+n+") -gt 3 ] && { echo 'slurm_load_jobs error: Invalid job id specified' >&2; exit 1; }; echo '9_1|RUNNING|None|0:10'")
	if text, good := run(time.Hour); !good || !strings.Contains(text, "9 job: 2 completed, longest 1:00") {
		t.Errorf("done: %v %s", good, text)
	}
	acct("COMPLETED", "TIMEOUT")
	if text, good := run(time.Hour); good || !strings.Contains(text, "1 completed, 1 timeout") || !strings.Contains(text, "hit the time limit") {
		t.Errorf("a failed task must be reported: %v %s", good, text)
	}
	fakeClient(t, "squeue", "echo '9|PENDING|PartitionTimeLimit|0:00'")
	if text, good := run(time.Hour); good || !strings.Contains(text, "never start") {
		t.Errorf("stuck: %v %s", good, text)
	}
	fakeClient(t, "squeue", "echo '9|PENDING|Priority|0:00'")
	if text, good := run(20 * time.Millisecond); good || !strings.Contains(text, "not finished") {
		t.Errorf("limit: %v %s", good, text)
	}
	os.Remove(n)
	acct("FAILED", "FAILED", "FAILED")
	fakeClient(t, "squeue", "echo x >> "+n+"; echo '9_4|RUNNING|None|0:10'; [ $(wc -l < "+n+") -lt 2 ] && echo '9_3|RUNNING|None|0:10'; true")
	if text, good := run(time.Hour); good || !strings.Contains(text, "first 3 tasks all failed") {
		t.Errorf("must stop early: %v %s", good, text)
	}
	if _, _, err := waitFor([]string{"9;rm"}, time.Second); err == nil {
		t.Error("a bad ID must be refused")
	}
}

func TestRerunWithOtherOptions(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fakeClient(t, "sacct", `echo '700|TIMEOUT|x|1:0|x|p|1||4Gn|1|x|x|job'`)
	s := &submission{ID: "700", Time: time.Now(), Dir: "/", Args: []string{"-t", "10", "--mem=4G", "job.sh", "-t", "keep"}}
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	p, err := planRerun("700", "--time=01:00:00")
	if err != nil || p.command() != "sbatch --mem=4G --time=01:00:00 job.sh -t keep" {
		t.Errorf("%v %v", p, err)
	}
	if err := cmdRerun([]string{"700", "-y", "--expect=something else"}); err == nil || !strings.Contains(err.Error(), "plan has changed") {
		t.Errorf("got %v", err)
	}
}

func TestLongListsAndErrors(t *testing.T) {
	s := &snapshot{}
	for _, d := range "1234567" {
		s.acct = append(s.acct, acctEntry{ID: "10" + string(d), State: "COMPLETED", End: string(d), Name: "ok"})
		s.acct = append(s.acct, acctEntry{ID: "20" + string(d), State: "TIMEOUT", Limit: "1", End: string(d), Name: "late"})
	}
	s.summarise()
	m := &tui{snap: s, width: 100, height: 40, folded: map[string]bool{}, all: map[string]bool{}}
	list := func() (text string) {
		for _, r := range m.rows() {
			text += r.text + "\n"
		}
		return
	}
	count := func(id string) int { return strings.Count(list(), id+" ") }
	if count("late") != 1 || !strings.Contains(list(), "7 jobs: hit the time") || !strings.Contains(list(), "+ 6 more") || count("ok") != 7 {
		t.Errorf("one row per error, and a high screen must be filled:\n%s", list())
	}
	m.height = 15
	if count("ok") != 5 || !strings.Contains(list(), "+ 2 more") {
		t.Errorf("a low screen shows the first jobs:\n%s", list())
	}
	m.key("down")
	m.key("enter")
	if count("late") != 7 || m.sel[screenJobs].id != "206" {
		t.Errorf("enter must show the others and select the first of them:\n%s", list())
	}
	for m.sel[screenJobs].key != "+FAILED" {
		m.key("down")
	}
	m.key("enter")
	if count("late") != 1 {
		t.Errorf("enter must hide them again:\n%s", list())
	}

	head, more := wrapReason("5 jobs  ", "Error: some words that need more than one line of the screen", 0, 40)
	if head != "5 jobs  Error: some words that need more" || len(more) != 1 || more[0].text != "        than one line of the screen" {
		t.Errorf("%q %+v", head, more)
	}
	e := acctEntry{ID: "1", State: "FAILED", WorkDir: "/data/p"}
	if got := shortReason(e, map[string]string{"1": "no file /data/p/src/a.py"}); got != "no file src/a.py" {
		t.Errorf("got %q", got)
	}
}

func TestReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "slurm")
	write := func(text string, at int64) {
		os.WriteFile(path, []byte("#!/bin/sh\n"+text+"\n"), 0o755)
		os.Chtimes(path, time.Unix(at, 0), time.Unix(at, 0))
	}
	write("exit 0", 100)
	p := program{path: path, start: modTime(path)}
	if p.renewed() {
		t.Error("nothing changed")
	}
	write("exit 1", 200)
	if p.renewed() || p.renewed() || p.renewed() {
		t.Error("a broken version must not be started")
	}
	write("exit 0", 300)
	if p.renewed() {
		t.Error("the file may not be complete yet")
	}
	if !p.renewed() {
		t.Error("the new version must be found")
	}

	t.Setenv(viewVar, `{"Key":"fail 1","ID":"1","Filter":"x","Folded":{"DONE":true}}`)
	m := &tui{}
	m.restore()
	if m.sel[0].key != "fail 1" || m.filter != "x" || !m.folded["DONE"] || os.Getenv(viewVar) != "" {
		t.Errorf("view not restored: %+v", m.sel[0])
	}
}

func TestGuide(t *testing.T) {
	text := testCluster().guide(nodeArchs("NodeName=n1 Arch=ppc64le CPUTot=64\nNodeName=x1 Arch=x86_64\n"))
	for _, want := range []string{"n[1-2]: ppc64le, 2 nodes, 56 CPUs free", "  small 6h 7.8G 256 default; 1 waiting", "  long 4d any memory 1; per person 24 CPUs", "up to 1024"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in\n%s", want, text)
		}
	}
	if strings.Contains(text, "other") {
		t.Error("a closed partition must not be offered")
	}
}

func TestEfficiency(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var out strings.Builder
	for i := range 6 { // 100 s of waiting, however long the work is
		fmt.Fprintf(&out, "50_%d|%d|COMPLETED|00:%02d:40|00:%02d:00.500||1|1|16Gn|06:00:00|dec\n50_%d.batch|%d.batch|COMPLETED|00:05:40|04:00.500|4194304K|1|1|16Gn||batch\n", i, 900+i, i+4, i+3, i, 900+i)
	}
	out.WriteString("50_7|907|FAILED|01:00:00|00:00:00||1|1|16Gn|06:00:00|dec\n")
	out.WriteString("60|60|COMPLETED|00:10:00|10:00.000||8|1|8Gn|00:20:00|serial\n60.batch|60.batch|COMPLETED|00:10:00|10:00.000|7900M|8|1|8Gn||batch\n")
	fakeClient(t, "sacct", "cat <<'X'\n"+out.String()+"X")
	fakeClient(t, "sstat", "true")
	text, err := effOutput("50")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"6 completed tasks measured, 1 CPU each", "memory  4.0G used at most of 16.0G", "A task waits 1:40", "Most tasks wait 1:40 to 1:40", "--mem=5G is enough", "--time=00:20:00 is enough", "no timeline",
		"No task kept more than 1.0 of its 8 CPUs busy. Ask for --cpus-per-task=1", "Memory is almost full"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in\n%s", want, text)
		}
	}
	if text, _ := effOutput(); strings.Index(text, "serial") > strings.Index(text, "dec") {
		t.Errorf("the job that wastes most comes first:\n%s", text)
	}
}

func TestTimeline(t *testing.T) {
	var all []sample
	for i := 1; i <= 100; i++ {
		s := sample{T: float64(i), Prog: "python -m job"}
		if i <= 40 {
			s.Wait, s.Cpu = true, 0.05
		} else {
			s.Cpu = 1
		}
		if i == 10 {
			s.Packs = []string{"numpy", "scipy"}
		}
		if i >= 41 && i%10 == 1 {
			s.Log = fmt.Sprintf("fold %d done", i)
		}
		if i == 90 { // too short to matter
			s.Wait, s.Cpu = true, 0
		}
		all = append(all, s)
	}
	p := phasesOf(all)
	if len(p) != 2 || p[0].to != 40 || p[0].wait != 40 || p[1].to != 100 {
		t.Fatalf("%d phases: %+v", len(p), p[0])
	}
	text := timelineText("7_1", all)
	for _, want := range []string{"waited for files 0:41 of 1:40", "waits for files: python -m job, loads numpy, scipy", "computes: python -m job"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in\n%s", want, text)
		}
	}
}

func TestWatchedJob(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	env := watched([]string{"A=1"})
	path, ok := strings.CutPrefix(env[len(env)-1], "BASH_ENV=")
	if !ok {
		t.Fatal(env)
	}
	cmd := exec.Command("bash", "-c", "wait; echo \"$A ${BASH_ENV-gone}\"") // outside a job it does nothing
	cmd.Env = append(env, "PATH="+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err != nil || string(out) != "1 gone\n" {
		t.Errorf("%s: %q %v", path, out, err)
	}
	own := filepath.Join(t.TempDir(), "own.sh")
	os.WriteFile(own, []byte("A=own"), 0o600)
	cmd = exec.Command("bash", "-c", "echo \"$A $BASH_ENV\"")
	cmd.Env = append(watched([]string{"A=1", "BASH_ENV=" + own}), "PATH="+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err != nil || string(out) != "own "+own+"\n" {
		t.Errorf("the file of the user must still run: %q %v", out, err)
	}
	if got := watched([]string{"SLURM_TIMELINE=off"}); len(got) != 1 {
		t.Errorf("must be off: %v", got)
	}
}

func TestCheckKnowsHome(t *testing.T) {
	v := &shellVars{vals: map[string]string{"HOME": "/me"}}
	for in, want := range map[string]string{"~/a.py x": "/me/a.py", "\"~/a\"": "~/a", "a~/b": "a~/b", "~bob/x": "~bob/x"} {
		word, _ := shellWord(in)
		if got, ok := v.expand(word); !ok || got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}

func TestCheckFollowsHome(t *testing.T) {
	home := t.TempDir()
	os.WriteFile(filepath.Join(home, "a.py"), []byte("import os\n"), 0o600)
	script := filepath.Join(home, "job.sh")
	os.WriteFile(script, []byte("#!/bin/bash\ncd ~\npython3 ~/a.py\nsource ~/none.sh\n"), 0o600)
	problems, _ := checkScript("/", script, nil, []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")})
	if len(problems) != 1 || !strings.Contains(problems[0], home+"/none.sh") {
		t.Errorf("got %q", problems)
	}
}

func TestBriefQueueAndNotes(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fakeSlurm(t)
	for id, args := range map[string][]string{"100": {"--comment=agent: try  lag 3", "job.sh"}, "402": {"--comment", "agent: long run", "job.sh"}, "200": {"job.sh", "--comment=not mine"}} {
		if err := (&submission{ID: id, Args: args}).save(); err != nil {
			t.Fatal(err)
		}
	}
	notes := loadNotes(nil)
	if notes["100"] != "agent: try lag 3" || notes["200"] != "" {
		t.Errorf("notes: %q", notes)
	}
	if again := loadNotes(notes); len(again) != 0 {
		t.Errorf("known notes were read again: %v", again)
	}
	text := queueBrief(takeSnapshot(nil, "", false, true), notes)
	for _, want := range []string{"100 glasser on gpu-m: 1 of 32 done, 1 failed, 2 running", "28 waiting (JobArrayTaskLimit); note: agent: try lag 3", "300 after on cpu-m: 1 waiting (Dependency on 100_*)", "402 new: timeout", "note: agent: long run"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in\n%s", want, text)
		}
	}
	s := takeSnapshot(nil, "", false, true)
	m := &tui{snap: s, notes: notes, width: 120, height: 30}
	for id, want := range map[string]string{"100": "note: agent: try lag 3", "300": ""} {
		m.sel[screenJobs].key = "run " + id
		lines := strings.Split(m.View().Content, "\n")
		if got := plainLine(lines[len(lines)-2]); got != want || strings.Count(strings.Join(lines, "\n"), "note: ") > 1 {
			t.Errorf("note of %s: %q", id, got)
		}
	}
}

func TestLogText(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.out")
	os.WriteFile(path, []byte("start\n10%\r50%\r100%\n\nwarn a\n  code\nwarn a\n  code\nwarn a\n  code\nx 1\nend\n"), 0o600)
	got, err := logText(path, 50, "")
	if want := "start\n100%\nwarn a\n  code\n  (the 2 lines above 3 times)\nx 1\nend\n"; err != nil || got != want {
		t.Errorf("got %q %v", got, err)
	}
	if got, _ := logText(path, 50, "^x|nd$"); got != "x 1\nend\n" {
		t.Errorf("grep: %q", got)
	}
	if got, _ := logText(path, 1, ""); got != "end\n" {
		t.Errorf("tail: %q", got)
	}
	if _, err := logText(path, 1, "("); err == nil {
		t.Error("a bad pattern must be an error")
	}
}
