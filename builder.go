package main

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
)

// template is something the builder can start from: a script in a project, or
// an earlier submission.
type template struct {
	dir, script string
	old         *submission // nil for a plain script
}

// scriptDirs are the places in a project where job scripts usually are.
var scriptDirs = []string{".", "cluster/slurm", "slurm", "scripts", "jobs"}

// findTemplates lists earlier submissions, newest first, then the job scripts
// of the given projects.
func findTemplates(projects []string) []template {
	var list []template
	files, _ := filepath.Glob(submissionPath("*"))
	var saved []*submission
	for _, f := range files {
		if s, err := loadSubmission(strings.TrimSuffix(filepath.Base(f), ".json")); err == nil {
			saved = append(saved, s)
		}
	}
	sort.Slice(saved, func(i, j int) bool { return saved[i].Time.After(saved[j].Time) })
	seen := map[string]bool{}
	for _, s := range saved {
		_, rest := parseSbatch(s.Args)
		key := s.Dir + "\x00" + strings.Join(rest, "\x00")
		if len(rest) == 0 || seen[key] || s.RerunOf != "" || len(list) == 10 {
			continue
		}
		seen[key] = true
		list = append(list, template{dir: s.Dir, script: rest[0], old: s})
	}
	for _, dir := range projects {
		if dir == "" || seen["project "+dir] {
			continue
		}
		seen["project "+dir] = true
		for _, sub := range scriptDirs {
			for _, ext := range []string{"*.sh", "*.sbatch", "*.slurm"} {
				names, _ := filepath.Glob(filepath.Join(dir, sub, ext))
				for _, path := range names {
					if len(directives(path)) > 0 {
						rel, _ := filepath.Rel(dir, path)
						list = append(list, template{dir: dir, script: rel})
					}
				}
			}
		}
	}
	return list
}

// directives reads the #SBATCH options at the top of a job script.
func directives(path string) []sbatchOption {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	head, _ := io.ReadAll(io.LimitReader(f, 8<<10))
	var opts []sbatchOption
	for _, line := range strings.Split(string(head), "\n") {
		text, ok := strings.CutPrefix(line, "#SBATCH")
		if !ok {
			continue
		}
		words, err := splitWords(text)
		if err != nil {
			continue
		}
		if i := slices.IndexFunc(words, func(w string) bool { return strings.HasPrefix(w, "#") }); i >= 0 {
			words = words[:i]
		}
		found, _ := parseSbatch(words)
		opts = append(opts, found...)
	}
	return opts
}

// splitWords splits text like a shell, with quotes and backslashes, but
// expands nothing.
func splitWords(text string) ([]string, error) {
	var words []string
	var word strings.Builder
	quote, started, escaped := rune(0), false, false
	for _, r := range text {
		switch {
		case escaped:
			word.WriteRune(r)
			escaped = false
		case r == '\\' && quote != '\'':
			started, escaped = true, true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				word.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, started = r, true
		case r == ' ' || r == '\t':
			if started {
				words = append(words, word.String())
				word.Reset()
				started = false
			}
		default:
			word.WriteRune(r)
			started = true
		}
	}
	if quote != 0 || escaped {
		return nil, errors.New("a quote is not closed")
	}
	if started {
		words = append(words, word.String())
	}
	return words, nil
}

type field struct {
	label, long, short string // short is the one-letter option
	hint               string
	value              string
	fromScript         string
}

// form is the job that is being put together.
type form struct {
	from   template
	fields []field // the last one holds the script arguments
	kept   []string
	at     int
}

func newForm(t template) *form {
	f := &form{from: t, fields: []field{
		{label: "Array", long: "array", short: "a", hint: "such as 1-29 or 1-29%8"},
		{label: "Memory", long: "mem", short: "", hint: "left/right to change"},
		{label: "Time", long: "time", short: "t", hint: "left/right to change"},
		{label: "CPUs", long: "cpus-per-task", short: "c", hint: "left/right to change"},
		{label: "Partition", long: "partition", short: "p", hint: "left/right to choose"},
		{label: "Job name", long: "job-name", short: "J"},
		{label: "Arguments", hint: "for the script itself"},
	}}
	path := t.path()
	set := func(o sbatchOption, put func(*field)) bool {
		for i := range f.fields {
			if x := &f.fields[i]; x.long != "" && (o.name == x.long || o.name == x.short) {
				put(x)
				return true
			}
		}
		return false
	}
	for _, o := range directives(path) {
		set(o, func(x *field) { x.fromScript = o.value })
	}
	if t.old == nil {
		return f
	}
	opts, rest := parseSbatch(t.old.Args)
	for _, o := range opts {
		if set(o, func(x *field) { x.value = o.value }) || startsOnce(o) {
			continue
		}
		f.kept = append(f.kept, o.words...)
	}
	var quoted []string
	for _, a := range rest[1:] {
		quoted = append(quoted, shellQuote(a))
	}
	f.fields[len(f.fields)-1].value = strings.Join(quoted, " ")
	return f
}

// args builds the sbatch arguments. Empty fields are left to the script.
func (f *form) args() ([]string, error) {
	args := slices.Clone(f.kept)
	for _, x := range f.fields {
		if v := strings.TrimSpace(x.value); x.long != "" && v != "" {
			args = append(args, "--"+x.long+"="+v)
		}
	}
	words, err := splitWords(f.fields[len(f.fields)-1].value)
	if err != nil {
		return nil, err
	}
	return append(append(args, f.from.script), words...), nil
}

// environ is the environment for the job: that of the earlier submission, or
// the one this program was started in.
func (f *form) environ() []string {
	if f.from.old != nil {
		return f.from.old.environ()
	}
	return cleanEnv()
}

func commandLine(args []string) string {
	words := []string{"sbatch"}
	for _, a := range args {
		words = append(words, shellQuote(a))
	}
	return strings.Join(words, " ")
}

type templatesMsg struct{ list []template }

// openBuilder shows the list of scripts to choose from.
func (m *tui) openBuilder() tea.Cmd {
	m.screen, m.filter, m.templates = screenPick, "", nil
	m.sel[screenPick], m.pos[screenPick], m.top[screenPick] = row{}, 0, 0
	here, _ := os.Getwd()
	projects := []string{here}
	if m.snap != nil {
		for i := len(m.snap.acct) - 1; i >= 0; i-- {
			projects = append(projects, m.snap.acct[i].WorkDir)
		}
	}
	return tea.Batch(readCluster, func() tea.Msg {
		list := findTemplates(projects)
		if list == nil {
			list = []template{}
		}
		return templatesMsg{list}
	})
}

func (m *tui) pickRows() []row {
	if m.templates == nil {
		return []row{{text: dim("looking for job scripts...")}}
	}
	var rows []row
	title := ""
	for i, t := range m.templates {
		head, text := "SCRIPTS IN "+t.dir, t.script
		if t.old != nil {
			head = "SUBMITTED BEFORE"
			text = fmt.Sprintf("%-10s %s", t.old.Time.Format("Mon 15:04"), strings.TrimPrefix(commandLine(t.old.Args), "sbatch "))
		}
		if !strings.Contains(strings.ToLower(text), strings.ToLower(m.filter)) {
			continue
		}
		if head != title {
			if title != "" {
				rows = append(rows, row{})
			}
			rows = append(rows, row{text: dim(head)})
			title = head
		}
		key := fmt.Sprint(i)
		rows = append(rows, row{key: key, id: key, text: text})
	}
	if len(rows) == 0 && len(m.templates) == 0 {
		return []row{{text: "no job scripts found; start this in your project folder"}}
	}
	if len(rows) == 0 {
		return []row{{text: "no script matches " + m.filter}}
	}
	return rows
}

func (m *tui) formLines() []string {
	f := m.form
	env := "this shell"
	if f.from.old != nil {
		env = "saved with " + f.from.old.ID
	}
	lines := make([]string, 0, len(f.fields)+6)
	for i, x := range f.fields {
		mark, cursor := "  ", ""
		if i == f.at {
			mark, cursor = yellow("> "), yellow("_")
		}
		note := x.hint
		if x.fromScript != "" {
			note = "script: " + x.fromScript
		}
		if note != "" {
			note = "   " + dim(note)
		}
		if x.value != "" && x.fromScript == "" {
			note = ""
		}
		lines = append(lines, fmt.Sprintf("%s%-10s %s%s%s", mark, x.label, x.value, cursor, note))
	}
	lines = append(lines, "", dim("folder ")+f.from.dir, dim("environment ")+env)
	args, err := f.args()
	if err != nil {
		return append(lines, red(err.Error()))
	}
	lines = append(lines, green(commandLine(args)))
	if m.cluster == nil {
		return lines
	}
	return append(append(lines, ""), f.checks(m.cluster)...)
}

func (m *tui) keyForm(k string) tea.Cmd {
	f := m.form
	x := &f.fields[f.at]
	switch k {
	case "esc":
		m.screen = screenPick
	case "up", "shift+tab":
		f.at = max(0, f.at-1)
	case "down", "tab":
		f.at = min(len(f.fields)-1, f.at+1)
	case "enter", "ctrl+s":
		if k == "enter" && f.at < len(f.fields)-1 {
			f.at++
			return nil
		}
		args, err := f.args()
		if err != nil {
			m.notice = red(err.Error())
			return nil
		}
		dir, env := f.from.dir, f.environ()
		m.ask = &question{"submit " + f.from.script + "?", func() tea.Msg {
			id, err := submitAndSave(dir, args, env)
			return submittedMsg{id, err}
		}}
	case "left", "right":
		if x.long == "partition" && m.cluster != nil {
			step := 1
			if k == "left" {
				step = -1
			}
			x.value = f.nextPartition(m.cluster, step)
			return nil
		}
		x.step(k == "right")
	case "ctrl+u":
		x.value = ""
	default:
		x.value = editText(x.value, k)
	}
	return nil
}

// usual are the values that left and right step through.
var usual = map[string][]string{
	"mem":           {"1G", "2G", "4G", "8G", "12G", "16G", "24G", "32G", "48G", "64G", "96G", "128G"},
	"time":          {"00:10:00", "00:30:00", "01:00:00", "02:00:00", "04:00:00", "06:00:00", "12:00:00", "24:00:00"},
	"cpus-per-task": {"1", "2", "4", "8", "16", "32"},
}

// step goes to the next usual value above or below the current one.
func (x *field) step(up bool) {
	size := func(v string) int64 {
		switch x.long {
		case "time":
			sec, _ := limitSec(v)
			return sec
		case "mem":
			if allDigits(v) {
				v += "M"
			}
			return memKib(v)
		}
		n, _ := strconv.ParseInt(v, 10, 64)
		return n
	}
	now := size(cmp.Or(strings.TrimSpace(x.value), x.fromScript))
	list := usual[x.long]
	if up {
		for _, v := range list {
			if size(v) > now {
				x.value = v
				return
			}
		}
		return
	}
	for _, v := range slices.Backward(list) {
		if size(v) < now {
			x.value = v
			return
		}
	}
}

// editText applies a key to a line of text.
func editText(text, k string) string {
	switch {
	case k == "backspace":
		if r := []rune(text); len(r) > 0 {
			return string(r[:len(r)-1])
		}
	case k == "space":
		return text + " "
	case len([]rune(k)) == 1:
		return text + k
	}
	return text
}

// submitAndSave submits a job and saves how. It returns the ID even when only
// the saving failed.
func submitAndSave(dir string, args, env []string) (string, error) {
	id, err := submit(dir, args, env)
	if err != nil {
		return "", err
	}
	s := &submission{ID: id, Time: time.Now(), Dir: dir, Args: args}
	s.Env, s.Hidden = splitEnv(env)
	if err := s.save(); err != nil {
		return id, fmt.Errorf("%s runs, but its command could not be saved: %w", id, err)
	}
	return id, nil
}
