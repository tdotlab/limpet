package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// build compiles the program once per test and returns the binary path.
func build(t *testing.T) string {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("creating namespaces needs root")
	}
	if _, err := os.Stat("rootfs/bin/busybox"); err != nil {
		t.Fatal("no root filesystem: run ./make-rootfs.sh first")
	}
	bin := filepath.Join(t.TempDir(), "tiny-docker")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build failed: %v\n%s", err, out)
	}
	return bin
}

// runBin runs the binary and returns its exit code and combined output.
func runBin(t *testing.T, bin string, args ...string) (int, string) {
	t.Helper()
	out, err := exec.Command(bin, args...).CombinedOutput()
	if err == nil {
		return 0, string(out)
	}
	ee, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("could not run binary: %v", err)
	}
	return ee.ExitCode(), string(out)
}

func TestRun(t *testing.T) {
	bin := build(t)
	cases := []struct {
		name     string
		args     []string
		wantCode int
		wantOut  string
	}{
		{"success", []string{"run", "true"}, 0, "exit status 0"},
		{"failure", []string{"run", "false"}, 1, "exit status 1"},
		{"specific code", []string{"run", "sh", "-c", "exit 3"}, 3, "exit status 3"},
		{"child output passes through", []string{"run", "echo", "hi"}, 0, "hi\n"},
		{"unknown program", []string{"run", "no-such-program-xyz"}, 127, "cannot start"},
		{"usage", []string{}, 2, "usage:"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, out := runBin(t, bin, c.args...)
			if code != c.wantCode {
				t.Errorf("exit code = %d, want %d (output: %q)", code, c.wantCode, out)
			}
			if !strings.Contains(out, c.wantOut) {
				t.Errorf("output %q does not contain %q", out, c.wantOut)
			}
		})
	}
}

func TestHostnameIsPrivate(t *testing.T) {
	bin := build(t)
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}

	code, out := runBin(t, bin, "run", "hostname")
	if code != 0 {
		t.Fatalf("exit code = %d (output: %q)", code, out)
	}
	if !strings.Contains(out, containerHostname+"\n") {
		t.Errorf("hostname inside = %q, want %q", out, containerHostname)
	}

	// The host's own name must be untouched afterwards.
	after, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	if after != host {
		t.Errorf("host hostname changed from %q to %q", host, after)
	}
}

func TestProgramIsPID1AndSeesOnlyItself(t *testing.T) {
	bin := build(t)

	code, out := runBin(t, bin, "run", "sh", "-c", "echo pid=$$")
	if code != 0 || !strings.Contains(out, "pid=1\n") {
		t.Errorf("want pid=1, got code %d output %q", code, out)
	}

	// Count numeric entries in the container's /proc.
	code, out = runBin(t, bin, "run", "sh", "-c", "ls /proc | grep -c '^[0-9][0-9]*$'")
	if code != 0 {
		t.Fatalf("exit code = %d (output: %q)", code, out)
	}
	// sh, ls and grep at most; the host has dozens.
	n, _ := strconv.Atoi(strings.SplitN(out, "\n", 2)[0])
	if n < 1 || n > 5 {
		t.Errorf("container sees %d processes, want a handful (output: %q)", n, out)
	}
}

func TestHostProcIsUntouched(t *testing.T) {
	bin := build(t)
	runBin(t, bin, "run", "true")
	// If the container's /proc mount had leaked, the host's /proc would now
	// show the container's view, which does not contain this test process.
	if _, err := os.Stat("/proc/" + strconv.Itoa(os.Getpid())); err != nil {
		t.Errorf("host /proc lost this process: %v", err)
	}
}

// A process cannot kill PID 1 of its own namespace with a signal it has no
// handler for, so the container's program can't kill itself with kill -9.
// The host can, and the manager then reports 137.
func TestKilledFromOutsideReportsSignal(t *testing.T) {
	bin := build(t)
	mgr := exec.Command(bin, "run", "sleep", "30")
	var out strings.Builder
	mgr.Stderr = &out
	if err := mgr.Start(); err != nil {
		t.Fatal(err)
	}
	// Find the container process: the manager's only child.
	var ctr string
	for i := 0; i < 50 && ctr == ""; i++ {
		time.Sleep(100 * time.Millisecond)
		b, _ := exec.Command("ps", "-o", "pid=", "--ppid", strconv.Itoa(mgr.Process.Pid)).Output()
		ctr = strings.TrimSpace(string(b))
	}
	if ctr == "" {
		t.Fatal("never found the container process")
	}
	if err := exec.Command("kill", "-9", ctr).Run(); err != nil {
		t.Fatal(err)
	}
	err := mgr.Wait()
	ee, ok := err.(*exec.ExitError)
	if !ok || ee.ExitCode() != 137 {
		t.Errorf("manager exit = %v, want 137 (stderr: %q)", err, out.String())
	}
	if !strings.Contains(out.String(), "killed by signal 9") {
		t.Errorf("stderr %q lacks the signal report", out.String())
	}
}

func TestProgramCannotKillItselfAsPID1(t *testing.T) {
	bin := build(t)
	code, out := runBin(t, bin, "run", "sh", "-c", "kill -9 $$; sleep 0.2; echo survived")
	if code != 0 || !strings.Contains(out, "survived") {
		t.Errorf("PID 1 should ignore its own kill -9, got code %d output %q", code, out)
	}
}

func TestRootFilesystemIsSwapped(t *testing.T) {
	bin := build(t)

	// The container sees only the folders in rootfs, none of the host's.
	code, out := runBin(t, bin, "run", "ls", "/")
	if code != 0 {
		t.Fatalf("exit code = %d (output: %q)", code, out)
	}
	for _, want := range []string{"bin\n", "proc\n", "etc\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("ls / lacks %q: %q", want, out)
		}
	}
	for _, hostOnly := range []string{"home\n", "usr\n", "var\n", "boot\n"} {
		if strings.Contains(out, hostOnly) {
			t.Errorf("ls / leaks host folder %q: %q", hostOnly, out)
		}
	}

	// Host paths, and the parked old root, are unreachable.
	for _, path := range []string{"/home", "/usr/local/go", "/.old_root", "/old_root"} {
		if code, _ := runBin(t, bin, "run", "ls", path); code == 0 {
			t.Errorf("ls %s worked inside the container", path)
		}
	}

	// Nothing from the container's setup leaked into the host.
	if _, err := os.Stat("/home"); err != nil {
		t.Errorf("host lost /home: %v", err)
	}
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(mounts), "tiny-docker/rootfs") {
		t.Errorf("container mounts leaked into the host:\n%s", mounts)
	}
}

func TestMissingRootfsIsReported(t *testing.T) {
	bin := build(t)
	cmd := exec.Command(bin, "run", "true")
	cmd.Env = append(os.Environ(), "TINY_DOCKER_ROOTFS=/nonexistent")
	out, err := cmd.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 127 {
		t.Errorf("want exit 127, got %v (output %q)", err, out)
	}
	if !strings.Contains(string(out), "make-rootfs.sh") {
		t.Errorf("error should point at make-rootfs.sh: %q", out)
	}
}

func TestDevHasBasicDevices(t *testing.T) {
	bin := build(t)
	code, out := runBin(t, bin, "run", "sh", "-c", "echo x > /dev/null && echo wrote")
	if code != 0 || !strings.Contains(out, "wrote") {
		t.Errorf("/dev/null unusable: code %d output %q", code, out)
	}
	// The container's /dev is its own tmpfs; the host's must be untouched.
	fi, err := os.Stat("/dev/null")
	if err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		t.Errorf("host /dev/null damaged: %v %v", fi, err)
	}
}

func TestBadOptionsAreRejected(t *testing.T) {
	bin := build(t)
	for _, c := range []struct{ arg, want string }{
		{"--bogus=1", "unknown option"},
		{"--memory=lots", "bad size"},
		{"--pids=0", "bad --pids"},
	} {
		code, out := runBin(t, bin, "run", c.arg, "true")
		if code != 2 || !strings.Contains(out, c.want) {
			t.Errorf("%s: code %d output %q, want exit 2 with %q", c.arg, code, out, c.want)
		}
	}
}

const forkLoop = "i=0; while [ $i -lt %d ]; do sleep 30 & i=$((i+1)); done; echo forked-all"

func TestPidsLimitStopsAForkBomb(t *testing.T) {
	bin := build(t)

	// Control: with room to spare, the same loop works. Without this, the
	// failure below could be caused by anything.
	code, out := runBin(t, bin, "run", "--pids=100", "sh", "-c", fmt.Sprintf(forkLoop, 30))
	if code != 0 || !strings.Contains(out, "forked-all") {
		t.Fatalf("control run failed: code %d output %q", code, out)
	}

	// With a cap of 20, forking 200 must be refused by the kernel.
	code, out = runBin(t, bin, "run", "--pids=20", "sh", "-c", fmt.Sprintf(forkLoop, 200))
	if code == 0 || strings.Contains(out, "forked-all") {
		t.Errorf("fork bomb was not stopped: code %d output %q", code, out)
	}
	if !strings.Contains(out, "can't fork") {
		t.Errorf("expected the kernel to refuse a fork, got %q", out)
	}
}

func TestMemoryLimitKillsAHog(t *testing.T) {
	bin := build(t)
	hog := "x=aaaaaaaaaaaaaaaa; while true; do x=\"$x$x\"; done"

	// Control: a small job under the same limit is fine.
	if code, out := runBin(t, bin, "run", "--memory=32m", "echo", "fine"); code != 0 {
		t.Fatalf("control run failed: code %d output %q", code, out)
	}

	code, out := runBin(t, bin, "run", "--memory=32m", "sh", "-c", hog)
	if code != 137 {
		t.Errorf("exit code = %d, want 137 (output %q)", code, out)
	}
	if !strings.Contains(out, "memory limit") {
		t.Errorf("should say the memory limit was hit: %q", out)
	}
}

func cgroupLeftovers(t *testing.T) int {
	t.Helper()
	n := 0
	for _, c := range cgroupControllers {
		entries, err := os.ReadDir(filepath.Join(cgroupRoot, c))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "tiny-docker-") {
				n++
			}
		}
	}
	return n
}

func TestCgroupExistsWhileRunningAndIsCleanedUp(t *testing.T) {
	bin := build(t)
	before := cgroupLeftovers(t)

	mgr := exec.Command(bin, "run", "--memory=64m", "--pids=20", "sleep", "30")
	if err := mgr.Start(); err != nil {
		t.Fatal(err)
	}
	name := "tiny-docker-" + strconv.Itoa(mgr.Process.Pid)
	memFile := filepath.Join(cgroupDir("memory", name), "memory.limit_in_bytes")
	pidsFile := filepath.Join(cgroupDir("pids", name), "pids.max")

	// Wait for the container's process to be inside the cgroup.
	procs := filepath.Join(cgroupDir("pids", name), "cgroup.procs")
	var ctr string
	for i := 0; i < 50 && ctr == ""; i++ {
		time.Sleep(100 * time.Millisecond)
		b, _ := os.ReadFile(procs)
		ctr = strings.TrimSpace(string(b))
	}
	if ctr == "" {
		t.Fatal("no process ever joined the cgroup")
	}
	if b, _ := os.ReadFile(memFile); strings.TrimSpace(string(b)) != "67108864" {
		t.Errorf("memory.limit_in_bytes = %q, want 67108864", b)
	}
	if b, _ := os.ReadFile(pidsFile); strings.TrimSpace(string(b)) != "20" {
		t.Errorf("pids.max = %q, want 20", b)
	}

	exec.Command("kill", "-9", strings.Fields(ctr)[0]).Run()
	mgr.Wait()
	if after := cgroupLeftovers(t); after != before {
		t.Errorf("cgroup folders left behind: %d before, %d after", before, after)
	}
}
