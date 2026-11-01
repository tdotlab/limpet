# tiny-docker

A container runtime built step by step from scratch, to learn what Docker actually does. The goal is learning, not a runtime anyone should use. A container turns out to be an ordinary Linux process that the kernel limits in what it can see (namespaces), what it can use (cgroups) and which files it has (its root filesystem). Each step adds one of those.

## Setup

Go 1.24 or newer, standard library only. Steps 6 and 7 (`--net=link` and `--net=nat`) need `ip` and, for nat, `iptables` on the host: `apt-get install iproute2 iptables`. Inside the container the root filesystem's own busybox does the work. Step 5 needs cgroup v1 (separate `memory` and `pids` folders under `/sys/fs/cgroup`), which is what this sandbox has. A machine on cgroup v2 would need different file names and is not handled. The root filesystem is built by `make-rootfs.sh`, which needs `apt` and the Ubuntu package archive (Debian also works). Linux and root are needed from step 2 onward, since namespaces and cgroups are Linux kernel features. Without root, `run` fails to start and the tests skip themselves.

## Usage

```bash
cd projects/tiny-docker
./make-rootfs.sh                      # once, builds ./rootfs
go build -o tiny-docker .
./tiny-docker run [--memory=64m] [--pids=20] [--net=none|link|nat] <program> [args...]  # needs root
```

`go run` works too, but it prints its own extra "exit status" line and always exits 1 when the program fails. The program name is looked up inside the container, so use `sh` or `ls`, not host paths. `TINY_DOCKER_ROOTFS=/some/dir` points at a different root filesystem.

Run the tests:

```bash
cd projects/tiny-docker
go test ./... -v
```

## Plan

1. Run a program as a child process and report how it ended. (done)
2. Give the child its own hostname with a UTS namespace. (done)
3. Give it its own process list: a PID namespace and a fresh `/proc`. (done)
4. Swap its root filesystem with `pivot_root`, so it can't see the host's files. (done)
5. Cap its memory and process count with cgroups. (done)
6. Give it its own network stack and a virtual cable to the host. (done)
7. Let it reach beyond the host: forwarding, NAT, resolver settings. (done)

Later steps are decided as we go. Nothing planned. Candidates: cgroup v2, a table of subnets in use, port forwarding, a real image format with layers.

## Notes

### Step 1: a child process and its exit status

`run` starts the program, waits for it, and exits with the same status. The status line goes to stderr so it never mixes with the program's own output.

Go's `cmd.Run()` does the starting and the waiting for you. Underneath it is one `clone` system call (with a flag that pauses the parent until the child execs), then an exec. That is the same fork, exec, wait pattern as tiny-shell's step 3. Everything a container does later hangs off that child: the runtime sets up restrictions around it, then starts it.

The status follows the shell convention. A normal exit gives its own code, 0 to 255. A program killed by signal N gives 128+N, so `kill -9` shows 137. A program that can't be started at all, such as an unknown name, gives 127. Go reports the first two through `ExitError` and the last as a plain error, which is why `run` has three branches.

The child inherits stdin, stdout and stderr from tiny-docker, so it reads and writes the same terminal.

### Step 2: a private hostname

The hostname is one of several things the kernel keeps per "namespace". Normally every process shares one namespace, so renaming the machine renames it for everyone. A new UTS namespace gets a copy of the current hostname, and from then on changes made inside it stay inside it. The one flag that does this is `CLONE_NEWUTS`, set on the child through `SysProcAttr.Cloneflags`.

The hostname has to be set after the namespace exists but before the user's program starts, and Go can't put code in that gap. Go has no plain `fork()`: its runtime runs several threads, and a forked copy would keep only one of them. So tiny-docker starts a second copy of itself, `/proc/self/exe child <program> ...`, already inside the new namespace. That copy calls `Sethostname("container")` and then replaces itself with the real program using `syscall.Exec`, the same swap as tiny-shell's step 2. This re-exec pattern is also how runc does it. `child` is an internal word, not something to type by hand.

Because of the swap, the program is the same process the manager started, so the manager's wait and status reporting from step 1 work unchanged.

Check it by hand: `hostname` on the host, then `tiny-docker run sh -c 'hostname; hostname boom; hostname'`. The program sees `container`, can rename itself to `boom`, and the host's name never changes. The test does the first half of that.

The hostname is fixed at `container` for now.

### Step 3: a private process list

Three things change, and each one is needed.

`CLONE_NEWPID` gives the child its own numbering. The first process in a PID namespace is PID 1, so the program sees `$$` as 1. The host still sees it under its normal, larger number. Processes outside the namespace are invisible from inside.

The catch is that `ps` doesn't ask the kernel for the process list. It reads the directory `/proc`, which the kernel fills in for whichever PID namespace mounted it. The child inherits the host's `/proc`, so `ps` would still list every host process, with numbers that don't match. The fix is to mount a new `/proc` inside the namespace, which needs its own mount table: `CLONE_NEWNS`.

Even then, mounts are "shared" by default, and a mount in a new mount namespace would spread back to the host and replace its `/proc`. So the child first marks every mount private (`MS_PRIVATE|MS_REC` on `/`), then mounts `/proc`. Skipping that line is the classic way to break the host. The test `TestHostProcIsUntouched` checks that it didn't happen.

Because the child is PID 1, it keeps that PID when `syscall.Exec` swaps in the program, so the program is the namespace's PID 1.

PID 1 gets special treatment from the kernel: a signal sent from inside its own namespace is dropped unless the program installed a handler for it. So `kill -9 $$` inside the container does nothing, while the same kill sent from the host works and the manager reports 137. That's also why a container's main process often needs to handle SIGTERM itself or `docker stop` hangs until it gets force-killed. The step 1 test that killed the program from inside had to be rewritten to kill it from outside.

Try it: `tiny-docker run sh -c 'echo $$; ps -o pid,ppid,comm'` shows PID 1 and almost nothing else.

### Step 4: a different `/`

`make-rootfs.sh` builds the new root: an ordinary folder holding one static program, `busybox`, which implements `sh`, `ls`, `ps` and about 270 other commands, with one symlink per command. Alpine Linux is built the same way, and a real image would just be a bigger folder from a downloaded tarball. The first plan was to download Alpine's official tarball, but this sandbox's network policy blocks `dl-cdn.alpinelinux.org`, and Docker Hub rate-limited the pull with a 429. The Ubuntu `busybox-static` package was reachable, so that is the source. Swap in any other folder with `TINY_DOCKER_ROOTFS`.

The child then does five things in order, inside its private mount namespace:

1. Mark all mounts private, as in step 3. `pivot_root` refuses to work while the mount is shared.
2. Bind-mount the rootfs folder onto itself. `pivot_root` needs the new root to be a mount point, and this is the cheap way to make an ordinary folder into one.
3. `pivot_root(rootfs, rootfs/.old_root)` makes the folder the new `/` and parks the old root inside it.
4. Mount a fresh `/proc`, now that `/proc` means the new root's.
5. Unmount `/.old_root` (lazily, with `MNT_DETACH`) and delete the folder. Until this step the host's whole filesystem is still reachable at `/.old_root`. Afterwards it isn't reachable at all.

`chroot` is the older way to do step 3. It only changes where a path starting with `/` begins, and the old root stays mounted, so a program with enough privilege can climb back out. `pivot_root` plus the unmount removes the old root from the process's mount table entirely, which is why container runtimes use it.

The program is looked up on the container's `PATH` (`/usr/sbin:/usr/bin:/sbin:/bin`), not the host's. The child also has to `Chdir("/")` after the pivot, because its working directory would otherwise still point into the old root.

What it doesn't have yet: `/dev` is an empty folder until step 5, so programs that open `/dev/null` fail, and there is no `/etc/passwd`. `/proc/mounts` inside shows `/dev/vda / ext4`, which is the host's disk mounted at the rootfs folder, not a second copy of anything. Try `./tiny-docker run sh -c 'ls /; ls /home'`.

### Step 5: a budget

A cgroup is a folder. The kernel exposes each resource as a directory tree under `/sys/fs/cgroup`, and everything is done with ordinary file operations. `mkdir` makes a cgroup. Writing a number into `memory.limit_in_bytes` or `pids.max` inside it sets a limit. Writing a process ID into `cgroup.procs` puts that process in the group. `rmdir` removes it, and only once it's empty. `cgroup.go` is just those four operations.

The manager creates the cgroup and sets the limits before starting the child. The child then joins it as its first act, by writing `0` into `cgroup.procs`, which means "me". That avoids working out the child's PID as the host sees it, which differs from its PID inside the new namespace. It has to happen before the pivot, because afterwards `/sys/fs/cgroup` isn't visible. Anything the container starts later inherits the group, so a fork bomb's children are all counted. The manager deletes the folders after the container exits, retrying briefly because the kernel can take a moment to empty the group.

- `--pids=20` caps the number of processes and threads. The 21st `fork` fails with `EAGAIN`, which the shell reports as `can't fork: Resource temporarily unavailable`. The container keeps running, and only the extra processes are refused.
- `--memory=32m` caps memory (`k`, `m`, `g` suffixes, or plain bytes). Going over doesn't make allocation fail the way pids does. The kernel's out-of-memory killer picks a process in the group and sends it SIGKILL, so the manager sees "killed by signal 9" and exit 137. It reads `memory.failcnt` to tell that apart from any other SIGKILL and says the limit was hit. There is no swap on this machine. With swap, a process can exceed the memory limit by paging, unless the combined memory and swap limit is also set.

The first fork-bomb attempt proved nothing. Every forked job failed because the shell opens `/dev/null` for background jobs, and `/dev` was empty, so the failure was real but for the wrong reason. This step therefore adds the missing piece: a tmpfs mounted on `/dev` with `null`, `zero`, `random` and `urandom` made by `mknod`. Each is a pair of numbers (major, minor) that tells the kernel which driver the file talks to. The fork-bomb test now has a control: the same loop with a roomy limit must succeed, so the failing run is known to fail because of the cap and nothing else. The memory test works the same way.

Try it: `./tiny-docker run --pids=20 sh -c 'while true; do sleep 30 & done'` and watch it stop at 20, or `./tiny-docker run --memory=32m sh -c 'x=aaaaaaaa; while true; do x="$x$x"; done'`.

### Step 6: a network of its own

`CLONE_NEWNET` gives the child a network namespace: its own interfaces, addresses, routes, firewall and port numbers. A fresh one contains only a loopback interface, and it is switched off. That is `--net=none`, the default and the safest mode: the container can talk to itself and nothing else. The host's `eth0` isn't visible, and a port opened inside is not a port on the host.

To connect it, the host builds a veth pair, a virtual cable where whatever goes into one end comes out the other. One end stays on the host as `tdh<pid>` with address `10.77.N.1`. The other is created already inside the container's namespace as `eth0` (`ip link add ... peer name eth0 netns <pid>`) with address `10.77.N.2`. Creating the far end directly in the namespace avoids a name clash with the host's own `eth0`. With `--net=link` that is all there is: host and container can ping each other and nothing else, because the container has no route to anywhere beyond the subnet.

Two things needed new machinery.

The cable can only be built once the child exists, because the child's namespace is what one end moves into. But the child must not run the user's program until the cable is there. So the manager starts the child, which immediately blocks reading file descriptor 3, an inherited pipe. The manager builds the host side, then writes a small JSON message down the pipe: the root filesystem, the cgroup name and the network plan. That message is also what unblocks the child. If the manager gives up, it closes the pipe empty and the child exits at once. This replaced the earlier scheme of passing settings as command-line arguments.

The child then configures its own end after the root swap, with the container's busybox `ip`. The host's `ip` isn't available there, and the child needn't depend on it. Busybox's `ip` can't create a veth, but it can raise `lo` and address and route an existing one, which is all this needs.

Subnets come from the manager's process ID (`10.77.<pid mod 250 + 1>.0/24`). Two containers running at once collide if their IDs are 250 apart. A real runtime keeps a table of subnets in use.

### Step 7: reaching beyond the host

With only a link, the container's packets have no route out. `--net=nat` adds a default route through the host end and turns the host into a small router, which takes two things.

The kernel only forwards packets between interfaces when `net.ipv4.ip_forward` is 1. The manager sets it if it was off and puts it back afterwards.

Then there is the source address. A packet leaving the container is stamped `10.77.N.2`, an address no router outside this machine knows how to reply to. An iptables `MASQUERADE` rule in the `nat` table rewrites the source to the host's own address on the way out, remembers the connection, and rewrites the destination on the reply. This is the same NAT a home router does for every device in the house. The rule is added for this container's subnet and deleted on exit.

The proof used here is deliberately local: the test pings the host's default gateway from the container. With `--net=link` that fails with "Network is unreachable", and with `--net=nat` it succeeds with a TTL one lower than a direct ping would show, which means it went through the host. The test first checks that the host itself can ping the gateway, and skips if it can't, so the comparison means something. Nothing in the tests depends on reaching the internet.

`--net=nat` also writes `/etc/resolv.conf` inside the container from the host's resolvers, skipping loopback ones such as `127.0.0.53`, which would point at the container's own empty loopback. If none are left it uses `8.8.8.8`.

DNS works: `nslookup github.com` inside a `--net=nat` container returns a real address (and fails under `--net=link`), using the resolver copied from the host. The test skips if the host can't resolve the name itself. This sandbox answers NXDOMAIN for `example.com` even from the host, so that name is a bad choice here. Limits: hosts whose firewall drops forwarded packets by default (Docker's own rules, `ufw`) need extra `FORWARD` rules that this doesn't add. Teardown restores `ip_forward` to what it was, which is wrong if two NAT containers overlap. Cleanup of a run that dies halfway through network setup is covered only for the case where `ip` is missing.

The manager owns the cleanup, so it must not die before the container does. Found the hard way: piping a run into `head` closed the output early, SIGPIPE killed the manager, and a MASQUERADE rule plus `ip_forward=1` were left on the host. Now SIGINT, SIGTERM and SIGHUP stop the container (SIGKILL on it, so exit 137) and the normal cleanup runs, and SIGPIPE is ignored. `kill -9` on the manager itself can't be caught and still leaks; a real runtime would sweep stale `tdh*` interfaces and rules on startup, which this doesn't.

Try it: `./tiny-docker run --net=link sh -c 'ip addr; ip route'`, and from another terminal ping the container's `10.77.N.2`.
