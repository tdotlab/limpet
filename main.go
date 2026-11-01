// tiny-docker: a container runtime built step by step from scratch.
// Step 1: run a program as a child process and report how it ended.
// Step 2: give that child its own hostname (a UTS namespace).
// Step 3: give it its own process list (PID + mount namespaces, fresh /proc).
// Step 4: swap its root filesystem (pivot_root into ./rootfs).
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

const containerHostname = "container"

// containerPath is the PATH the container gets. The host's PATH points at
// folders that don't exist inside the new root.
const containerPath = "/usr/sbin:/usr/bin:/sbin:/bin"

// rootfsDir is the folder that becomes the container's /. Build it with
// ./make-rootfs.sh. TINY_DOCKER_ROOTFS overrides the default ./rootfs.
func rootfsDir() (string, error) {
	dir := os.Getenv("TINY_DOCKER_ROOTFS")
	if dir == "" {
		dir = "rootfs"
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(abs, "bin")); err != nil {
		return "", fmt.Errorf("no root filesystem at %s (run ./make-rootfs.sh): %w", abs, err)
	}
	return abs, nil
}

func main() {
	if len(os.Args) >= 3 {
		switch os.Args[1] {
		case "run":
			os.Exit(run(os.Args[2], os.Args[3:]))
		case "child":
			// Internal: tiny-docker re-runs itself with this word, inside the
			// new namespaces: child <rootfs> <program> [args...].
			// Never returns on success.
			if len(os.Args) >= 4 {
				child(os.Args[2], os.Args[3], os.Args[4:])
			}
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
	rootfs, err := rootfsDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "tiny-docker: %v\n", err)
		return 127
	}
	cmd := exec.Command("/proc/self/exe", append([]string{"child", rootfs, program}, args...)...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	// NEWUTS: its own hostname. NEWPID: its own process numbering, so the
	// child is PID 1 and sees no one else. NEWNS: its own mount table, so the
	// /proc remount below cannot touch the host's.
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWUTS | syscall.CLONE_NEWPID | syscall.CLONE_NEWNS,
	}

	err = cmd.Run()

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

// child runs inside the new namespaces. It sets the hostname, swaps the root
// filesystem, mounts a fresh /proc, then replaces itself with the program.
func child(rootfs, program string, args []string) {
	die := func(what string, err error) {
		fmt.Fprintf(os.Stderr, "tiny-docker: %s: %v\n", what, err)
		os.Exit(127)
	}

	if err := syscall.Sethostname([]byte(containerHostname)); err != nil {
		die("cannot set hostname", err)
	}

	// Mount changes spread to the host by default ("shared" propagation).
	// Make every mount private first, or the mounts below would show up on
	// the host too, and pivot_root refuses to work on a shared mount.
	if err := syscall.Mount("", "/", "", syscall.MS_REC|syscall.MS_PRIVATE, ""); err != nil {
		die("cannot make mounts private", err)
	}

	// pivot_root needs the new root to be a mount point, and a bind mount of
	// the folder onto itself makes it one.
	if err := syscall.Mount(rootfs, rootfs, "", syscall.MS_BIND|syscall.MS_REC, ""); err != nil {
		die("cannot bind-mount rootfs", err)
	}

	// pivot_root(new, old) makes `new` the root and parks the previous root
	// at `old`, which has to be inside `new`.
	oldRoot := filepath.Join(rootfs, ".old_root")
	if err := os.MkdirAll(oldRoot, 0o700); err != nil {
		die("cannot create .old_root", err)
	}
	if err := syscall.PivotRoot(rootfs, oldRoot); err != nil {
		die("cannot pivot_root", err)
	}
	// The working directory still points into the old root. Move it.
	if err := os.Chdir("/"); err != nil {
		die("cannot chdir to new root", err)
	}

	// /proc is a view the kernel builds for whichever PID namespace mounted
	// it, and ps reads it. Mount a fresh one now that / is the new root.
	if err := syscall.Mount("proc", "/proc", "proc", 0, ""); err != nil {
		die("cannot mount /proc", err)
	}

	// Cut the host's filesystem loose and delete the doorway. MNT_DETACH
	// unmounts it as soon as nothing is using it. After this, the host's
	// files are unreachable from inside.
	if err := syscall.Unmount("/.old_root", syscall.MNT_DETACH); err != nil {
		die("cannot unmount old root", err)
	}
	if err := os.Remove("/.old_root"); err != nil {
		die("cannot remove .old_root", err)
	}

	// Look the program up inside the new root, not on the host.
	os.Setenv("PATH", containerPath)
	path, err := exec.LookPath(program)
	if err == nil {
		err = syscall.Exec(path, append([]string{program}, args...), os.Environ())
	}
	fmt.Fprintf(os.Stderr, "tiny-docker: cannot start %q: %v\n", program, err)
	os.Exit(127)
}
