package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

func fsPaths() []string {
	raw := os.Getenv("FS_PATHS")
	if raw == "" {
		raw = configValue("FS_PATHS")
	}
	var paths []string
	if raw != "" {
		for _, p := range strings.Split(raw, ":") {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if strings.HasPrefix(p, "~") {
				p = filepath.Join(os.Getenv("HOME"), strings.TrimPrefix(p, "~"))
			}
			if _, err := os.Stat(p); err == nil {
				paths = append(paths, p)
			}
		}
		return paths
	}
	if home := os.Getenv("HOME"); home != "" {
		if info, err := os.Stat(home); err == nil && info.IsDir() {
			paths = append(paths, home)
		}
	}
	return paths
}

func fsLine() string {
	var parts []string
	seen := map[string]bool{}
	for _, p := range fsPaths() {
		out := runCmd(2*time.Second, "df", "-P", "-k", p)
		lines := strings.Split(strings.TrimSpace(out), "\n")
		if len(lines) < 2 {
			continue
		}
		f := strings.Fields(lines[1])
		if len(f) < 6 {
			continue
		}
		fs := f[0]
		avail := f[3]
		capStr := f[4]
		mnt := f[5]
		if seen[mnt] {
			continue
		}
		seen[mnt] = true
		label := fs
		if strings.HasPrefix(fs, "/dev/") || len(fs) > 14 {
			label = mnt
		}
		pct, err := strconv.Atoi(strings.TrimSuffix(capStr, "%"))
		capColored := capStr
		if err == nil {
			switch {
			case pct >= 90:
				capColored = red(capStr)
			case pct >= 75:
				capColored = yellow(capStr)
			default:
				capColored = green(capStr)
			}
		}
		availK, _ := strconv.ParseInt(avail, 10, 64)
		free := hbytes(availK)
		if free == "" {
			free = "0K"
		}
		entry := label + " " + capColored + " (" + free + " free"
		inoOut := runCmd(2*time.Second, "df", "-P", "-i", p)
		inoLines := strings.Split(strings.TrimSpace(inoOut), "\n")
		if len(inoLines) >= 2 {
			inf := strings.Fields(inoLines[1])
			if len(inf) >= 5 && inf[4] != "-" {
				entry += ", ino " + inf[4]
			}
		}
		entry += ")"
		parts = append(parts, entry)
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " · ")
}

func progressBar(done, total int) string {
	const width = 8
	fill := 0
	if total > 0 {
		fill = done * width / total
	}
	var b strings.Builder
	b.WriteByte('[')
	for i := 0; i < width; i++ {
		if i < fill {
			b.WriteByte('#')
		} else {
			b.WriteByte('.')
		}
	}
	b.WriteByte(']')
	return fmt.Sprintf("%s %d/%d", b.String(), done, total)
}

func trunc(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// row is one dashboard line. Rows with an id can be selected in the TUI.
type row struct {
	text, id string
	array    bool
}

func headerLines(s *snapshot) []string {
	line := dim("SLURM") + "  " + time.Now().Format("15:04")
	if s.queueErr != nil && s.queueAt.IsZero() || s.queueErr != nil && s.groups == nil {
		line += "  ·  " + red("queue unknown")
	} else {
		line += fmt.Sprintf("  ·  %d running  %d queued", s.runN, s.pendN)
	}
	var past []string
	if s.doneN > 0 {
		past = append(past, fmt.Sprintf("%d done", s.doneN))
	}
	if n := len(s.fails); n > 0 {
		past = append(past, red(fmt.Sprintf("%d failed", n)))
	}
	if s.cancelN > 0 {
		past = append(past, yellow(fmt.Sprintf("%d cancelled", s.cancelN)))
	}
	if len(past) > 0 {
		line += "  ·  24 h: " + strings.Join(past, ", ")
	}
	lines := []string{line}
	if err := s.queueErr; err != nil {
		msg := err.Error()
		if s.groups != nil {
			msg += " (queue as of " + s.queueAt.Format("15:04:05") + ")"
		}
		lines = append(lines, red(msg))
	}
	if s.acctErr != nil {
		lines = append(lines, red(s.acctErr.Error()))
	}
	if s.fs != "" {
		fs := dim("FS") + "  " + s.fs
		if s.io != "" {
			fs += " · " + s.io
		}
		lines = append(lines, fs)
	}
	if s.runN > 0 {
		lines = append(lines, fmt.Sprintf("%s  %d tasks · %d cpus · %s RAM reserved", dim("REQ"), s.runN, s.cpus, hbytes(s.runMem)))
	}
	return lines
}

// memField colours used/requested memory by how close the job is to its limit.
func memField(rss int64, req string, width int) string {
	used := hbytes(rss)
	if used == "" {
		used = "?"
	}
	field := fmt.Sprintf("%-*s", width, used+"/"+req)
	if limit := memKib(req); limit > 0 {
		switch pct := rss * 100 / limit; {
		case pct >= 90:
			return red(field)
		case pct >= 75:
			return yellow(field)
		}
	}
	return field
}

func cpuField(u usage, sampled bool, cpus int) string {
	if !sampled {
		return fmt.Sprintf("%-7s", "")
	}
	field := fmt.Sprintf("%-7s", fmt.Sprintf("%.1f/%d", u.Cores, max(1, cpus)))
	switch {
	case u.Cores < 0.05:
		return red(field)
	case u.Cores < 0.4:
		return yellow(field)
	}
	return green(field)
}

// leftSec makes unlimited jobs sort last.
func leftSec(left string) int64 {
	if left == "" || left[0] < '0' || left[0] > '9' {
		return 1 << 62
	}
	return elapsedSec(left)
}

func failRow(e acctEntry) row {
	return row{id: e.ID, text: fmt.Sprintf("%-11s %-18s %s %-10s %-9s %s",
		e.ID, trunc(e.Name, 18), red(fmt.Sprintf("%-10s", trunc(e.State, 10))), e.Elapsed, "exit "+e.ExitCode, endTime(e.End))}
}

// bodyRows builds the job tables. failLimit 0 lists every failure.
func bodyRows(s *snapshot, failLimit int) []row {
	var rows []row
	section := func(title, head string) {
		if len(rows) > 0 {
			rows = append(rows, row{})
		}
		rows = append(rows, row{text: dim(title)})
		if head != "" {
			rows = append(rows, row{text: dim(head)})
		}
	}
	first := true
	for _, g := range s.groups {
		if g.Run == 0 {
			continue
		}
		if first {
			section("RUNNING", fmt.Sprintf("%-8s %-18s %-10s %10s %10s  %-11s %-7s %s", "JOBID", "NAME", "PARTITION", "ELAPSED", "LEFT", "MEM", "CPU", "DETAIL"))
			first = false
		}
		t := g.Tasks[0]
		for _, other := range g.Tasks[1:] {
			if leftSec(other.Left) < leftSec(t.Left) {
				t = other
			}
		}
		detail := t.Node
		if g.Total > 1 {
			detail = green(progressBar(g.Done, g.Total)) + fmt.Sprintf(" · %d run", g.Run)
			if g.Pend > 0 {
				detail += fmt.Sprintf(" · %d wait", g.Pend)
			}
			if g.Failed > 0 {
				detail += " · " + red(fmt.Sprintf("%d failed", g.Failed))
			}
		}
		rows = append(rows, row{id: g.Key, array: g.isArray(), text: fmt.Sprintf("%-8s %-18s %-10s %10s %10s  %s %s %s",
			g.Key, trunc(g.Name, 18), trunc(g.Part, 10), t.Elapsed, t.Left, memField(g.Usage.RSS, g.Mem, 11), cpuField(g.Usage, g.Sampled > 0, g.Cpus), detail)})
	}
	first = true
	for _, g := range s.groups {
		if g.Run > 0 {
			continue
		}
		if first {
			section("QUEUED", fmt.Sprintf("%-8s %-18s %-10s %8s  %s", "JOBID", "NAME", "PARTITION", "MEM", "WAITING"))
			first = false
		}
		label := g.Name
		if g.Range != "" {
			label += "[" + g.Range + "]"
		}
		reason := g.Reason
		if g.Dep != "" {
			reason = "after " + strings.TrimSuffix(g.Dep, "_*")
			if strings.HasSuffix(g.Dep, "_*") {
				reason += " (all tasks)"
			}
		}
		rows = append(rows, row{id: g.Key, array: g.isArray(), text: fmt.Sprintf("%-8s %-18s %-10s %8s  %s",
			g.Key, trunc(label, 18), trunc(g.Part, 10), g.Mem, reason)})
	}
	if n := len(s.fails); n > 0 {
		section(fmt.Sprintf("FAILED, LAST 24 H (%d)", n), "")
		for i, e := range s.fails {
			if failLimit > 0 && i == failLimit {
				rows = append(rows, row{text: dim(fmt.Sprintf("... %d more: slurm f", n-i))})
				break
			}
			rows = append(rows, failRow(e))
		}
	}
	if done := doneRows(s); failLimit == 0 && len(done) > 0 {
		section(fmt.Sprintf("DONE, LAST 24 H (%d)", s.doneN), "")
		rows = append(rows, done...)
	}
	return rows
}

// doneRows lists the successful jobs, newest first, with one row per array.
// Arrays that are still in the queue already show their progress there.
func doneRows(s *snapshot) []row {
	type group struct {
		last  acctEntry
		count int
		array bool
	}
	groups := map[string]*group{}
	for _, e := range s.acct {
		if e.State != "COMPLETED" {
			continue
		}
		key, _, array := strings.Cut(e.ID, "_")
		g := groups[key]
		if g == nil {
			g = &group{last: e, array: array}
			groups[key] = g
		}
		g.count++
		if e.End > g.last.End {
			g.last = e
		}
	}
	for _, g := range s.groups {
		delete(groups, g.Key)
	}
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := groups[keys[i]].last.End, groups[keys[j]].last.End
		return a > b || a == b && keys[i] > keys[j]
	})
	var rows []row
	for _, key := range keys {
		g := groups[key]
		tasks := ""
		if g.array {
			tasks = fmt.Sprintf("%d tasks", g.count)
		}
		rows = append(rows, row{id: key, array: g.array, text: fmt.Sprintf("%-11s %-18s %s %-10s %-9s %s",
			key, trunc(g.last.Name, 18), green(fmt.Sprintf("%-10s", "COMPLETED")), g.last.Elapsed, tasks, endTime(g.last.End))})
	}
	return rows
}

func (g *jobGroup) isArray() bool {
	return g.Range != "" || g.Total > 1 || len(g.Tasks) > 0 && strings.Contains(g.Tasks[0].ID, "_")
}

// endTime shortens a Slurm timestamp to 15:04, or to Mon 15:04 on another day.
func endTime(end string) string {
	t, err := time.ParseInLocation("2006-01-02T15:04:05", end, time.Local)
	if err != nil {
		return "-"
	}
	if t.Format(time.DateOnly) == time.Now().Format(time.DateOnly) {
		return t.Format("15:04")
	}
	return t.Format("Mon 15:04")
}

func cmdDashboard() {
	s := takeSnapshot(nil, "", false)
	var b strings.Builder
	for _, line := range headerLines(s) {
		b.WriteString(line + "\n")
	}
	b.WriteByte('\n')
	for _, r := range bodyRows(s, max(1, envInt("FAIL_SHOW", 5))) {
		if r.text != "" {
			b.WriteString("  " + r.text)
		}
		b.WriteByte('\n')
	}
	b.WriteString("\n" + dim(" slurm w  live view   slurm l  follow log   slurm f  failures ") + "\n")
	fmt.Print(b.String())
	if errors.Join(s.queueErr, s.acctErr) != nil {
		os.Exit(1)
	}
}
