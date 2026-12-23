package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"
)

// submission is what slurm run saves about a job, so that it can be repeated.
// Slurm itself keeps neither the command nor the environment.
type submission struct {
	ID      string    `json:"id"`
	Time    time.Time `json:"time"`
	Dir     string    `json:"dir"`
	Args    []string  `json:"args"`             // everything after sbatch
	Env     []string  `json:"env"`              // KEY=value
	Hidden  []string  `json:"hidden,omitempty"` // names of secrets, whose values are not saved
	RerunOf string    `json:"rerun_of,omitempty"`
	RerunAs []string  `json:"rerun_as,omitempty"`
}

const keepSubmissions = 30 * 24 * time.Hour

func submissionPath(id string) string {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		base = filepath.Join(os.Getenv("HOME"), ".local", "state")
	}
	return filepath.Join(base, "slurm-status", "jobs", id+".json")
}

func (s *submission) save() error {
	path := submissionPath(s.ID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	old, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "*.json"))
	for _, f := range old {
		if info, err := os.Stat(f); err == nil && time.Since(info.ModTime()) > keepSubmissions {
			os.Remove(f)
			os.RemoveAll(filepath.Dir(timelinePath(strings.TrimSuffix(filepath.Base(f), ".json"))))
		}
	}
	return nil
}

func loadSubmission(id string) (*submission, error) {
	data, err := os.ReadFile(submissionPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%s was not started with slurm run, so its command is unknown", id)
	}
	if err != nil {
		return nil, err
	}
	s := &submission{}
	if err := json.Unmarshal(data, s); err != nil {
		return nil, fmt.Errorf("saved command of %s: %w", id, err)
	}
	return s, nil
}

var (
	secretRe = regexp.MustCompile(`(?i)token|secret|passw|credential|api_?key|private_?key|_key$|cookie`)
	// Variables of the login session rather than of the work.
	sessionRe = regexp.MustCompile(`^(SLURM_|SSH_|TMUX|STY$|TERM$|DISPLAY$|SHLVL$|_$|PWD$|OLDPWD$|XDG_SESSION|XDG_RUNTIME|DBUS_|PROMPT_COMMAND$|PS1$)`)
)

func splitEnv(env []string) (saved, hidden []string) {
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		switch {
		case sessionRe.MatchString(name):
		case secretRe.MatchString(name):
			hidden = append(hidden, name)
		default:
			saved = append(saved, kv)
		}
	}
	return
}

// environ rebuilds the environment of the submission. Variables that were set
// only now are left out; secrets come from the current shell.
func (s *submission) environ() []string {
	env := append([]string{}, s.Env...)
	for _, name := range append([]string{"SLURM_CONF"}, s.Hidden...) {
		if v, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+v)
		}
	}
	return append(env, "PWD="+s.Dir)
}

// sbatch options that stand alone. All others take the next argument as their
// value, unless it is attached.
var sbatchFlags = map[string]bool{
	"contiguous": true, "exclusive": true, "get-user-env": true, "help": true, "hold": true, "ignore-pbs": true,
	"nice": true, "no-kill": true, "no-requeue": true, "overcommit": true, "oversubscribe": true, "parsable": true,
	"propagate": true, "quiet": true, "reboot": true, "requeue": true, "share": true, "spread-job": true,
	"test-only": true, "usage": true, "use-min-nodes": true, "verbose": true, "version": true, "wait": true,
}

type sbatchOption struct {
	name, value string
	words       []string
}

// parseSbatch splits sbatch arguments into options and the rest, which is the
// script with its own arguments.
func parseSbatch(args []string) (opts []sbatchOption, rest []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return opts, args[i+1:]
		}
		if len(a) < 2 || a[0] != '-' {
			return opts, args[i:]
		}
		o := sbatchOption{words: []string{a}}
		alone := false
		if long, ok := strings.CutPrefix(a, "--"); ok {
			var attached bool
			o.name, o.value, attached = strings.Cut(long, "=")
			alone = attached || sbatchFlags[o.name]
		} else {
			o.name, o.value = a[1:2], strings.TrimPrefix(a[2:], "=")
			alone = o.value != "" || strings.Contains("hHkOQsvVW", o.name)
		}
		if !alone && i+1 < len(args) {
			i++
			o.value = args[i]
			o.words = append(o.words, args[i])
		}
		opts = append(opts, o)
	}
	return opts, nil
}

// startsOnce tells whether an option only made sense for the first submission:
// the job has started before, so what it waited for is done.
func startsOnce(o sbatchOption) bool {
	return slices.Contains([]string{"dependency", "d", "parsable", "wait", "W"}, o.name)
}

func hasOption(opts []sbatchOption, names ...string) bool {
	return slices.ContainsFunc(opts, func(o sbatchOption) bool { return slices.Contains(names, o.name) })
}

// sbatchNotes takes what sbatch says about a job it accepts. The live view
// turns it off, because it would write across the screen.
var sbatchNotes io.Writer = os.Stderr

// submit runs sbatch and returns the job ID.
func submit(dir string, args, env []string) (string, error) {
	sbatch, err := realSbatch()
	if err != nil {
		return "", err
	}
	cmd := exec.Command(sbatch, append([]string{"--parsable"}, args...)...)
	cmd.Dir, cmd.Env = dir, watched(env)
	var msg strings.Builder
	cmd.Stderr = &msg
	out, err := cmd.Output()
	if err != nil {
		if text := strings.TrimSpace(msg.String()); text != "" {
			return "", errors.New(text)
		}
		return "", err
	}
	fmt.Fprint(sbatchNotes, msg.String())
	id, _, _ := strings.Cut(strings.TrimSpace(firstNonEmptyLine(string(out))), ";")
	if !allDigits(id) {
		return "", fmt.Errorf("sbatch gave no job ID: %q", out)
	}
	return id, nil
}

// cmdRun is sbatch that remembers how the job was started, and refuses a job
// over a limit, which Slurm would accept and never start.
func cmdRun(args []string) error { return run(args, checkLimits) }

// cmdSubmit is cmdRun for programs: it also reads the script and its code, and
// submits nothing that must fail.
func cmdSubmit(args []string) error { return run(args, checkJob) }

func run(args []string, check func(dir string, args, env []string, stdin string) (problems, notes []string)) error {
	opts, script := parseSbatch(args)
	wrapped := hasOption(opts, "wrap")
	question := hasOption(opts, "help", "usage", "version", "test-only", "h", "V")
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	var stdin []byte
	if !question {
		if len(script) == 0 && !wrapped {
			if stdin, err = io.ReadAll(os.Stdin); err != nil {
				return err
			}
		}
		if problems, _ := check(dir, args, os.Environ(), string(stdin)); len(problems) > 0 {
			return errors.New("not submitted, this job would fail or never start:\n- " + strings.Join(problems, "\n- "))
		}
	}
	if question || len(script) == 0 && !wrapped {
		// Nothing that could be repeated: a question to sbatch, or a script from standard input.
		sbatch, err := realSbatch()
		if err != nil {
			return err
		}
		cmd := exec.Command(sbatch, args...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if !question {
			cmd.Stdin = bytes.NewReader(stdin)
		}
		return cmd.Run()
	}
	id, saveErr := submitAndSave(dir, args, os.Environ())
	if id == "" {
		return saveErr
	}
	if hasOption(opts, "parsable") {
		fmt.Println(id)
	} else {
		fmt.Println("Submitted batch job " + id)
	}
	if saveErr != nil {
		fmt.Fprintln(os.Stderr, "slurm: "+saveErr.Error())
	}
	return nil
}

// rerunPlan is a rerun that waits for a yes.
type rerunPlan struct {
	old  *submission
	args []string
	what string
}

// planRerun prepares to repeat a job. For an array, only the failed tasks run
// again; for the ID of a single task, only that one. Options in extra replace
// those of the first run.
func planRerun(id string, extra ...string) (*rerunPlan, error) {
	if id == "" {
		return nil, errors.New("usage: slurm rerun <jobid>")
	}
	key, sub, single := strings.Cut(id, "_")
	old, err := loadSubmission(key)
	if err != nil {
		return nil, err
	}
	out, err := query(15*time.Second, "sacct", "-j", key, "-X", "-n", "-P", acctFormat)
	if err != nil {
		return nil, err
	}
	var tasks []int
	name, array := "", false
	for _, e := range parseAcct(out) {
		name = e.Name
		_, index, isTask := strings.Cut(e.ID, "_")
		array = array || isTask
		if single && index != sub {
			continue
		}
		again := isFailState(e.State)
		if single || !isTask { // asked for by name, so cancelled counts as well
			again = again || e.State == "CANCELLED"
		}
		if !again {
			if single || !isTask {
				return nil, fmt.Errorf("%s is %s, there is nothing to rerun", id, strings.ToLower(e.State))
			}
			continue
		}
		n, err := strconv.Atoi(index)
		if isTask && err != nil {
			continue
		}
		tasks = append(tasks, n)
	}
	if len(tasks) == 0 {
		return nil, fmt.Errorf("%s has no failed tasks", id)
	}

	opts, rest := parseSbatch(old.Args)
	changed, _ := parseSbatch(extra)
	limit := ""
	p := &rerunPlan{old: old, what: name}
	for _, o := range opts {
		switch o.name {
		case "array", "a":
			if _, n, ok := strings.Cut(o.value, "%"); ok {
				limit = "%" + n
			}
		default:
			if !startsOnce(o) && !replaced(o, changed) {
				p.args = append(p.args, o.words...)
			}
		}
	}
	p.args = append(p.args, extra...)
	if array {
		spec := compactRange(tasks)
		p.args = append(p.args, "--array="+spec+limit)
		p.what = fmt.Sprintf("%d failed tasks (%s) of %s", len(tasks), spec, name)
		if len(tasks) == 1 {
			p.what = fmt.Sprintf("task %s of %s", spec, name)
		}
	}
	p.args = append(p.args, rest...)
	if n := len(old.RerunAs); n > 0 {
		p.what += ", already rerun as " + old.RerunAs[n-1]
	}
	return p, nil
}

// replaced tells whether o is set anew. An option may have a short and a long
// name.
func replaced(o sbatchOption, by []sbatchOption) bool {
	long := map[string]string{"t": "time", "c": "cpus-per-task", "p": "partition", "J": "job-name"}
	name := func(o sbatchOption) string {
		if n := long[o.name]; n != "" {
			return n
		}
		return o.name
	}
	return slices.ContainsFunc(by, func(b sbatchOption) bool { return name(b) == name(o) })
}

func (p *rerunPlan) problems() []string {
	problems, _ := checkJob(p.old.Dir, p.args, p.old.environ(), "")
	return problems
}

func (p *rerunPlan) command() string { return commandLine(p.args) }

func (p *rerunPlan) run() (string, error) {
	id, err := submit(p.old.Dir, p.args, p.old.environ())
	if err != nil {
		return "", err
	}
	next := *p.old
	next.ID, next.Time, next.Args, next.RerunOf, next.RerunAs = id, time.Now(), p.args, p.old.ID, nil
	p.old.RerunAs = append(p.old.RerunAs, id)
	if err := errors.Join(next.save(), p.old.save()); err != nil {
		return id, fmt.Errorf("%s runs, but its command could not be saved: %w", id, err)
	}
	return id, nil
}

func cmdRerun(args []string) error {
	yes, show := false, false
	id, expect := "", ""
	var extra []string
	for _, a := range args {
		switch {
		case a == "-y":
			yes = true
		case a == "--plan":
			show = true
		case strings.HasPrefix(a, "--expect="):
			expect = strings.TrimPrefix(a, "--expect=")
		case strings.HasPrefix(a, "--") && strings.Contains(a, "="):
			extra = append(extra, a)
		case id == "":
			id = a
		default:
			return fmt.Errorf("cannot use %q; write options as --mem=16G", a)
		}
	}
	p, err := planRerun(id, extra...)
	if err != nil {
		return err
	}
	if expect != "" && expect != p.command() {
		return errors.New("nothing submitted, the plan has changed to: " + p.command())
	}
	problems := p.problems()
	fmt.Printf("rerun %s\n  in   %s\n  with %s\n", p.what, p.old.Dir, p.command())
	for _, text := range problems {
		fmt.Println(red("problem: ") + text)
	}
	if show {
		return nil
	}
	if yes && len(problems) > 0 {
		return errors.New("nothing submitted, this job would fail")
	}
	if !yes {
		if !term.IsTerminal(int(os.Stdin.Fd())) {
			return errors.New("nothing submitted; add -y to submit without a question")
		}
		fmt.Print("The script runs as it is now. Submit? [y/N] ")
		answer, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
			fmt.Println("nothing submitted")
			return nil
		}
	}
	id, err = p.run()
	if id != "" {
		fmt.Println("Submitted batch job " + id)
	}
	return err
}

// compactRange writes 1,2,3,7 as 1-3,7.
func compactRange(nums []int) string {
	nums = slices.Compact(slices.Sorted(slices.Values(nums)))
	var parts []string
	for i := 0; i < len(nums); {
		j := i
		for j+1 < len(nums) && nums[j+1] == nums[j]+1 {
			j++
		}
		part := strconv.Itoa(nums[i])
		if j > i {
			part += "-" + strconv.Itoa(nums[j])
		}
		parts = append(parts, part)
		i = j + 1
	}
	return strings.Join(parts, ",")
}

var plainWordRe = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

func shellQuote(s string) string {
	if plainWordRe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
