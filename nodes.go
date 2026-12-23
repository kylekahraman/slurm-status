package main

import (
	"fmt"
	"os/user"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func (m *tui) openNodes() tea.Cmd {
	m.screen, m.filter = screenNodes, ""
	m.sel[screenNodes], m.pos[screenNodes], m.top[screenNodes] = row{}, 0, 0
	return readCluster
}

func (m *tui) nodeRows() []row {
	if m.cluster == nil {
		if m.clusterErr != nil {
			return []row{{text: red(m.clusterErr.Error())}}
		}
		return []row{{text: dim("asking Slurm...")}}
	}
	var rows []row
	for _, r := range m.cluster.rows() {
		if _, name, _ := strings.Cut(r.id, " "); m.filter == "" || r.id != "" && strings.Contains(strings.ToLower(name), strings.ToLower(m.filter)) {
			rows = append(rows, r)
		}
	}
	if len(rows) == 0 {
		return []row{{text: "no node or partition matches " + m.filter}}
	}
	return rows
}

// openPlace shows a node or partition on the whole screen.
func (m *tui) openPlace(id string) tea.Cmd {
	kind, name, _ := strings.Cut(id, " ")
	if kind == "node" {
		return m.openText(name, "node", nodeOutput)
	}
	c := m.cluster
	width, _ := m.popRoom()
	return m.openText(name, "partition", func(name string) (string, error) {
		return strings.Join(c.partitionPanel(name, width)[1:], "\n"), nil
	})
}

func (c *cluster) partitionPanel(name string, width int) []string {
	out := []string{yellow(name)}
	for _, p := range c.parts {
		if p.name != name {
			continue
		}
		add := func(label, value string) {
			if value == "" {
				return
			}
			for i, l := range strings.Split(ansi.Wrap(value, max(10, width-14), ""), "\n") {
				if i > 0 {
					label = ""
				}
				out = append(out, dim(fmt.Sprintf("%-14s", label))+l)
			}
		}
		var cpus int64
		for _, n := range p.nodes {
			cpus += n.cpus
		}
		if !p.up {
			add("state", red("closed"))
		}
		add("CPUs in use", share(cpus-p.freeCPUs(), cpus, 20, cyan)+fmt.Sprintf("  %d of %d free", p.freeCPUs(), cpus))
		add("max time", longTime(p.maxSec))
		if p.memPerCPU > 0 {
			add("memory", "up to "+hbytes(p.memPerCPU)+" per CPU")
		}
		add("waiting", plural(p.waiting, "task"))
		add("priority", p.prio)
		limit := p.perPerson()
		if c.noLimits {
			limit = "unknown"
		} else if limit == "" {
			limit = "none"
		}
		add("per person", limit)
		add("per job", p.perJob())
		out = append(out, "", cyan("NODES"), dim(nodeHead))
		for _, n := range p.nodes {
			out = append(out, ansi.Truncate(c.nodeLine(n), width, "…"))
		}
	}
	return out
}

// nodeOutput describes one node and who runs what on it.
func nodeOutput(name string) (string, error) {
	var show, queue string
	var showErr, queueErr error
	var wg sync.WaitGroup
	wg.Go(func() { show, showErr = query(10*time.Second, "scontrol", "show", "node", "-o", name) })
	wg.Go(func() {
		queue, queueErr = query(10*time.Second, "squeue", "-h", "-t", "R", "-w", name, "-o", "%i|%u|%C|%m|%M|%L|%P|%j")
	})
	wg.Wait()
	if showErr != nil {
		return "", showErr
	}
	me := ""
	if u, err := user.Current(); err == nil {
		me = u.Username
	}
	text := nodeText(show, queue, me)
	if queueErr != nil {
		text += red(queueErr.Error()) + "\n"
	}
	return text, nil
}

func nodeText(show, queue, me string) string {
	v := map[string]string{}
	for _, word := range strings.Fields(show) {
		if key, val, ok := strings.Cut(word, "="); ok && v[key] == "" {
			v[key] = val
		}
	}
	num := func(key string) int64 { n, _ := strconv.ParseInt(v[key], 10, 64); return n }
	var b strings.Builder
	add := func(label, value string) {
		if value != "" && value != "(null)" && value != "N/A" {
			b.WriteString(dim(fmt.Sprintf("%-14s", label)) + value + "\n")
		}
	}
	state := strings.ToLower(v["State"])
	if !strings.HasPrefix(state, "idle") && !strings.HasPrefix(state, "mixed") && !strings.HasPrefix(state, "allocated") || strings.ContainsAny(state, "+*") {
		state = red(state)
	}
	add("state", state)
	if _, why, ok := strings.Cut(show, " Reason="); ok {
		add("reason", red(strings.TrimSpace(firstLine(why))))
	}
	add("CPUs reserved", share(num("CPUAlloc"), num("CPUTot"), 20, cyan)+fmt.Sprintf("  %d of %d", num("CPUAlloc"), num("CPUTot")))
	if load := v["CPULoad"]; load != "" {
		add("load", load+dim("  (threads that really run, or wait for the disk)"))
	}
	mem := num("RealMemory") * 1024
	used := num("AllocMem") * 1024
	add("mem reserved", share(used, mem, 20, cyan)+fmt.Sprintf("  %s of %s", shortMem(used), shortMem(mem)))
	if free := num("FreeMem"); free > 0 {
		add("mem unused", shortMem(free*1024)+dim("  (files that Linux keeps in memory count as used)"))
	}
	add("GPUs etc.", v["Gres"])
	add("features", v["ActiveFeatures"])
	add("processor", v["Arch"])
	add("running since", strings.Replace(v["BootTime"], "T", " ", 1))
	b.WriteString("\n" + cyan("JOBS ON THIS NODE") + "\n")
	b.WriteString(dim(fmt.Sprintf("%-14s %-14s %4s %7s %11s %11s  %s", "JOBID", "USER", "CPUS", "MEMORY", "ELAPSED", "LEFT", "NAME")) + "\n")
	jobs := 0
	for _, line := range strings.Split(queue, "\n") {
		f := strings.SplitN(line, "|", 8)
		if len(f) < 8 {
			continue
		}
		jobs++
		text := fmt.Sprintf("%-14s %-14s %4s %7s %11s %11s  %s", trunc(f[0], 14), trunc(f[1], 14), f[2], shortMem(memKib(reqmem(f[3]))), f[4], f[5], plainLine(f[7]))
		if f[1] == me {
			text = green(text)
		}
		b.WriteString(text + "\n")
	}
	if jobs == 0 {
		b.WriteString("none\n")
	} else {
		b.WriteString(dim("yours are green") + "\n")
	}
	if parts := v["Partitions"]; parts != "" {
		b.WriteString("\n" + cyan("PARTITIONS") + "\n" + ansi.Wrap(strings.ReplaceAll(parts, ",", ", "), 80, "") + "\n")
	}
	return b.String()
}
