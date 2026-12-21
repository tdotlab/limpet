package main

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

// Network modes. The container always gets its own network namespace, so it
// never sees the host's interfaces. What differs is how it is wired up.
const (
	netNone = "none" // only a loopback interface: no way in or out
	netLink = "link" // a virtual cable to the host, nothing beyond it
	netNAT  = "nat"  // the cable, plus forwarding and masquerading to reach outside
)

// netPlan is what the child needs to know to configure its own end.
type netPlan struct {
	Mode    string
	Addr    string   // the container's address with prefix, e.g. 10.77.5.2/24
	Gateway string   // the host end of the cable, e.g. 10.77.5.1
	DNS     []string // nameservers for /etc/resolv.conf (nat only)
}

// hostNet is the host-side wiring for one container, and how to undo it.
type hostNet struct {
	undo []func() // run in reverse order
}

func (h *hostNet) teardown() {
	for i := len(h.undo) - 1; i >= 0; i-- {
		h.undo[i]()
	}
	h.undo = nil
}

// runCmd runs a command and returns its output in the error if it fails. It
// gets a process group of its own: a second Ctrl-C goes to everything in the
// terminal's foreground group, and would kill the cleanup commands halfway.
func runCmd(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, bytes.TrimSpace(out))
	}
	return nil
}

// subnetFor picks a private /24 for a container from its manager's process
// ID: 10.77.N.0/24 with the host end at .1 and the container at .2. Two
// containers running at once collide if their IDs are 250 apart. A real
// runtime keeps a table of subnets in use.
func subnetFor(managerPID int) (subnet, hostIP, containerIP string) {
	n := managerPID%250 + 1
	return fmt.Sprintf("10.77.%d.0/24", n), fmt.Sprintf("10.77.%d.1", n), fmt.Sprintf("10.77.%d.2", n)
}

func vethName(managerPID int) string { return "tdh" + strconv.Itoa(managerPID) }

// setupHostNet builds the host side of the container's network. childPID is
// the container process as the host sees it. On error everything already
// done is undone.
func setupHostNet(mode string, managerPID, childPID int) (*hostNet, netPlan, error) {
	plan := netPlan{Mode: mode}
	h := &hostNet{}
	if mode == netNone {
		return h, plan, nil
	}
	for _, tool := range []string{"ip", "iptables"} {
		if mode == netLink && tool == "iptables" {
			continue
		}
		if _, err := exec.LookPath(tool); err != nil {
			return h, plan, fmt.Errorf("--net=%s needs %q on the host (for example apt-get install iproute2 iptables)", mode, tool)
		}
	}

	subnet, hostIP, ctrIP := subnetFor(managerPID)
	veth := vethName(managerPID)
	plan.Addr, plan.Gateway = ctrIP+"/24", hostIP

	// A veth is a virtual cable: whatever goes into one end comes out of the
	// other. Create it with the far end already inside the container's
	// network namespace, named eth0 there. The host end keeps the name veth.
	if err := runCmd("ip", "link", "add", veth, "type", "veth", "peer", "name", "eth0", "netns", strconv.Itoa(childPID)); err != nil {
		return h, plan, err
	}
	// Deleting one end deletes the pair. This runs on exit even though the
	// kernel also removes the pair once the container's namespace is gone.
	h.undo = append(h.undo, func() { runCmd("ip", "link", "del", veth) })

	if err := runCmd("ip", "addr", "add", hostIP+"/24", "dev", veth); err != nil {
		h.teardown()
		return h, plan, err
	}
	if err := runCmd("ip", "link", "set", veth, "up"); err != nil {
		h.teardown()
		return h, plan, err
	}
	if mode == netLink {
		return h, plan, nil
	}

	// nat: the container's packets carry the source address 10.77.N.2, which
	// nothing outside this machine can send replies to. Masquerading rewrites
	// the source to the host's own address on the way out and undoes it for
	// replies. The kernel only forwards packets between interfaces if asked.
	prev, err := os.ReadFile("/proc/sys/net/ipv4/ip_forward")
	if err != nil {
		h.teardown()
		return h, plan, err
	}
	if strings.TrimSpace(string(prev)) != "1" {
		if err := os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1"), 0o644); err != nil {
			h.teardown()
			return h, plan, err
		}
		h.undo = append(h.undo, func() { os.WriteFile("/proc/sys/net/ipv4/ip_forward", prev, 0o644) })
	}
	// -A adds the rule and -D deletes the identical one. -w waits if another
	// program is editing the firewall at the same moment.
	rule := func(action string) []string {
		return []string{"-w", "-t", "nat", action, "POSTROUTING", "-s", subnet, "!", "-o", veth, "-j", "MASQUERADE"}
	}
	if err := runCmd("iptables", rule("-A")...); err != nil {
		h.teardown()
		return h, plan, err
	}
	h.undo = append(h.undo, func() {
		if err := runCmd("iptables", rule("-D")...); err != nil {
			fmt.Fprintf(os.Stderr, "limpet: a firewall rule was left behind: %v\n", err)
		}
	})

	plan.DNS = hostNameservers()
	return h, plan, nil
}

// hostNameservers copies the host's resolvers, skipping loopback addresses
// such as 127.0.0.53, which would point at the container's own empty
// loopback. If nothing is left it falls back to a public resolver.
func hostNameservers() []string {
	var out []string
	if b, err := os.ReadFile("/etc/resolv.conf"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) == 2 && f[0] == "nameserver" {
				if ip := net.ParseIP(f[1]); ip != nil && !ip.IsLoopback() {
					out = append(out, f[1])
				}
			}
		}
	}
	if len(out) == 0 {
		out = []string{"8.8.8.8"}
	}
	return out
}

// configureContainerNet runs inside the container, after the root swap, using
// the container's own busybox. It raises loopback (down in a new namespace)
// and, unless the mode is none, addresses its end of the cable.
func configureContainerNet(plan netPlan) error {
	steps := [][]string{{"link", "set", "lo", "up"}}
	if plan.Mode != netNone {
		steps = append(steps,
			[]string{"addr", "add", plan.Addr, "dev", "eth0"},
			[]string{"link", "set", "eth0", "up"},
		)
	}
	if plan.Mode == netNAT {
		steps = append(steps, []string{"route", "add", "default", "via", plan.Gateway})
	}
	for _, s := range steps {
		if err := runCmd("/bin/ip", s...); err != nil {
			return err
		}
	}
	if plan.Mode == netNAT {
		return os.WriteFile("/etc/resolv.conf", []byte(resolvConf(plan.DNS)), 0o644)
	}
	return nil
}

// resolvConf is the text of the container's /etc/resolv.conf.
func resolvConf(nameservers []string) string {
	var conf strings.Builder
	for _, ns := range nameservers {
		conf.WriteString("nameserver " + ns + "\n")
	}
	return conf.String()
}
