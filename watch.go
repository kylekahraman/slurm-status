package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/term"
)

func watchKeys() []string {
	_, running, queued, _, _, _, _, _, _ := loadDashboardGroups()
	_, _, failN, fails, _ := loadAcct()
	keys := append([]string{}, running...)
	keys = append(keys, queued...)
	show := envInt("FAIL_SHOW", 5)
	if show == 0 {
		show = 5
	}
	start := 0
	if failN > show {
		start = failN - show
	}
	for _, e := range fails[start:] {
		keys = append(keys, e.ID)
	}
	return keys
}

func clipANSI(s string, width int) string {
	if width <= 0 {
		return s
	}
	var b strings.Builder
	vis := 0
	truncated := false
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			start := i
			i++
			if i < len(s) && (s[i] == '[' || s[i] == ']') {
				kind := s[i]
				i++
				for i < len(s) {
					c := s[i]
					i++
					if kind == '[' && c >= '@' && c <= '~' {
						break
					}
					if kind == ']' && c == 0x07 {
						break
					}
				}
				b.WriteString(s[start:i])
				continue
			}
			b.WriteString(s[start:i])
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		_ = r
		if vis+1 > width {
			truncated = true
			break
		}
		b.WriteString(s[i : i+size])
		vis++
		i += size
	}
	if truncated && colorsOn {
		b.WriteString(ansiReset)
	}
	return b.String()
}

func readByteTimeout(ch <-chan byte, d time.Duration) (byte, bool) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case b := <-ch:
		return b, true
	case <-t.C:
		return 0, false
	}
}

func watchAction(key byte, id string) string {
	switch key {
	case 'l', 'L':
		f, err := cmdLogPath(id)
		if err != nil {
			return "no log found for " + id + "\n"
		}
		out, _ := exec.Command("tail", "-n", "30", "--", f).Output()
		return dim(filepathBase(f)) + "\n" + string(out)
	case 'i', 'I':
		out, err := ioOutput(id)
		if err != nil {
			return "slurm: " + err.Error() + "\n"
		}
		return out
	case 'y', 'Y':
		out, err := whyOutput(id)
		if err != nil {
			return "slurm: " + err.Error() + "\n"
		}
		return out
	}
	return ""
}

func cmdWatch(sec int) error {
	if sec <= 0 {
		return fmt.Errorf("usage: slurm w [seconds]")
	}
	initColors(true)
	fdIn := int(os.Stdin.Fd())
	fdOut := int(os.Stdout.Fd())
	if !term.IsTerminal(fdIn) || !term.IsTerminal(fdOut) {
		for {
			out, _ := renderDashboard("", false, true)
			fmt.Print("\x1b[H\x1b[2J" + out)
			time.Sleep(time.Duration(sec) * time.Second)
		}
	}
	oldState, err := term.MakeRaw(fdIn)
	if err != nil {
		return err
	}
	defer term.Restore(fdIn, oldState)
	fmt.Print("\x1b[?25l")
	defer fmt.Print("\x1b[?25h")

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		<-sig
		term.Restore(fdIn, oldState)
		fmt.Print("\x1b[?25h")
		os.Exit(143)
	}()

	ch := make(chan byte, 128)
	go func() {
		buf := make([]byte, 64)
		for {
			n, err := os.Stdin.Read(buf)
			if err != nil {
				return
			}
			for i := 0; i < n; i++ {
				ch <- buf[i]
			}
		}
	}()

	var jobs []string
	selIdx := 0
	selKey := ""
	cmdCache = map[string]cmdResult{}
	paused := false
	var prev []string
	fmt.Print("\x1b[H\x1b[2J")

	for {
		jobs = watchKeys()
		if len(jobs) == 0 {
			selIdx = 0
			selKey = ""
		} else {
			found := false
			if selKey != "" {
				for i, k := range jobs {
					if k == selKey {
						selIdx = i
						found = true
						break
					}
				}
			}
			if !found {
				if selIdx >= len(jobs) {
					selIdx = len(jobs) - 1
				}
				if selIdx < 0 {
					selIdx = 0
				}
				selKey = jobs[selIdx]
			}
		}

		width, height, err := term.GetSize(fdOut)
		if err != nil || width <= 0 || height <= 0 {
			width, height = 100, 24
		}
		out, _ := renderDashboard(selKey, paused, true)
		frame := strings.TrimSuffix(out, "\n")
		lines := strings.Split(frame, "\n")
		for i := range lines {
			lines[i] = clipANSI(lines[i], width-1)
		}
		if len(lines) >= height || len(prev) >= height {
			fmt.Print("\x1b[H\x1b[2J" + strings.Join(lines, "\r\n") + "\r\n")
			prev = nil
		} else {
			max := len(lines)
			if len(prev) > max {
				max = len(prev)
			}
			for i := 0; i < max; i++ {
				if i >= len(lines) {
					fmt.Printf("\x1b[%d;1H\x1b[2K", i+1)
				} else if i >= len(prev) || lines[i] != prev[i] {
					fmt.Printf("\x1b[%d;1H\x1b[2K%s", i+1, lines[i])
				}
			}
			prev = append(prev[:0], lines...)
		}

		wait := time.Duration(sec) * time.Second
		if paused {
			wait = 24 * time.Hour
		}
		key := ""
		for key == "" {
			timer := time.NewTimer(wait)
			select {
			case b := <-ch:
				timer.Stop()
				switch b {
				case 3, 'q', 'Q':
					key = "q"
				case 'r', 'R':
					key = "r"
				case 'p', 'P':
					key = "p"
				case 'j', 'J':
					key = "j"
				case 'k', 'K':
					key = "k"
				case 'l', 'L':
					key = "l"
				case 'i', 'I':
					key = "i"
				case 'y', 'Y':
					key = "y"
				case 0x1b:
					b2, ok := readByteTimeout(ch, 50*time.Millisecond)
					if !ok || b2 != '[' {
						continue
					}
					b3, ok := readByteTimeout(ch, 50*time.Millisecond)
					if !ok {
						continue
					}
					switch b3 {
					case 'A':
						key = "k"
					case 'B':
						key = "j"
					}
				}
			case <-timer.C:
				key = "r"
			}
		}

		switch key {
		case "q":
			return nil
		case "r":
			cmdCache = map[string]cmdResult{}
		case "p":
			paused = !paused
		case "j":
			if len(jobs) > 0 {
				selIdx = (selIdx + 1) % len(jobs)
				selKey = jobs[selIdx]
			}
		case "k":
			if len(jobs) > 0 {
				selIdx = (selIdx - 1 + len(jobs)) % len(jobs)
				selKey = jobs[selIdx]
			}
		case "l", "i", "y":
			if selKey == "" {
				continue
			}
			cmdCache = map[string]cmdResult{}
			out := watchAction(key[0], selKey)
			if !strings.HasSuffix(out, "\n") {
				out += "\n"
			}
			out += "\n" + dim(" press any key to return ") + "\n"
			// Raw mode does not turn a line feed into a new line.
			fmt.Print("\x1b[H\x1b[2J" + strings.ReplaceAll(out, "\n", "\r\n"))
			<-ch
			for {
				select {
				case <-ch:
				default:
					goto drained
				}
			}
		drained:
			fmt.Print("\x1b[H\x1b[2J")
			prev = nil
		}
	}
}
