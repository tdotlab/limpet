// tiny-docker: a container runtime built step by step from scratch.
// Step 1: run a program as a child process and report how it ended.
// Step 2: give that child its own hostname (a UTS namespace).
// Step 3: give it its own process list (PID + mount namespaces, fresh /proc).
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

const containerHostname = "container"

func main() {
	if len(os.Args) >= 3 {
		switch os.Args[1] {
		case "run":
			os.Exit(run(os.Args[2], os.Args[3:]))
		case "child":
			// Internal: tiny-docker re-runs itself with this word, inside the
			// new namespace. Never returns on success.
			child(os.Args[2], os.Args[3:])
		}
	}
	fmt.Fprintln(os.Stderr, "usage: tiny-docker run <program> [args...]")
	os.Exit(2)
}

// run is the manager. It starts a copy of tiny-docker itself ("child") in a
// new UTS namespace, waits for it, prints the status and returns it.
// Status follows the shell convention: the exit code, 128+N if killed by
// signal N, and 127 if the program could not be started at all.
func run(program string, args []string) int {
	cmd := exec.Command("/proc/self/exe", append([]string{"child", program}, args...)...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	// NEWUTS: its own hostname. NEWPID: its own process numbering, so the
	// child is PID 1 and sees no one else. NEWNS: its own mount table, so the
	// /proc remount below cannot touch the host's.
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWUTS | syscall.CLONE_NEWPID | syscall.CLONE_NEWNS,
	}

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
		// Most likely the namespace could not be created (not root).
		fmt.Fprintf(os.Stderr, "tiny-docker: cannot start container: %v\n", err)
		return 127
	}
	fmt.Fprintf(os.Stderr, "tiny-docker: exit status %d\n", status)
	return status
}

// child runs inside the new namespaces. It sets the hostname, mounts a fresh
// /proc, then replaces itself with the requested program.
func child(program string, args []string) {
	if err := syscall.Sethostname([]byte(containerHostname)); err != nil {
		fmt.Fprintf(os.Stderr, "tiny-docker: cannot set hostname: %v\n", err)
		os.Exit(127)
	}
	// Mount changes spread to the host by default ("shared" propagation).
	// Make every mount private first, or the /proc mount below would replace
	// the host's /proc too.
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		fmt.Fprintf(os.Stderr, "tiny-docker: cannot make mounts private: %v\n", err)
		os.Exit(127)
	}
	// /proc is a view the kernel builds for whichever PID namespace mounted
	// it. The inherited one still lists the host's processes, so mount a new
	// one. Tools like ps read /proc, not the kernel directly.
	if err := syscall.Mount("proc", "/proc", "proc", 0, ""); err != nil {
		fmt.Fprintf(os.Stderr, "tiny-docker: cannot mount /proc: %v\n", err)
		os.Exit(127)
	}
	path, err := exec.LookPath(program)
	if err == nil {
		err = syscall.Exec(path, append([]string{program}, args...), os.Environ())
	}
	fmt.Fprintf(os.Stderr, "tiny-docker: cannot start %q: %v\n", program, err)
	os.Exit(127)
}
