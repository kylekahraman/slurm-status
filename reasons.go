package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const noLog = ", no log found"

// logIndex reads each log directory once, however many jobs are looked up.
type logIndex map[string][]string

func (x logIndex) find(dirs, ids []string) string {
	for _, id := range ids {
		if id == "" {
			continue
		}
		for _, dir := range dirs {
			names, ok := x[dir]
			if !ok {
				entries, _ := os.ReadDir(dir)
				for _, e := range entries {
					names = append(names, e.Name())
				}
				x[dir] = names
			}
			for _, ext := range []string{".out", ".log", ".err"} {
				var matches []string
				for _, name := range names {
					if strings.HasSuffix(name, ext) && hasID(name, id) {
						matches = append(matches, filepath.Join(dir, name))
					}
				}
				if f := newestOf(matches); f != "" {
					return f
				}
			}
		}
	}
	return ""
}

// hasID reports whether a file is named after a job. The ID must not be part
// of a longer number: 100_1 must not match 100_12.
func hasID(name, id string) bool {
	digit := func(i int) bool { return i >= 0 && i < len(name) && name[i] >= '0' && name[i] <= '9' }
	i := strings.LastIndex(name, id)
	return i >= 0 && !digit(i-1) && !digit(i+len(id))
}

var (
	exceptionRe = regexp.MustCompile(`^([A-Za-z_][\w.]*\.)?\w*(Error|Exception|Interrupt|SystemExit)\b(:|$)`)
	troubleRe   = regexp.MustCompile(`(?i)\berror\b|no such file|no module named|not found|killed|fatal|denied|segmentation fault|out of memory|no space left`)
	programRe   = regexp.MustCompile(`^/\S*/([^/\s:]+): `)
)

// errorLine picks the line of a log that best explains a failure: the last
// exception, else the last line that sounds like trouble, else the last line.
func errorLine(lines []string) string {
	if i := errorIndex(lines); i >= 0 {
		return cleanError(lines[i])
	}
	return ""
}

func cleanError(line string) string {
	return programRe.ReplaceAllString(strings.TrimSpace(line), "$1: ")
}

// errorIndex is the line number for errorLine, or -1 for an empty log.
func errorIndex(lines []string) int {
	trouble, last := -1, -1
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if exceptionRe.MatchString(line) {
			return i
		}
		if last < 0 {
			last = i
		}
		if trouble < 0 && troubleRe.MatchString(line) {
			trouble = i
		}
	}
	if trouble < 0 {
		return last
	}
	return trouble
}

// logFinder returns a function that finds the log of an ended or running task.
// history gives the project directories to search, so this needs no Slurm call
// unless a log is in an unusual place.
func logFinder(history []acctEntry) func(acctEntry) string {
	var projects []string
	seen := map[string]bool{}
	for _, e := range history {
		if !seen[e.WorkDir] {
			seen[e.WorkDir] = true
			projects = append(projects, projectLogDirs(e.WorkDir)...)
		}
	}
	base := cmdLogDirs()
	index := logIndex{}
	return func(e acctEntry) string {
		dirs := append(append(append([]string{}, base...), projectLogDirs(e.WorkDir)...), projects...)
		path := index.find(dirs, []string{e.ID, e.Raw})
		if path == "" {
			path, _ = cmdLogPath(e.ID)
		}
		return path
	}
}

// loadReasons reads the error from the log of each failed job.
func loadReasons(failed, history []acctEntry) map[string]string {
	find := logFinder(history)
	res := map[string]string{}
	for _, e := range failed {
		path := find(e)
		if path == "" {
			res[e.ID] = "exit " + e.ExitCode + noLog
			continue
		}
		res[e.ID] = "exit " + e.ExitCode + ", empty log"
		if lines, err := tailLines(path, logTailBytes); err == nil {
			if line := errorLine(lines); line != "" {
				res[e.ID] = line
			}
		}
	}
	return res
}

// needsLog tells whether the state alone does not explain the failure.
func needsLog(e acctEntry) bool { return e.State == "FAILED" }

func reason(e acctEntry, known map[string]string) string {
	switch e.State {
	case "OUT_OF_MEMORY":
		return "ran out of memory, asked for " + e.reqMem()
	case "TIMEOUT":
		return "hit the time limit of " + e.Limit
	case "NODE_FAIL", "BOOT_FAIL":
		return "the node failed, not the job"
	}
	if r := known[e.ID]; r != "" {
		return r
	}
	return "exit " + e.ExitCode
}
