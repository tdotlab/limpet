// limpet: a container runtime built step by step from scratch.
// Step 1: run a program as a child process and report how it ended.
// Step 2: give that child its own hostname (a UTS namespace).
// Step 3: give it its own process list (PID + mount namespaces, fresh /proc).
// Step 4: swap its root filesystem (pivot_root into ./rootfs).
// Step 5: cap its memory and process count (cgroups).
// Step 6: give it its own network stack and a virtual cable to the host.
// Step 7: let it reach beyond the host (forwarding, NAT, DNS settings).
// Step 8: images made of layers (overlayfs), and `build` to make a new layer.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const containerHostname = "container"

// containerPath is the PATH the container gets. The host's PATH points at
// folders that don't exist inside the new root.
const containerPath = "/usr/sbin:/usr/bin:/sbin:/bin"

// rootfsDir is the folder that becomes the container's /. Build it with
// ./make-rootfs.sh. LIMPET_ROOTFS overrides the default ./rootfs.
func rootfsDir() (string, error) {
	dir := os.Getenv("LIMPET_ROOTFS")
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

const usage = `usage:
  limpet run [--image=NAME] [--memory=64m] [--pids=20] [--net=none|link|nat] <program> [args...]
  limpet import <name> <folder>      make a one-layer image from a folder
  limpet build --from=NAME --tag=NAME [run options] <program> [args...]
  limpet images                      list images and their layers`

func main() {
	args := os.Args[1:]
	if len(args) > 0 {
		switch args[0] {
		case "run":
			o, rest, err := parseFlags(args[1:])
			if err == nil && (o.from != "" || o.tag != "") {
				err = errors.New("--from and --tag belong to build")
			}
			if err != nil || len(rest) == 0 {
				if err != nil {
					fmt.Fprintf(os.Stderr, "limpet: %v\n", err)
				}
				break
			}
			os.Exit(run(o, rest[0], rest[1:]))
		case "build":
			os.Exit(buildCmd(args[1:]))
		case "import":
			if len(args) != 3 {
				break
			}
			if err := importImage(args[1], args[2]); err != nil {
				fmt.Fprintf(os.Stderr, "limpet: %v\n", err)
				os.Exit(1)
			}
			os.Exit(0)
		case "images":
			if len(args) != 1 {
				break
			}
			if err := listImages(os.Stdout); err != nil {
				fmt.Fprintf(os.Stderr, "limpet: %v\n", err)
				os.Exit(1)
			}
			os.Exit(0)
		case "child":
			// Internal: limpet re-runs itself with this word, inside the
			// new namespaces: child <program> [args...], with its settings
			// arriving as JSON on file descriptor 3. Never returns on success.
			if len(args) >= 2 {
				child(args[1], args[2:])
			}
		}
	}
	fmt.Fprintln(os.Stderr, usage)
	os.Exit(2)
}

// buildCmd runs a program in a container on the --from image, and if it
// succeeds, keeps everything it wrote as a new layer on top, tagged --tag.
// This is what a RUN line in a Dockerfile does.
func buildCmd(args []string) int {
	o, rest, err := parseFlags(args)
	if err == nil && o.image != "" {
		err = errors.New("build takes --from, not --image")
	}
	if err == nil {
		err = checkImageName(o.tag)
	}
	if err != nil || o.from == "" || len(rest) == 0 {
		if err != nil {
			fmt.Fprintf(os.Stderr, "limpet: %v\n", err)
		}
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	store, err := storeDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "limpet: %v\n", err)
		return 127
	}
	base, err := loadImage(store, o.from)
	if err != nil {
		fmt.Fprintf(os.Stderr, "limpet: %v\n", err)
		return 127
	}
	o.image = o.from
	o.afterRun = func(upper string, plan netPlan) error { return commitLayer(store, base, o.tag, upper, plan) }
	status := run(o, rest[0], rest[1:])
	if status != 0 {
		fmt.Fprintf(os.Stderr, "limpet: build failed (status %d), nothing was saved\n", status)
	}
	return status
}

// options are everything the command line can ask for.
type options struct {
	limits
	net       string
	image     string                                 // run: the image to start from (empty: plain ./rootfs)
	from, tag string                                 // build: the image to start from, and the name for the result
	afterRun  func(upper string, plan netPlan) error // build: called after a successful run
}

// parseFlags reads the options that come before the program name and returns
// what is left.
func parseFlags(args []string) (options, []string, error) {
	o := options{net: netNone}
	for len(args) > 0 && strings.HasPrefix(args[0], "--") {
		name, value, _ := strings.Cut(strings.TrimPrefix(args[0], "--"), "=")
		switch name {
		case "memory":
			n, err := parseSize(value)
			if err != nil {
				return o, nil, err
			}
			o.memoryBytes = n
		case "pids":
			n, err := strconv.Atoi(value)
			if err != nil || n <= 0 {
				return o, nil, fmt.Errorf("bad --pids %q (use a positive number)", value)
			}
			o.pids = n
		case "image", "from", "tag":
			// Not an empty one: run --image="$UNSET" would otherwise run on the
			// plain ./rootfs, and write to it.
			if value == "" {
				return o, nil, fmt.Errorf("--%s needs a name", name)
			}
			switch name {
			case "image":
				o.image = value
			case "from":
				o.from = value
			case "tag":
				o.tag = value
			}
		case "net":
			if value != netNone && value != netLink && value != netNAT {
				return o, nil, fmt.Errorf("bad --net %q (use none, link or nat)", value)
			}
			o.net = value
		default:
			return o, nil, fmt.Errorf("unknown option --%s", name)
		}
		args = args[1:]
	}
	return o, args, nil
}

// childConfig is what the manager tells the child once the host side is
// ready. It travels over a pipe, which also makes the child wait.
type childConfig struct {
	Rootfs  string
	Cgroup  string
	Net     netPlan
	Overlay *overlayPlan // set when running an image; Rootfs is then its merged folder
}

// run is the manager. It starts a copy of limpet itself ("child") in a
// new UTS namespace, waits for it, prints the status and returns it.
// Status follows the shell convention: the exit code, 128+N if killed by
// signal N, and 127 if the program could not be started at all.
func run(o options, program string, args []string) int {
	fail := func(err error) int {
		fmt.Fprintf(os.Stderr, "limpet: %v\n", err)
		return 127
	}
	var rootfs string
	var overlay *overlayPlan
	var err error
	if o.image != "" {
		// An image: stack its layers under a fresh writable folder.
		store, err := storeDir()
		if err != nil {
			return fail(err)
		}
		img, err := loadImage(store, o.image)
		if err != nil {
			return fail(err)
		}
		plan, cleanup, err := prepareOverlay(store, img, os.Getpid())
		if err != nil {
			return fail(err)
		}
		defer cleanup()
		overlay, rootfs = &plan, plan.Merged
	} else if rootfs, err = rootfsDir(); err != nil {
		return fail(err)
	}
	// One cgroup per container, named after this manager's process ID.
	cg := "limpet-" + strconv.Itoa(os.Getpid())
	defer removeCgroups(cg)
	if err := createCgroups(cg, o.limits); err != nil {
		return fail(err)
	}

	// The child starts first and waits on this pipe, because the network
	// cable can only be built once the child (and its namespace) exists.
	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		return fail(err)
	}
	defer pipeW.Close()
	cmd := exec.Command("/proc/self/exe", append([]string{"child", program}, args...)...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.ExtraFiles = []*os.File{pipeR} // becomes file descriptor 3 in the child
	// NEWUTS: its own hostname. NEWPID: its own process numbering, so the
	// child is PID 1 and sees no one else. NEWNS: its own mount table, so the
	// /proc remount below cannot touch the host's. NEWNET: its own network
	// interfaces, addresses, routes and ports.
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWUTS | syscall.CLONE_NEWPID | syscall.CLONE_NEWNS | syscall.CLONE_NEWNET,
	}
	// The manager must outlive the container, because it owns the cleanup
	// (cgroup, veth, firewall rule). Ctrl-C, `kill` and a closed output pipe
	// (`... | head`) would otherwise kill it and leave all of that behind.
	// So: those signals stop the container instead, and the normal cleanup
	// runs when it exits. A closed pipe is simply ignored. SIGKILL cannot be
	// caught, so `kill -9` on the manager still leaks.
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGPIPE)
	defer signal.Stop(sigs)
	if err := cmd.Start(); err != nil {
		pipeR.Close()
		return fail(fmt.Errorf("cannot start container: %w", err))
	}
	pipeR.Close() // the child has its own copy
	go func() {
		for sig := range sigs {
			if sig != syscall.SIGPIPE {
				cmd.Process.Kill()
			}
		}
	}()

	hn, plan, err := setupHostNet(o.net, os.Getpid(), cmd.Process.Pid)
	defer hn.teardown()
	if err == nil {
		err = json.NewEncoder(pipeW).Encode(childConfig{Rootfs: rootfs, Cgroup: cg, Net: plan, Overlay: overlay})
	}
	pipeW.Close()
	if err != nil {
		cmd.Process.Kill()
		cmd.Wait()
		return fail(err)
	}

	err = cmd.Wait()

	var status int
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		status = 0
	case errors.As(err, &exitErr):
		ws := exitErr.Sys().(syscall.WaitStatus)
		if ws.Signaled() {
			status = 128 + int(ws.Signal())
			fmt.Fprintf(os.Stderr, "limpet: killed by signal %d (%v)\n", int(ws.Signal()), ws.Signal())
			if o.memoryBytes > 0 && memoryFailures(cg) > 0 {
				fmt.Fprintf(os.Stderr, "limpet: the memory limit (%d bytes) was hit\n", o.memoryBytes)
			}
		} else {
			status = ws.ExitStatus()
		}
	default:
		// Most likely the namespace could not be created (not root).
		fmt.Fprintf(os.Stderr, "limpet: cannot start container: %v\n", err)
		return 127
	}
	fmt.Fprintf(os.Stderr, "limpet: exit status %d\n", status)
	if status == 0 && o.afterRun != nil {
		if err := o.afterRun(overlay.Upper, plan); err != nil {
			return fail(err)
		}
	}
	return status
}

// child runs inside the new namespaces. It waits for the manager's settings,
// joins the cgroups, sets the hostname, swaps the root filesystem, lets go of
// the host's, mounts a fresh /proc and /dev, sets up its network, then replaces
// itself with the program.
func child(program string, args []string) {
	die := func(what string, err error) {
		fmt.Fprintf(os.Stderr, "limpet: %s: %v\n", what, err)
		os.Exit(127)
	}

	// Wait for the manager to finish building the host side, then read what
	// it decided. If it gave up, the pipe closes empty and so do we; the
	// manager has already said why.
	var cfg childConfig
	config := os.NewFile(3, "config")
	if err := json.NewDecoder(config).Decode(&cfg); err != nil {
		os.Exit(127)
	}
	config.Close() // or the program would start with it open
	rootfs, cgroup := cfg.Rootfs, cfg.Cgroup

	// Join the cgroups first, while the host's /sys is still visible, and
	// before anything else starts. Everything below, and the program, then
	// counts against the limits.
	if err := joinCgroups(cgroup); err != nil {
		die("cannot join cgroup", err)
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

	// For an image, build the stacked view first. It is mounted here, inside
	// this namespace, so it never shows on the host and vanishes with us.
	if cfg.Overlay != nil {
		if err := mountOverlay(*cfg.Overlay); err != nil {
			die("cannot mount image layers", err)
		}
	}

	// pivot_root needs the new root to be a mount point, and a bind mount of
	// the folder onto itself makes it one.
	if err := syscall.Mount(rootfs, rootfs, "", syscall.MS_BIND|syscall.MS_REC, ""); err != nil {
		die("cannot bind-mount rootfs", err)
	}

	// pivot_root(new, old) makes `new` the root and parks the previous root
	// at `old`, which has to be inside `new`. Its name is a fresh one each
	// time, because containers starting at the same moment on the plain
	// ./rootfs share that folder and would delete each other's.
	oldRoot, err := os.MkdirTemp(rootfs, ".old_root_")
	if err != nil {
		die("cannot create .old_root", err)
	}
	if err := syscall.PivotRoot(rootfs, oldRoot); err != nil {
		die("cannot pivot_root", err)
	}
	// The working directory still points into the old root. Move it.
	if err := os.Chdir("/"); err != nil {
		die("cannot chdir to new root", err)
	}

	// Cut the host's filesystem loose and delete the doorway. MNT_DETACH
	// unmounts it as soon as nothing is using it. After this, the host's
	// files are unreachable from inside. It has to come before anything below,
	// which trusts what is in the container's own files: it runs the
	// container's /bin/ip, and writes to paths that may be links.
	oldRoot = "/" + filepath.Base(oldRoot)
	if err := syscall.Unmount(oldRoot, syscall.MNT_DETACH); err != nil {
		die("cannot unmount old root", err)
	}
	if err := os.Remove(oldRoot); err != nil {
		die("cannot remove "+oldRoot, err)
	}

	// /proc is a view the kernel builds for whichever PID namespace mounted
	// it, and ps reads it. Mount a fresh one now that / is the new root.
	if err := syscall.Mount("proc", "/proc", "proc", 0, ""); err != nil {
		die("cannot mount /proc", err)
	}

	// /dev is empty in the rootfs, and plenty of programs need /dev/null. Put
	// a small in-memory filesystem there and create the four basic device
	// files. Each is (major, minor) numbers that tell the kernel which driver
	// to use: 1,3 is "discard everything", 1,5 is "endless zeros".
	if err := mountDev(); err != nil {
		die("cannot set up /dev", err)
	}

	// Bring up this end of the network, using the container's own busybox.
	// It has to come after the root swap because /bin/ip is the container's.
	if err := configureContainerNet(cfg.Net); err != nil {
		die("cannot configure network", err)
	}

	// Look the program up inside the new root, not on the host.
	os.Setenv("PATH", containerPath)
	path, err := exec.LookPath(program)
	if err == nil {
		err = syscall.Exec(path, append([]string{program}, args...), containerEnv())
	}
	fmt.Fprintf(os.Stderr, "limpet: cannot start %q: %v\n", program, err)
	os.Exit(127)
}

// containerEnv is the program's environment: its own PATH and home, and the
// kind of terminal it is on. The rest of the host's stays out, since API keys
// and tokens are often kept there.
func containerEnv() []string {
	env := []string{"PATH=" + containerPath, "HOME=/root"}
	if term := os.Getenv("TERM"); term != "" {
		env = append(env, "TERM="+term)
	}
	return env
}

// mountDev mounts a tmpfs on /dev and creates null, zero, random and urandom.
func mountDev() error {
	if err := syscall.Mount("tmpfs", "/dev", "tmpfs", syscall.MS_NOSUID|syscall.MS_STRICTATIME, "mode=755"); err != nil {
		return err
	}
	devices := []struct {
		name         string
		major, minor int
	}{{"null", 1, 3}, {"zero", 1, 5}, {"random", 1, 8}, {"urandom", 1, 9}}
	old := syscall.Umask(0) // so the files really come out as 0666
	defer syscall.Umask(old)
	for _, d := range devices {
		if err := syscall.Mknod("/dev/"+d.name, syscall.S_IFCHR|0o666, d.major<<8|d.minor); err != nil {
			return fmt.Errorf("mknod %s: %w", d.name, err)
		}
	}
	return nil
}
