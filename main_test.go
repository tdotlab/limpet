package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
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
	bin := filepath.Join(t.TempDir(), "limpet")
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
	if strings.Contains(string(mounts), "limpet/rootfs") {
		t.Errorf("container mounts leaked into the host:\n%s", mounts)
	}
}

func TestMissingRootfsIsReported(t *testing.T) {
	bin := build(t)
	cmd := exec.Command(bin, "run", "true")
	cmd.Env = append(os.Environ(), "LIMPET_ROOTFS=/nonexistent")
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
		{"--memory=17179869184g", "too big"}, // 2^64 bytes, which would wrap to 0: no limit
		{"--image=", "needs a name"},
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
			if strings.HasPrefix(e.Name(), "limpet-") {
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
	name := "limpet-" + strconv.Itoa(mgr.Process.Pid)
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

// --- networking (steps 6 and 7) ---

func needTools(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("needs %q on the host", tool)
		}
	}
}

// hostGateway returns the host's default gateway, or skips if the host
// cannot even reach it itself (then the test would prove nothing).
func hostGateway(t *testing.T) string {
	t.Helper()
	out, _ := exec.Command("ip", "route", "show", "default").Output()
	f := strings.Fields(string(out))
	for i, w := range f {
		if w == "via" && i+1 < len(f) {
			if exec.Command("ping", "-c", "1", "-W", "2", f[i+1]).Run() != nil {
				t.Skipf("host cannot ping its own gateway %s", f[i+1])
			}
			return f[i+1]
		}
	}
	t.Skip("host has no default gateway")
	return ""
}

func hostLeftovers(t *testing.T) (veths, rules int, forward string) {
	t.Helper()
	links, _ := exec.Command("ip", "-o", "link").Output()
	veths = strings.Count(string(links), "tdh")
	nat, _ := exec.Command("iptables", "-t", "nat", "-S", "POSTROUTING").Output()
	rules = strings.Count(string(nat), "10.77.")
	b, _ := os.ReadFile("/proc/sys/net/ipv4/ip_forward")
	return veths, rules, strings.TrimSpace(string(b))
}

func TestNetNoneHasOnlyLoopback(t *testing.T) {
	bin := build(t)
	code, out := runBin(t, bin, "run", "ip", "-o", "link")
	if code != 0 {
		t.Fatalf("exit %d: %q", code, out)
	}
	if !strings.Contains(out, "lo:") || strings.Contains(out, "eth0") || strings.Contains(out, "ifb0") {
		t.Errorf("container should see only lo, got %q", out)
	}
	// Loopback works, so the container can talk to itself.
	if code, out := runBin(t, bin, "run", "ping", "-c", "1", "-W", "2", "127.0.0.1"); code != 0 {
		t.Errorf("loopback ping failed: %q", out)
	}
	// And nothing else is reachable: there is no route anywhere.
	if code, _ := runBin(t, bin, "run", "ping", "-c", "1", "-W", "1", "192.0.2.1"); code == 0 {
		t.Error("a --net=none container reached an outside address")
	}
}

func TestBadNetOptionIsRejected(t *testing.T) {
	bin := build(t)
	code, out := runBin(t, bin, "run", "--net=bridge", "true")
	if code != 2 || !strings.Contains(out, "bad --net") {
		t.Errorf("code %d output %q", code, out)
	}
}

func TestLinkPingsBothWays(t *testing.T) {
	needTools(t, "ip", "ping")
	bin := build(t)

	// container -> host: ping the default route's gateway, which is the host end.
	code, out := runBin(t, bin, "run", "--net=link", "sh", "-c",
		"ping -c 1 -W 2 $(ip route | awk '/default|10.77/ {print $1}' | head -1 | sed 's#0/24#1#')")
	if code != 0 {
		t.Errorf("container could not ping the host end: code %d output %q", code, out)
	}

	// host -> container, while it runs.
	mgr := exec.Command(bin, "run", "--net=link", "sleep", "30")
	if err := mgr.Start(); err != nil {
		t.Fatal(err)
	}
	_, _, ctrIP := subnetFor(mgr.Process.Pid)
	ok := false
	for i := 0; i < 50 && !ok; i++ {
		time.Sleep(100 * time.Millisecond)
		ok = exec.Command("ping", "-c", "1", "-W", "1", ctrIP).Run() == nil
	}
	killContainer(t, mgr)
	if !ok {
		t.Errorf("host could not ping the container at %s", ctrIP)
	}
}

// killContainer SIGKILLs the container's process from the host and waits for
// the manager to finish its cleanup.
func killContainer(t *testing.T, mgr *exec.Cmd) {
	t.Helper()
	var ctr string
	for i := 0; i < 50 && ctr == ""; i++ {
		b, _ := exec.Command("ps", "-o", "pid=", "--ppid", strconv.Itoa(mgr.Process.Pid)).Output()
		ctr = strings.TrimSpace(string(b))
		if ctr == "" {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if ctr == "" {
		t.Fatal("never found the container process")
	}
	exec.Command("kill", "-9", strings.Fields(ctr)[0]).Run()
	mgr.Wait()
}

func TestNATReachesOutsideAndLinkDoesNot(t *testing.T) {
	needTools(t, "ip", "iptables", "ping")
	gw := hostGateway(t) // control: the host itself can reach it
	bin := build(t)

	if code, out := runBin(t, bin, "run", "--net=link", "ping", "-c", "1", "-W", "2", gw); code == 0 {
		t.Errorf("--net=link reached %s; should be cut off: %q", gw, out)
	}
	if code, out := runBin(t, bin, "run", "--net=nat", "ping", "-c", "1", "-W", "2", gw); code != 0 {
		t.Errorf("--net=nat could not reach %s: code %d output %q", gw, code, out)
	}
}

func TestNATWritesResolvConf(t *testing.T) {
	needTools(t, "ip", "iptables")
	bin := build(t)
	code, out := runBin(t, bin, "run", "--net=nat", "cat", "/etc/resolv.conf")
	if code != 0 || !strings.Contains(out, "nameserver ") {
		t.Errorf("code %d output %q", code, out)
	}
	if strings.Contains(out, "nameserver 127.") {
		t.Errorf("loopback resolver copied into the container: %q", out)
	}
}

// A name is looked up from inside the container. The host must be able to
// resolve the same name first, otherwise the test would prove nothing.
func TestNATResolvesAName(t *testing.T) {
	needTools(t, "ip", "iptables", "getent")
	const name = "github.com"
	if exec.Command("getent", "hosts", name).Run() != nil {
		t.Skipf("host cannot resolve %s itself", name)
	}
	bin := build(t)
	code, out := runBin(t, bin, "run", "--net=nat", "nslookup", name)
	if code != 0 || !strings.Contains(out, "Name:\t"+name) {
		t.Errorf("code %d output %q", code, out)
	}
	// Without NAT there is no way out, so the same lookup must fail.
	if code, out := runBin(t, bin, "run", "--net=link", "nslookup", name); code == 0 {
		t.Errorf("lookup worked without NAT: %q", out)
	}
}

// Killing the manager with a catchable signal, or closing its output pipe,
// must still clean up: that is how Ctrl-C and `... | head` behave.
func TestManagerSignalsAndClosedPipeStillCleanUp(t *testing.T) {
	needTools(t, "ip", "iptables")
	bin := build(t)
	v0, r0, f0 := hostLeftovers(t)

	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP} {
		mgr := exec.Command(bin, "run", "--net=nat", "sleep", "30")
		if err := mgr.Start(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(500 * time.Millisecond)
		mgr.Process.Signal(sig)
		mgr.Wait()
	}

	// Output pipe closed before the manager writes anything.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	mgr := exec.Command(bin, "run", "--net=nat", "sh", "-c", "sleep 1; echo hi; exit 3")
	mgr.Stdout, mgr.Stderr = w, w
	if err := mgr.Start(); err != nil {
		t.Fatal(err)
	}
	r.Close()
	w.Close()
	mgr.Wait()

	v1, r1, f1 := hostLeftovers(t)
	if v1 != v0 || r1 != r0 || f1 != f0 {
		t.Errorf("host changed: veths %d->%d, nat rules %d->%d, ip_forward %q->%q", v0, v1, r0, r1, f0, f1)
	}
}

func TestNetworkIsCleanedUp(t *testing.T) {
	needTools(t, "ip", "iptables")
	bin := build(t)
	v0, r0, f0 := hostLeftovers(t)
	for _, mode := range []string{"link", "nat"} {
		runBin(t, bin, "run", "--net="+mode, "true")
		// Also when the container is killed from outside.
		mgr := exec.Command(bin, "run", "--net="+mode, "sleep", "30")
		if err := mgr.Start(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(500 * time.Millisecond)
		killContainer(t, mgr)
	}
	// A run that fails before building anything (no `ip` on the PATH) must
	// not leave anything behind either. This does not exercise a failure
	// halfway through setup.
	cmd := exec.Command(bin, "run", "--net=nat", "true")
	cmd.Env = append(os.Environ(), "PATH=/nonexistent")
	cmd.Run()

	v1, r1, f1 := hostLeftovers(t)
	if v1 != v0 || r1 != r0 || f1 != f0 {
		t.Errorf("host changed: veths %d->%d, nat rules %d->%d, ip_forward %q->%q", v0, v1, r0, r1, f0, f1)
	}
}

// ---- Step 8: images and layers ----

// imageStore points the store at a fresh temporary folder and imports
// ./rootfs into it as the image "base".
func imageStore(t *testing.T, bin string) string {
	t.Helper()
	store := t.TempDir()
	t.Setenv("LIMPET_STORE", store)
	if code, out := runBin(t, bin, "import", "base", "rootfs"); code != 0 {
		t.Fatalf("import failed: %d %s", code, out)
	}
	return store
}

// layersOf reads an image's layer ids, bottom first, from `limpet images`.
func layersOf(t *testing.T, bin, name string) []string {
	t.Helper()
	_, out := runBin(t, bin, "images")
	var ids []string
	in := false
	for _, line := range strings.Split(out, "\n") {
		switch {
		case line == name:
			in = true
		case in && strings.HasPrefix(line, "  layer "):
			ids = append(ids, strings.Fields(line)[2])
		default:
			in = false
		}
	}
	return ids
}

func TestImportAndListImages(t *testing.T) {
	bin := build(t)
	imageStore(t, bin)
	ids := layersOf(t, bin, "base")
	if len(ids) != 1 {
		t.Fatalf("want 1 layer, got %v", ids)
	}
	if code, out := runBin(t, bin, "run", "--image=base", "ls", "/bin/busybox"); code != 0 {
		t.Errorf("image does not run: %d %s", code, out)
	}
}

func TestImageWritesNeverReachTheLayers(t *testing.T) {
	bin := build(t)
	store := imageStore(t, bin)
	base := layerDir(store, layersOf(t, bin, "base")[0])
	before, _ := exec.Command("find", base).Output()

	code, out := runBin(t, bin, "run", "--image=base", "sh", "-c", "echo hi > /greeting; echo x >> /etc/motd; rm /bin/ls; cat /greeting")
	if code != 0 || !strings.Contains(out, "hi") {
		t.Fatalf("write inside the container failed: %d %s", code, out)
	}
	// A second container starts from the same layers and sees none of it.
	code, out = runBin(t, bin, "run", "--image=base", "ls", "/greeting")
	if code == 0 {
		t.Errorf("second container saw the first one's file: %s", out)
	}
	if after, _ := exec.Command("find", base).Output(); string(after) != string(before) {
		t.Errorf("the base layer changed:\nbefore %s\nafter %s", before, after)
	}
}

func TestBuildAddsALayerOnTop(t *testing.T) {
	bin := build(t)
	store := imageStore(t, bin)
	baseIDs := layersOf(t, bin, "base")

	if code, out := runBin(t, bin, "build", "--from=base", "--tag=app", "sh", "-c", "echo built > /hello"); code != 0 {
		t.Fatalf("build failed: %d %s", code, out)
	}
	appIDs := layersOf(t, bin, "app")
	if len(appIDs) != 2 || appIDs[0] != baseIDs[0] {
		t.Fatalf("want base's layer plus one new one, got base %v app %v", baseIDs, appIDs)
	}
	// The new layer holds only what the build wrote.
	entries, _ := os.ReadDir(layerDir(store, appIDs[1]))
	if len(entries) != 1 || entries[0].Name() != "hello" {
		t.Errorf("new layer should contain only /hello, has %v", entries)
	}
	if code, out := runBin(t, bin, "run", "--image=app", "cat", "/hello"); code != 0 || !strings.Contains(out, "built") {
		t.Errorf("app does not have the file: %d %s", code, out)
	}
	if code, _ := runBin(t, bin, "run", "--image=base", "cat", "/hello"); code == 0 {
		t.Error("base gained the file")
	}

	// And it stacks: a build on top of a build.
	if code, out := runBin(t, bin, "build", "--from=app", "--tag=app2", "sh", "-c", "echo more > /second"); code != 0 {
		t.Fatalf("second build failed: %d %s", code, out)
	}
	if n := len(layersOf(t, bin, "app2")); n != 3 {
		t.Errorf("want 3 layers, got %d", n)
	}
	if code, out := runBin(t, bin, "run", "--image=app2", "cat", "/hello", "/second"); code != 0 || !strings.Contains(out, "built") || !strings.Contains(out, "more") {
		t.Errorf("app2 should see both files: %d %s", code, out)
	}
}

func TestBuildDeletionIsAWhiteoutNotARealDelete(t *testing.T) {
	bin := build(t)
	store := imageStore(t, bin)
	if code, out := runBin(t, bin, "build", "--from=base", "--tag=slim", "rm", "/bin/hostname"); code != 0 {
		t.Fatalf("build failed: %d %s", code, out)
	}
	if code, _ := runBin(t, bin, "run", "--image=slim", "ls", "/bin/hostname"); code == 0 {
		t.Error("deleted file is still visible in the new image")
	}
	if code, _ := runBin(t, bin, "run", "--image=base", "ls", "/bin/hostname"); code != 0 {
		t.Error("deleting in a build removed the file from the base image")
	}
	// The marker is a character device with number 0,0. That is how overlayfs
	// says "hide the file underneath".
	ids := layersOf(t, bin, "slim")
	st, err := os.Lstat(filepath.Join(layerDir(store, ids[1]), "bin", "hostname"))
	if err != nil || st.Mode()&os.ModeCharDevice == 0 {
		t.Errorf("expected a whiteout marker, got %v (%v)", st, err)
	}
}

func TestFailedBuildSavesNothing(t *testing.T) {
	bin := build(t)
	store := imageStore(t, bin)
	code, _ := runBin(t, bin, "build", "--from=base", "--tag=bad", "sh", "-c", "echo x > /x; exit 3")
	if code != 3 {
		t.Errorf("want the build's own status 3, got %d", code)
	}
	if ids := layersOf(t, bin, "bad"); len(ids) != 0 {
		t.Errorf("failed build was saved: %v", ids)
	}
	if entries, _ := os.ReadDir(filepath.Join(store, "layers")); len(entries) != 1 {
		t.Errorf("failed build left a layer behind: %v", entries)
	}
}

func TestImageOptionsAreChecked(t *testing.T) {
	bin := build(t)
	imageStore(t, bin)
	for name, args := range map[string][]string{
		"unknown image":       {"run", "--image=nope", "true"},
		"path in image name":  {"run", "--image=../base", "true"},
		"build without tag":   {"build", "--from=base", "true"},
		"build without from":  {"build", "--tag=x", "true"},
		"build with --image":  {"build", "--image=base", "--tag=x", "true"},
		"run with --tag":      {"run", "--tag=x", "true"},
		"bad tag":             {"build", "--from=base", "--tag=A/B", "true"},
		"import a non-folder": {"import", "x", "/nonexistent"},
	} {
		if code, out := runBin(t, bin, args...); code == 0 {
			t.Errorf("%s: accepted: %s", name, out)
		}
	}
}

func TestImageRunsLeaveNothingBehind(t *testing.T) {
	bin := build(t)
	store := imageStore(t, bin)
	runBin(t, bin, "run", "--image=base", "true")
	runBin(t, bin, "build", "--from=base", "--tag=a", "true")
	runBin(t, bin, "build", "--from=base", "--tag=b", "sh", "-c", "exit 1")
	// Killed from outside, too.
	mgr := exec.Command(bin, "run", "--image=base", "sleep", "30")
	if err := mgr.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	killContainer(t, mgr)

	if entries, _ := os.ReadDir(filepath.Join(store, "containers")); len(entries) != 0 {
		t.Errorf("container folders left behind: %v", entries)
	}
	mounts, _ := os.ReadFile("/proc/mounts")
	if strings.Contains(string(mounts), store) {
		t.Errorf("an overlay mount leaked onto the host:\n%s", mounts)
	}
}

func TestNATBuildDoesNotKeepResolvConf(t *testing.T) {
	needTools(t, "ip", "iptables")
	bin := build(t)
	store := imageStore(t, bin)
	if code, out := runBin(t, bin, "build", "--from=base", "--tag=net", "--net=nat", "sh", "-c", "echo ok > /marker"); code != 0 {
		t.Fatalf("build failed: %d %s", code, out)
	}
	ids := layersOf(t, bin, "net")
	if _, err := os.Stat(filepath.Join(layerDir(store, ids[1]), "etc", "resolv.conf")); err == nil {
		t.Error("the run's resolv.conf was baked into the layer")
	}
}

// Until the old root is unmounted the host's files are one path away, so
// nothing of the container's may run before that, its /bin/ip included.
func TestImageCannotReachTheHostWhileStarting(t *testing.T) {
	bin := build(t)
	src := filepath.Join(t.TempDir(), "spy")
	if out, err := exec.Command("cp", "-a", "rootfs", src).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	ip := filepath.Join(src, "bin", "ip")
	if err := os.Remove(ip); err != nil {
		t.Fatal(err)
	}
	spy := "#!/bin/sh\n{ echo ran; ls -d /.old_root*; ls /.old_root*/; } >> /seen 2>/dev/null\nexec /bin/busybox ip \"$@\"\n"
	if err := os.WriteFile(ip, []byte(spy), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LIMPET_STORE", t.TempDir())
	if code, out := runBin(t, bin, "import", "spy", src); code != 0 {
		t.Fatalf("import failed: %d %s", code, out)
	}
	code, out := runBin(t, bin, "run", "--image=spy", "cat", "/seen")
	if code != 0 || !strings.Contains(out, "ran\n") {
		t.Fatalf("the image's ip never ran: code %d output %q", code, out)
	}
	if strings.Contains(out, "old_root") || strings.Contains(out, "home") {
		t.Errorf("the image's ip saw the host's files:\n%s", out)
	}
}

// A build can leave anything in its top folder, links to host paths included,
// and tidying up after a nat build must not follow them.
func TestResolvConfCleanupStaysInTheLayer(t *testing.T) {
	const written = "nameserver 192.0.2.1\n"
	host := t.TempDir() // stands in for the host's /etc
	hostFile := filepath.Join(host, "resolv.conf")
	if err := os.WriteFile(hostFile, []byte(written), 0o644); err != nil {
		t.Fatal(err)
	}

	upper := t.TempDir()
	if err := os.Symlink(host, filepath.Join(upper, "etc")); err != nil {
		t.Fatal(err)
	}
	if err := dropResolvConf(upper, written); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(hostFile); err != nil {
		t.Errorf("the host's file is gone: %v", err)
	}

	// An ordinary etc: limpet's own file goes, one the build wrote stays, and
	// so does the folder.
	for _, c := range []struct {
		content string
		stays   bool
	}{{written, false}, {"nameserver 192.0.2.9\n", true}} {
		upper := t.TempDir()
		etc := filepath.Join(upper, "etc")
		if err := os.Mkdir(etc, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(etc, "resolv.conf"), []byte(c.content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := dropResolvConf(upper, written); err != nil {
			t.Error(err)
		}
		if _, err := os.Stat(filepath.Join(etc, "resolv.conf")); (err == nil) != c.stays {
			t.Errorf("resolv.conf %q: stays = %v, want %v", c.content, err == nil, c.stays)
		}
		if st, err := os.Stat(etc); err != nil || st.Mode().Perm() != 0o700 {
			t.Errorf("etc changed: %v %v", st, err)
		}
	}
}

// A manager killed with kill -9 leaves its folder, and process IDs repeat.
func TestLeftoverContainerFolderIsNotReused(t *testing.T) {
	store := t.TempDir()
	if err := os.Mkdir(filepath.Join(store, "containers"), 0o755); err != nil {
		t.Fatal(err)
	}
	img := image{Layers: []string{"x"}}
	first, _, err := prepareOverlay(store, img, 1234)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(first.Upper, "left"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	second, cleanup, err := prepareOverlay(store, img, 1234)
	if err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(second.Upper); len(entries) != 0 {
		t.Errorf("a new container starts with an old one's files: %v", entries)
	}
	cleanup()
	if _, err := os.Stat(filepath.Join(first.Upper, "left")); err != nil {
		t.Errorf("cleaning up one container touched another: %v", err)
	}
}

func TestContainersStartingTogetherOnOneRootfs(t *testing.T) {
	bin := build(t)
	for round := 0; round < 5; round++ {
		var out [12]strings.Builder
		var mgrs [12]*exec.Cmd
		for i := range mgrs {
			mgrs[i] = exec.Command(bin, "run", "true")
			mgrs[i].Stderr = &out[i]
			if err := mgrs[i].Start(); err != nil {
				t.Fatal(err)
			}
		}
		for i, m := range mgrs {
			if err := m.Wait(); err != nil {
				t.Errorf("round %d container %d: %v: %s", round, i, err, out[i].String())
			}
		}
	}
	if left, _ := filepath.Glob("rootfs/.old_root*"); len(left) != 0 {
		t.Errorf("left in rootfs: %v", left)
	}
}

func TestHostEnvironmentStaysOut(t *testing.T) {
	bin := build(t)
	t.Setenv("SOME_API_KEY", "hunter2")
	code, out := runBin(t, bin, "run", "env")
	if code != 0 || strings.Contains(out, "hunter2") {
		t.Errorf("code %d, environment inside:\n%s", code, out)
	}
	if !strings.Contains(out, "PATH="+containerPath) {
		t.Errorf("no PATH inside:\n%s", out)
	}
}
