package main

import (
	"os"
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
	count := func(id string) int { return strings.Count(m.View().Content, id+" ") }
	if got := count("late"); got != 5 || strings.Count(m.View().Content, "+ 2 more") != 2 {
		t.Fatalf("%d failed jobs shown:\n%s", got, m.View().Content)
	}
	for range 5 {
		m.key("down")
	}
	m.key("enter")
	if view := m.View().Content; count("late") != 7 || count("ok") != 5 || !strings.Contains(view, ">   202") {
		t.Errorf("enter must show the others and select the first of them:\n%s", view)
	}
	m.key("down")
	m.key("down")
	m.key("enter")
	if count("late") != 5 {
		t.Errorf("enter must hide them again:\n%s", m.View().Content)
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
