package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

func trunc(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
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
	return level(rss, memKib(req), fmt.Sprintf("%-*s", width, used+"/"+req))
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
	for _, line := range headerLines(s) {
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
