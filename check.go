package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

//go:embed checker.py
var checkerCode string

// shellVars knows the variables of a job script as far as they are certain. A
// value that depends on a command, or is set twice, is unknown.
type shellVars struct {
	vals map[string]string
	bad  map[string]bool
	args []string
}

// expand replaces the variables in a word. It returns false when the value
// cannot be known before the job runs.
func (v *shellVars) expand(s string) (string, bool) {
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '`' {
			return "", false
		}
		if s[i] != '$' || i+1 == len(s) {
			out.WriteByte(s[i])
			continue
		}
		rest := s[i+1:]
		if rest[0] == '{' {
			depth, end := 0, -1
			for j := 0; j < len(rest) && end < 0; j++ {
				switch rest[j] {
				case '{':
					depth++
				case '}':
					if depth--; depth == 0 {
						end = j
					}
				}
			}
			if end < 0 {
				return "", false
			}
			val, ok := v.param(rest[1:end])
			if !ok {
				return "", false
			}
			out.WriteString(val)
			i += end + 1
			continue
		}
		name := nameRe.FindString(rest)
		if name == "" {
			return "", false // $(...), $@, $?
		}
		val, ok := v.param(name)
		if !ok {
			return "", false
		}
		out.WriteString(val)
		i += len(name)
	}
	return out.String(), true
}

// shellWord takes the first word of a line. A ${...} or $(...) belongs to the
// word with everything in it; quotes around the parts are dropped.
func shellWord(s string) (word, rest string) {
	var out strings.Builder
	quote, depth := byte(0), 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '$' && i+1 < len(s) && (s[i+1] == '{' || s[i+1] == '(') && quote != '\'':
			depth++
			out.WriteString(s[i : i+2])
			i++
		case depth > 0:
			if c == '(' || c == '{' {
				depth++
			} else if c == ')' || c == '}' {
				depth--
			}
			out.WriteByte(c)
		case c == quote && quote != 0:
			quote = 0
		case quote == 0 && (c == '"' || c == '\''):
			quote = c
		case quote == 0 && (c == ' ' || c == '\t' || c == ';'):
			return out.String(), s[i:]
		case c == '~' && quote == 0 && out.Len() == 0 && (i+1 == len(s) || strings.IndexByte("/ \t;", s[i+1]) >= 0):
			out.WriteString("${HOME}")
		case c == '$' && quote == '\'':
			out.WriteString("`") // literal text, which this reader does not follow
		default:
			out.WriteByte(c)
		}
	}
	return out.String(), ""
}

var nameRe = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*|[1-9])`)

// param expands what stands between the braces of ${...}.
func (v *shellVars) param(s string) (string, bool) {
	name := nameRe.FindString(s)
	if name == "" || v.bad[name] {
		return "", false
	}
	val, set := v.vals[name]
	if name[0] <= '9' {
		n := int(name[0] - '1')
		if set = n < len(v.args); set {
			val = v.args[n]
		}
	}
	op := s[len(name):]
	switch {
	case op == "":
		return val, set
	case strings.HasPrefix(op, ":-"):
		if val != "" {
			return val, true
		}
		return v.expand(strings.Trim(op[2:], `"'`))
	case strings.HasPrefix(op, ":+"):
		if val == "" {
			return "", true
		}
		return v.expand(strings.Trim(op[2:], `"'`))
	case strings.HasPrefix(op, ":?") || op[0] == '?':
		return val, val != ""
	}
	return "", false
}

var (
	homeRe    = regexp.MustCompile(`(^|\s)~(/|\s|$)`)
	assignRe  = regexp.MustCompile(`^(?:export\s+|readonly\s+|local\s+)?([A-Za-z_][A-Za-z0-9_]*)=(.*)$`)
	heredocRe = regexp.MustCompile(`<<-?\s*['"]?([A-Za-z_]\w*)['"]?`)
	pythonRe  = regexp.MustCompile(`^python[0-9.]*$`)
	lineEndRe = regexp.MustCompile(`\\\n\s*`)
)

// checkScript looks for reasons why a job script must fail, without running
// it. It reports only what is certain and stays silent about the rest.
func checkScript(dir, script string, args, env []string) (problems, notes []string) {
	path := script
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return []string{err.Error()}, nil
	}
	first, _, _ := strings.Cut(string(data), "\n")
	if !strings.Contains(first, "sh") {
		return nil, nil // not a shell script; sbatch itself rejects a file without #!
	}
	syntax := exec.Command("bash", "-n", path)
	syntax.Env = append(os.Environ(), "LC_ALL=C")
	if out, err := syntax.CombinedOutput(); err != nil {
		if _, ran := err.(*exec.ExitError); ran {
			return []string{firstNonEmptyLine(string(out))}, nil
		}
	}

	v := &shellVars{vals: map[string]string{}, bad: map[string]bool{}, args: args}
	for _, kv := range env {
		k, val, _ := strings.Cut(kv, "=")
		v.vals[k] = val
	}
	v.vals["SLURM_SUBMIT_DIR"] = dir
	// Slurm runs a copy of the script, so its own place is not known here.
	for _, name := range []string{"BASH_SOURCE", "SLURM_ARRAY_TASK_ID", "SLURM_JOB_ID", "TMPDIR", "SLURM_TMPDIR"} {
		v.bad[name] = true
	}
	add := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }
	set := map[string]bool{}
	cwd, until, shifted := dir, "", false
	for _, line := range strings.Split(lineEndRe.ReplaceAllString(string(data), " "), "\n") {
		if until != "" {
			if strings.TrimSpace(line) == until {
				until = ""
			}
			continue
		}
		indented := strings.TrimLeft(line, " \t") != line
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		if m := heredocRe.FindStringSubmatch(line); m != nil {
			until = m[1]
		}
		if m := assignRe.FindStringSubmatch(line); m != nil && !strings.HasPrefix(m[2], "(") {
			word, rest := shellWord(m[2])
			val, ok := v.expand(word)
			rest = strings.TrimSpace(rest)
			more := rest != "" && !strings.HasPrefix(line, "export") && rest[0] != '#' // X=1 command
			// Inside an if or a loop it may not run at all.
			if !ok || indented || set[m[1]] || more {
				v.bad[m[1]] = true
			} else {
				v.vals[m[1]] = val
			}
			set[m[1]] = true
			continue
		}
		words, err := splitWords(homeRe.ReplaceAllString(line, "$1$${HOME}$2"))
		if err != nil || len(words) == 0 {
			continue
		}
		switch words[0] {
		case "shift":
			shifted = true
			v.bad["1"], v.bad["2"], v.bad["3"] = true, true, true
			continue
		case "cd":
			if len(words) > 2 && words[1] == "--" {
				words = words[1:]
			}
			if len(words) > 1 && !indented && !strings.HasPrefix(words[1], "-") {
				to, ok := v.expand(words[1])
				if !ok {
					cwd = ""
				} else if filepath.IsAbs(to) {
					cwd = to
				} else if cwd != "" {
					cwd = filepath.Join(cwd, to)
				}
			} else {
				cwd = ""
			}
			if cwd != "" {
				if _, err := os.Stat(cwd); os.IsNotExist(err) {
					add("line \"%s\": there is no folder %s", line, cwd)
					return problems, notes
				}
			}
			continue
		case "source", ".":
			if len(words) > 1 && !indented {
				file, ok := v.expand(words[1])
				if ok && !filepath.IsAbs(file) && strings.Contains(file, "/") && cwd != "" {
					file = filepath.Join(cwd, file)
				}
				if _, err := os.Stat(file); ok && filepath.IsAbs(file) && os.IsNotExist(err) {
					add("line \"%s\": there is no file %s. The job is submitted from %s", line, file, dir)
				}
			}
			continue
		}
		found, err := checkPython(v, words, cwd, shifted, indented)
		problems = append(problems, found...)
		if err != nil {
			notes = append(notes, "the imports were not checked: "+err.Error())
		}
	}
	return problems, notes
}

// checkPython looks at one line of the script that starts Python.
func checkPython(v *shellVars, words []string, cwd string, shifted, indented bool) ([]string, error) {
	at, python := -1, ""
	for i, w := range words[:min(len(words), 8)] {
		if p, ok := v.expand(w); ok && pythonRe.MatchString(filepath.Base(p)) {
			at, python = i, p
			break
		}
	}
	if at < 0 || cwd == "" {
		return nil, nil
	}
	if at == 0 && filepath.IsAbs(python) && !indented {
		if _, err := os.Stat(python); os.IsNotExist(err) {
			return []string{"there is no " + python}, nil
		}
	}
	var rest []string
	for _, w := range words[at+1:] {
		if w == "$@" && !shifted {
			rest = append(rest, v.args...)
			continue
		}
		val, ok := v.expand(w)
		if !ok {
			val = "?"
		}
		rest = append(rest, val)
	}
	job := struct {
		Roots  []string `json:"roots"`
		Module string   `json:"module,omitempty"`
		File   string   `json:"file,omitempty"`
		Sub    string   `json:"sub,omitempty"`
		Own    bool     `json:"own"`
	}{}
	job.Roots = []string{}
	for len(rest) > 0 && (rest[0] == "-u" || rest[0] == "-O" || rest[0] == "-B") {
		rest = rest[1:]
	}
	switch {
	case len(rest) > 1 && rest[0] == "-m":
		job.Module, job.Roots = rest[1], []string{cwd}
		if !moduleRe.MatchString(job.Module) {
			return nil, nil
		}
		rest = rest[2:]
	case len(rest) > 0 && strings.HasSuffix(rest[0], ".py"):
		job.File = rest[0]
		if !filepath.IsAbs(job.File) {
			job.File = filepath.Join(cwd, job.File)
		}
		if strings.Contains(job.File, "?") {
			return nil, nil
		}
		if _, err := os.Stat(job.File); os.IsNotExist(err) {
			return []string{"there is no file " + job.File}, nil
		}
		rest = rest[1:]
	default:
		return nil, nil
	}
	if len(rest) > 0 && rest[0] != "?" && !strings.HasPrefix(rest[0], "-") {
		job.Sub = rest[0]
	}
	if v.bad["PYTHONPATH"] {
		return nil, nil
	}
	for _, p := range filepath.SplitList(v.vals["PYTHONPATH"]) {
		if p == "" {
			continue
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		job.Roots = append(job.Roots, p)
	}
	job.Own = filepath.IsAbs(python)
	if !job.Own {
		python = "python3" // the job may load another one, so only the project counts
	}
	input, _ := json.Marshal(job)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, "-I", "-c", checkerCode)
	cmd.Stdin = strings.NewReader(string(input))
	out, err := cmd.Output()
	var problems []string
	if ctx.Err() != nil {
		return nil, errors.New("the disk is too slow right now")
	}
	if err == nil {
		err = json.Unmarshal(out, &problems)
	}
	if ee, ok := err.(*exec.ExitError); ok {
		lines := strings.Split(strings.TrimSpace(string(ee.Stderr)), "\n")
		err = errors.New(lines[len(lines)-1])
	}
	return problems, err
}

var moduleRe = regexp.MustCompile(`^[A-Za-z_][\w.]*$`)

// checkJob is checkScript for the arguments of sbatch, with the limits of the
// partition. Notes do not stop a job.
func checkJob(dir string, args, env []string) (problems, notes []string) {
	opts, rest := parseSbatch(args)
	if len(rest) == 0 {
		return nil, nil
	}
	env = slices.Clone(env)
	for _, o := range opts {
		if o.name == "export" {
			for _, kv := range strings.Split(o.value, ",") {
				if strings.Contains(kv, "=") {
					env = append(env, kv)
				}
			}
		}
		if o.name == "chdir" || o.name == "D" {
			dir = filepath.Join(dir, o.value)
			if filepath.IsAbs(o.value) {
				dir = o.value
			}
		}
	}
	var inScript, unsure []string
	done := make(chan bool)
	go func() {
		inScript, unsure = checkScript(dir, rest[0], rest[1:], env)
		close(done)
	}()
	if c, err := loadCluster(); err == nil {
		f := newForm(template{dir: dir, script: rest[0], old: &submission{Args: args}})
		_, bad, note := f.rules(c)
		problems, notes = bad, note
	}
	<-done
	return append(problems, inScript...), append(notes, unsure...)
}

// cmdSubmit is cmdRun for programs: it submits nothing that must fail.
func cmdSubmit(args []string) error {
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	if problems, _ := checkJob(dir, args, os.Environ()); len(problems) > 0 {
		return errors.New("not submitted, this job would fail:\n- " + strings.Join(problems, "\n- "))
	}
	return cmdRun(args)
}

func cmdCheck(args []string) error {
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	if _, rest := parseSbatch(args); len(rest) == 0 {
		return errors.New("usage: slurm check [sbatch options] script [arguments]")
	}
	problems, notes := checkJob(dir, args, os.Environ())
	for _, p := range problems {
		fmt.Println(red("problem: ") + p)
	}
	for _, n := range notes {
		fmt.Println(yellow("note: ") + n)
	}
	if len(problems) > 0 {
		os.Exit(1)
	}
	fmt.Println("no problem found")
	return nil
}
