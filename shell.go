package main

import (
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/term"
)

// cleanEnv is the environment for a new job, without what this program set
// for its own Slurm calls.
func cleanEnv() []string {
	return slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "SLURM_BITSTR_LEN=") })
}

// shellArgs builds the srun call: a new session with the given options, or a
// shell next to a running job.
func shellArgs(args []string) []string {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/bash"
	}
	call := []string{"srun", "--pty"}
	if len(args) > 0 && args[0] != "" && strings.Trim(args[0], "0123456789_") == "" {
		call = append(call, "--jobid="+rawID(args[0]), "--overlap")
		args = args[1:]
	} else {
		call = append(call, "--job-name=shell")
	}
	return append(append(call, args...), shell, "-l")
}

func cmdShell(args []string) error {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return errors.New("slurm shell needs a terminal")
	}
	srun, err := exec.LookPath("srun")
	if err != nil {
		return err
	}
	return syscall.Exec(srun, shellArgs(args), cleanEnv())
}
