package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// fakeClient puts a shell script named like a Slurm client first on PATH.
func fakeClient(t *testing.T, name, body string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

func TestSampleSstatNamesArrayTasks(t *testing.T) {
	fakeClient(t, "squeue", `printf '639|637_6\n637|637_29\n'`)
	fakeClient(t, "sstat", `printf '639.batch|02:22.000|2048K\n637.batch|02:25.000|1024K\n'`)
	got := sampleSstat([]string{"637"}, taskNames("--me"))
	if len(got) != 2 || got["637_6.batch"].mem != 2048 || got["637_29.batch"].cpu != 145 {
		t.Fatalf("got %v", got)
	}
}

func TestLoadDashboardReportsFailure(t *testing.T) {
	fakeClient(t, "squeue", "echo 'Unable to contact slurm controller' >&2; exit 1")
	if _, _, _, _, _, _, _, _, err := loadDashboardGroups(); err == nil {
		t.Fatal("a failed squeue must not look like an empty queue")
	}
}

func TestQueryTimeout(t *testing.T) {
	fakeClient(t, "squeue", "exec sleep 5")
	if _, err := query(50*time.Millisecond, "squeue"); err == nil {
		t.Fatal("expected a timeout error")
	}
}

func TestLogPathUsesRequestedTask(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"100_7.out", "100_9.out"} {
		os.WriteFile(filepath.Join(dir, n), nil, 0o644)
	}
	os.Chtimes(filepath.Join(dir, "100_7.out"), time.Unix(1, 0), time.Unix(1, 0))
	fakeClient(t, "scontrol", "echo 'ArrayJobId=100 StdErr=/dev/null StdOut="+dir+"/%A_%a.out'")
	for id, want := range map[string]string{"100_7": "100_7.out", "100": "100_9.out"} {
		if got, err := cmdLogPath(id); err != nil || filepath.Base(got) != want {
			t.Errorf("%s: got %q, %v", id, got, err)
		}
	}
}

func TestTruncKeepsWholeCharacters(t *testing.T) {
	if got := trunc("größen", 3); got != "grö" {
		t.Fatalf("got %q", got)
	}
}

func TestElapsedSec(t *testing.T) {
	for in, want := range map[string]int64{"02:22.000": 142, "1-02:03:04": 93784, "213503982334-14:25:51": 0} {
		if got := elapsedSec(in); got != want {
			t.Errorf("%s: got %d, want %d", in, got, want)
		}
	}
}
