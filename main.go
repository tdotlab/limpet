// tiny-docker: a container runtime built step by step from scratch.
// Step 1: run a program as a child process and report how it ended.
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

func main() {
	if len(os.Args) < 3 || os.Args[1] != "run" {
		fmt.Fprintln(os.Stderr, "usage: tiny-docker run <program> [args...]")
		os.Exit(2)
	}
	os.Exit(run(os.Args[2], os.Args[3:]))
}

// run starts the program, waits for it, prints the status and returns it.
// Status follows the shell convention: the exit code, 128+N if killed by
// signal N, and 127 if the program could not be started at all.
func run(program string, args []string) int {
	cmd := exec.Command(program, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	err := cmd.Run()

	var status int
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		status = 0
	case errors.As(err, &exitErr):
		ws := exitErr.Sys().(syscall.WaitStatus)
		if ws.Signaled() {
			status = 128 + int(ws.Signal())
			fmt.Fprintf(os.Stderr, "tiny-docker: killed by signal %d (%v)\n", int(ws.Signal()), ws.Signal())
		} else {
			status = ws.ExitStatus()
		}
	default:
		fmt.Fprintf(os.Stderr, "tiny-docker: cannot start %q: %v\n", program, err)
		return 127
	}
	fmt.Fprintf(os.Stderr, "tiny-docker: exit status %d\n", status)
	return status
}
