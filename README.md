# tiny-docker

A container runtime built step by step from scratch, to learn what Docker actually does. The goal is learning, not a runtime anyone should use. A container turns out to be an ordinary Linux process that the kernel limits in what it can see (namespaces), what it can use (cgroups) and which files it has (its root filesystem). Each step adds one of those.

## Setup

Go 1.24 or newer, standard library only. Linux and root are needed from step 2 onward, since namespaces and cgroups are Linux kernel features. Without root, `run` fails to start and the tests skip themselves.

## Usage

```bash
cd projects/tiny-docker
go run . run <program> [args...]
```

Run the tests:

```bash
cd projects/tiny-docker
go test ./... -v
```

## Plan

1. Run a program as a child process and report how it ended. (done)
2. Give the child its own hostname with a UTS namespace. (done)
3. Give it its own process list: a PID namespace and a fresh `/proc`. (done)

Later steps are decided as we go. Rough direction: a swapped root filesystem, resource limits, then networking.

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
