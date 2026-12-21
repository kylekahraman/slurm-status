package main

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
)

var waitPause = 15 * time.Second

// neverStarts tells whether a waiting job is stuck until somebody changes it.
func neverStarts(reason string) bool {
	return strings.Contains(reason, "PerJob") || slices.Contains([]string{"PartitionTimeLimit", "PartitionNodeLimit",
		"BadConstraints", "DependencyNeverSatisfied", "JobHeldUser", "JobHeldAdmin", "InvalidAccount", "InvalidQOS"}, reason)
}

// waitFor blocks until the jobs have ended, or until waiting makes no sense:
// they can never start, or the first tasks of an array all failed. It returns
// the report and whether everything went well.
func waitFor(ids []string, limit time.Duration) (string, bool, error) {
	if len(ids) == 0 {
		return "", false, errors.New("usage: slurm wait [-t seconds] <jobid>...")
	}
	for _, id := range ids {
		if strings.Trim(id, "0123456789_") != "" || !allDigits(id[:min(1, len(id))]) {
			return "", false, fmt.Errorf("%q is not a job ID", id)
		}
	}
	list := strings.Join(ids, ",")
	end := time.Now().Add(limit)
	errs, before := 0, -1
	for {
		out, err := query(20*time.Second, "squeue", "-h", "-j", list, "-o", "%i|%T|%r|%M")
		if err != nil && strings.Contains(err.Error(), "Invalid job id") {
			out, err = "", nil // Slurm has forgotten it, so it ended
		}
		if err != nil {
			if errs++; errs > 20 {
				return "", false, err
			}
		} else {
			errs = 0
			left := strings.Fields(strings.ReplaceAll(out, " ", "_"))
			if len(left) == 0 {
				break
			}
			var waiting []string
			stuck := 0
			for _, line := range left {
				f := strings.Split(line, "|")
				if len(f) < 4 {
					continue
				}
				text := f[0] + " " + strings.ToLower(f[1])
				if f[1] == "PENDING" {
					text += " (" + f[2] + ")"
					if neverStarts(f[2]) {
						stuck++
					}
				} else {
					text += " for " + f[3]
				}
				waiting = append(waiting, text)
			}
			if stuck == len(left) {
				return "will never start as it is: " + strings.Join(waiting, ", ") + "\n", false, nil
			}
			if before >= 0 && len(left) != before {
				if rows, err := acctOf(ids); err == nil {
					failed, done := 0, 0
					for _, e := range rows {
						if isFailState(e.State) {
							failed++
						} else if e.State == "COMPLETED" {
							done++
						}
					}
					if failed >= 3 && done == 0 {
						return fmt.Sprintf("stopped waiting: the first %d tasks all failed, others are still in the queue\n", failed) + causeText(findCauses(rows)), false, nil
					}
				}
			}
			before = len(left)
			if !time.Now().Before(end) {
				const most = 10
				if n := len(waiting); n > most {
					waiting = append(waiting[:most], fmt.Sprintf("+%d more", n-most))
				}
				return fmt.Sprintf("not finished after %s: %s\n", limit, strings.Join(waiting, ", ")), false, nil
			}
		}
		time.Sleep(max(0, min(waitPause, time.Until(end)+time.Second)))
	}

	// The accounting database learns of the end a little later.
	var rows []acctEntry
	for try := 0; ; try++ {
		var err error
		if rows, err = acctOf(ids); err != nil {
			return "", false, err
		}
		open := len(rows) == 0
		for _, e := range rows {
			open = open || e.State == "RUNNING" || e.State == "PENDING" || e.State == "COMPLETING"
		}
		if !open || try == 5 {
			break
		}
		time.Sleep(min(waitPause, 2*time.Second))
	}
	if len(rows) == 0 {
		return "", false, fmt.Errorf("Slurm knows no job %s", list)
	}
	var b strings.Builder
	good := true
	var keys []string
	jobs := map[string][]acctEntry{}
	for _, e := range rows {
		key, _, _ := strings.Cut(e.ID, "_")
		if jobs[key] == nil {
			keys = append(keys, key)
		}
		jobs[key] = append(jobs[key], e)
	}
	for _, key := range keys {
		count := map[string]int{}
		var states []string
		longest := int64(0)
		for _, e := range jobs[key] {
			if count[e.State] == 0 {
				states = append(states, e.State)
			}
			count[e.State]++
			longest = max(longest, elapsedSec(e.Elapsed))
			good = good && e.State == "COMPLETED"
		}
		for i, s := range states {
			states[i] = strings.ToLower(s)
			if len(jobs[key]) > 1 {
				states[i] = fmt.Sprintf("%d %s", count[s], states[i])
			}
		}
		fmt.Fprintf(&b, "%s %s: %s, longest %s\n", key, jobs[key][0].Name, strings.Join(states, ", "), fmtSec(longest))
	}
	b.WriteString(causeText(findCauses(rows)))
	if good && len(rows) == 1 {
		if path, err := cmdLogPath(rows[0].ID); err == nil {
			if lines, err := tailLines(path, 16<<10); err == nil {
				fmt.Fprintf(&b, "log %s, ends with:\n", path)
				for _, l := range lines[max(0, len(lines)-5):] {
					b.WriteString("  " + trunc(l, 200) + "\n")
				}
			}
		}
	}
	return b.String(), good, nil
}

func cmdWait(ids []string, limit time.Duration) error {
	text, good, err := waitFor(ids, limit)
	if err != nil {
		return err
	}
	fmt.Print(text)
	if !good {
		os.Exit(1)
	}
	return nil
}
