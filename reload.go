package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
)

const viewVar = "SLURM_STATUS_VIEW"

// program watches the file of the running binary, so that the live view can
// go on with a new version.
type program struct {
	path  string
	start time.Time // when this version was written
	seen  time.Time // a newer one, seen once
}

func thisProgram() program {
	path, err := os.Executable()
	if err != nil {
		return program{}
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	return program{path: path, start: modTime(path)}
}

func modTime(path string) time.Time {
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}

// renewed tells whether a new version is complete: its time was the same at
// two looks, and it runs.
func (p *program) renewed() bool {
	now := modTime(p.path)
	if p.start.IsZero() || now.IsZero() || now.Equal(p.start) {
		return false
	}
	if !now.Equal(p.seen) {
		p.seen = now
		return false
	}
	if exec.Command(p.path, "help").Run() != nil {
		p.start = now // broken, wait for the next one
		return false
	}
	return true
}

// view is what the job list keeps over a restart.
type view struct {
	Key, ID, Filter string
	Folded, All     map[string]bool
	MouseOff        bool
}

// maybeReload ends the program for a restart, but only from the job list,
// where nothing is lost.
func (m *tui) maybeReload() tea.Cmd {
	if m.screen != screenJobs || m.typing || m.ask != nil || m.confirm != "" || !m.program.renewed() {
		return nil
	}
	m.restart = true
	return tea.Quit
}

func (m *tui) restartNow() error {
	sel := m.sel[screenJobs]
	data, err := json.Marshal(view{sel.key, sel.id, m.filter, m.folded, m.all, m.mouseOff})
	if err != nil {
		return err
	}
	return syscall.Exec(m.program.path, os.Args, append(os.Environ(), viewVar+"="+string(data)))
}

// restore takes over the view of the version before.
func (m *tui) restore() {
	data := os.Getenv(viewVar)
	os.Unsetenv(viewVar) // jobs must not inherit it
	var v view
	if data == "" || json.Unmarshal([]byte(data), &v) != nil {
		return
	}
	m.sel[screenJobs] = row{key: v.Key, id: v.ID}
	m.filter, m.mouseOff = v.Filter, v.MouseOff
	if v.Folded != nil {
		m.folded = v.Folded
	}
	if v.All != nil {
		m.all = v.All
	}
	m.notice = green("updated to the new version")
}
