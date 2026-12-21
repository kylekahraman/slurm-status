package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// note is the text of --comment, by which agents say what a job is for.
func (s *submission) note() string {
	opts, _ := parseSbatch(s.Args)
	note := ""
	for _, o := range opts {
		if o.name == "comment" {
			note = plainLine(strings.Join(strings.Fields(o.value), " "))
		}
	}
	return note
}

// loadNotes adds the notes of saved jobs that are not in known yet. It lists
// the folder once, so jobs without a note cost nothing.
func loadNotes(known map[string]string) map[string]string {
	found := map[string]string{}
	files, _ := os.ReadDir(filepath.Dir(submissionPath("x")))
	for _, f := range files {
		id, ok := strings.CutSuffix(f.Name(), ".json")
		if _, have := known[id]; !ok || have {
			continue
		}
		if s, err := loadSubmission(id); err == nil {
			found[id] = s.note()
		}
	}
	return found
}

// withNotes puts the note of a job below its row.
func withNotes(body []row, notes map[string]string, width int) []row {
	if len(notes) == 0 {
		return body
	}
	var out []row
	for i, r := range body {
		out = append(out, r)
		if r.id == "" && !r.part {
			continue
		}
		if i+1 < len(body) && body[i+1].part {
			continue // the error of the job goes on
		}
		at := i
		for at > 0 && body[at].part {
			at--
		}
		if note := notes[body[at].id]; note != "" && body[at].id != "" {
			out = append(out, row{part: true, text: dim("         " + trunc(note, max(20, width-9)))})
		}
	}
	return out
}

const briefEnded = 10

// queueBrief is the queue and the last ended jobs for programs, with one line
// for each job or array.
func queueBrief(s *snapshot, notes map[string]string) string {
	var b strings.Builder
	line := func(key, text string) {
		if note := notes[key]; note != "" {
			text += "; note: " + note
		}
		b.WriteString(text + "\n")
	}
	inQueue := map[string]bool{}
	for _, g := range s.groups {
		inQueue[g.Key] = true
		var parts []string
		if g.Total > 1 {
			parts = append(parts, fmt.Sprintf("%d of %d done", g.Done, g.Total))
		}
		if g.Failed > 0 {
			parts = append(parts, fmt.Sprintf("%d failed", g.Failed))
		}
		if g.Run > 0 {
			longest := g.Tasks[0]
			for _, t := range g.Tasks {
				if leftSec(t.Left) < leftSec(longest.Left) {
					longest = t
				}
			}
			parts = append(parts, fmt.Sprintf("%d running, longest for %s with %s left", g.Run, longest.Elapsed, longest.Left))
			if g.Sampled > 0 {
				parts = append(parts, fmt.Sprintf("memory %s of %s, %.1f of %s busy", hbytes(g.Usage.RSS), g.Mem, g.Usage.Cores, plural(g.Cpus, "CPU")))
			}
		}
		if g.Pend > 0 {
			why := g.Reason
			if g.Dep != "" {
				why += " on " + g.Dep
			}
			if neverStarts(g.Reason) {
				why += ", will never start as it is"
			}
			parts = append(parts, fmt.Sprintf("%d waiting (%s)", g.Pend, why))
		}
		line(g.Key, fmt.Sprintf("%s %s on %s: %s", g.Key, g.Name, g.Part, strings.Join(parts, ", ")))
	}
	if len(s.groups) == 0 {
		b.WriteString("no jobs in the queue\n")
	}
	ended := endedJobs(s.acct, func(e acctEntry) bool { return e.State != "RUNNING" && e.State != "PENDING" })
	ended = slices.DeleteFunc(ended, func(j *endedJob) bool { return inQueue[j.key] })
	if len(ended) == 0 {
		return b.String()
	}
	b.WriteString("\nENDED IN THE LAST 24 H, newest first\n")
	states := map[string]map[string]int{}
	for _, e := range s.acct {
		key, _, _ := strings.Cut(e.ID, "_")
		if states[key] == nil {
			states[key] = map[string]int{}
		}
		states[key][strings.ToLower(e.State)]++
	}
	for i, j := range ended {
		if i == briefEnded {
			fmt.Fprintf(&b, "+ %d more\n", len(ended)-i)
			break
		}
		var parts []string
		for state, n := range states[j.key] {
			if j.count > 1 {
				state = strconv.Itoa(n) + " " + state
			}
			parts = append(parts, state)
		}
		slices.Sort(parts)
		text := fmt.Sprintf("%s %s: %s, took %s", j.key, j.last.Name, strings.Join(parts, ", "), j.took())
		if j.peak.RSS > 0 {
			text += fmt.Sprintf(", memory %s of %s", hbytes(j.peak.RSS), j.peak.reqMem())
		}
		line(j.key, text+", ended "+endTime(j.last.End))
	}
	return b.String()
}

func cmdQueueBrief() error {
	s := takeSnapshot(nil, "", false, true)
	if s.queueErr != nil {
		return s.queueErr
	}
	fmt.Print(queueBrief(s, loadNotes(nil)))
	return nil
}

// collapse joins blocks of up to four lines that follow themselves, such as
// a warning that a loop repeats.
func collapse(lines []string) []string {
	var out []string
	for i := 0; i < len(lines); {
		best, times := 1, 1
		for size := 1; size <= 4 && i+2*size <= len(lines); size++ {
			n := 1
			for i+(n+1)*size <= len(lines) && slices.Equal(lines[i:i+size], lines[i+n*size:i+(n+1)*size]) {
				n++
			}
			if n > 1 {
				best, times = size, n
				break
			}
		}
		out = append(out, lines[i:i+best]...)
		if times > 1 {
			what := "the line above"
			if best > 1 {
				what = fmt.Sprintf("the %d lines above", best)
			}
			out = append(out, fmt.Sprintf("  (%s %d times)", what, times))
		}
		i += best * times
	}
	return out
}

// logText is the end of a log for programs: without blank lines, old states of
// progress bars and repetitions. With grep, only the lines that match.
func logText(path string, count int, grep string) (string, error) {
	var lines []string
	if grep == "" {
		var err error
		if lines, err = tailLines(path, logTailBytes); err != nil {
			return "", err
		}
	} else {
		re, err := regexp.Compile(grep)
		if err != nil {
			return "", err
		}
		f, err := os.Open(path)
		if err != nil {
			return "", err
		}
		defer f.Close()
		for r := bufio.NewReader(f); ; {
			text, err := r.ReadString('\n')
			if text = plainLine(strings.TrimSuffix(text, "\n")); re.MatchString(text) && text != "" {
				lines = append(lines, text)
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				return "", err
			}
		}
	}
	lines = slices.DeleteFunc(lines, func(l string) bool { return strings.TrimSpace(l) == "" })
	lines = collapse(lines)
	left := len(lines) - count
	if left > 0 {
		lines = lines[left:]
	}
	if len(lines) == 0 {
		if grep != "" {
			return "no line matches\n", nil
		}
		return "the log is empty\n", nil
	}
	for i := range lines {
		lines[i] = trunc(lines[i], 400)
	}
	return strings.Join(lines, "\n") + "\n", nil
}

// cmdLogText handles slurm l --tail n [--grep text] <id or path>.
func cmdLogText(args []string) error {
	usage := errors.New("usage: slurm l --tail lines [--grep text] <id or path>")
	count, grep, target := 0, "", ""
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--tail" && i+1 < len(args):
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n <= 0 {
				return usage
			}
			count = n
		case args[i] == "--grep" && i+1 < len(args):
			i++
			grep = args[i]
		case target == "":
			target = args[i]
		default:
			return usage
		}
	}
	if target == "" || count == 0 {
		return usage
	}
	path := target
	if strings.Trim(target, "0123456789_") == "" {
		var err error
		if path, err = cmdLogPath(target); err != nil {
			return err
		}
	}
	text, err := logText(path, count, grep)
	if err != nil {
		return err
	}
	fmt.Print(path + "\n" + text)
	return nil
}
