package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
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
		full := capStr + " full"
		if err == nil {
			switch {
			case pct >= 90:
				full = red(full)
			case pct >= 75:
				full = yellow(full)
			}
		}
		availK, _ := strconv.ParseInt(avail, 10, 64)
		free := hbytes(availK)
		if free == "" {
			free = "0K"
		}
		entry := label + " " + full + ", " + free + " free"
		// The number of files has a limit as well, but it is rarely the problem.
		inoLines := strings.Split(strings.TrimSpace(runCmd(2*time.Second, "df", "-P", "-i", p)), "\n")
		if len(inoLines) >= 2 {
			if f := strings.Fields(inoLines[1]); len(f) >= 5 {
				if n, err := strconv.Atoi(strings.TrimSuffix(f[4], "%")); err == nil && n >= 75 {
					entry += ", " + red(f[4]+" of its file count")
				}
			}
		}
		parts = append(parts, entry)
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " · ")
}

func trunc(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// count is a bold number with its word, grey when there is nothing to see.
func count(n int, word, colour string) string {
	if n == 0 {
		return dim("0 " + word)
	}
	return color("\x1b[1"+colour+"m", strconv.Itoa(n)+" "+word)
}

// headerLines puts the state of everything in one line if the screen is wide
// enough, else in as few as it takes.
func headerLines(s *snapshot, width int) []string {
	if width <= 0 {
		width = 100
	}
	first := color("\x1b[1;7m", " SLURM ") + "  "
	if s.queueErr != nil && (s.queueAt.IsZero() || s.groups == nil) {
		first += red("queue unknown")
	} else {
		first += count(s.runN, "running", ";32") + "  " + count(s.pendN, "queued", "")
	}
	past := dim("24 h: ") + count(s.doneN, "done", "") + "  " + count(len(s.fails), "failed", ";31")
	if s.cancelN > 0 {
		past += "  " + count(s.cancelN, "cancelled", ";33")
	}
	left := []string{first, past}
	if s.runN > 0 {
		left = append(left, dim("reserved ")+fmt.Sprintf("%s, %s memory", plural(s.cpus, "CPU"), shortMem(s.runMem)))
	}
	var right []string
	if f := strings.Split(strings.TrimSpace(s.cpuState), "/"); len(f) == 4 { // used, idle, other, total
		right = append(right, dim("cluster ")+f[1]+" of "+f[3]+" CPUs free")
	}
	if s.fs != "" {
		right = append(right, dim("disk ")+s.fs)
	}
	right = append(right, time.Now().Format("15:04"))

	gap := dim("  │  ")
	a, b := strings.Join(left, gap), strings.Join(right, gap)
	lines := []string{a + strings.Repeat(" ", max(0, width-ansi.StringWidth(a)-ansi.StringWidth(b))) + b}
	if ansi.StringWidth(a)+ansi.StringWidth(b)+4 > width {
		lines = nil
		line := ""
		for _, part := range append(left, right...) {
			if line != "" && ansi.StringWidth(line)+5+ansi.StringWidth(part) > width {
				lines, line = append(lines, line), ""
			}
			if line != "" {
				line += gap
			}
			line += part
		}
		lines = append(lines, line)
	}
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
	return lines
}

// memField colours used/requested memory by how close the job is to its limit.
func memField(rss int64, req string, width int) string {
	return level(rss, memKib(req), fmt.Sprintf("%-*s", width, shortMem(rss)+"/"+shortMem(memKib(req))))
}

// memShare is the used part of the request, or blank without a measurement.
func memShare(rss int64, req string) string {
	if rss == 0 {
		return "    "
	}
	return level(rss, memKib(req), usedShare(rss, memKib(req)))
}

func cpuField(u usage, sampled bool, cpus int) string {
	if u.Ending {
		return dim(fmt.Sprintf("%-7s", "ending"))
	}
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
	s := takeSnapshot(nil, "", false, false)
	var b strings.Builder
	for _, line := range headerLines(s, screenWidth()) {
		b.WriteString(line + "\n")
	}
	b.WriteByte('\n')
	for _, r := range jobRows(s, listOpts{limit: max(1, envInt("FAIL_SHOW", 5))}) {
		if r.text != "" {
			b.WriteString("  " + r.text)
		}
		b.WriteByte('\n')
	}
	b.WriteString("\n" + dim(" slurm w  live view   slurm l  follow log   slurm f  why jobs failed ") + "\n")
	fmt.Print(b.String())
	if errors.Join(s.queueErr, s.acctErr) != nil {
		os.Exit(1)
	}
}
