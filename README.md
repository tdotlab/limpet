# tiny-docker

A container runtime built step by step from scratch, to learn what Docker actually does. The goal is learning, not a runtime anyone should use. A container turns out to be an ordinary Linux process that the kernel limits in what it can see (namespaces), what it can use (cgroups) and which files it has (its root filesystem). Each step adds one of those.

## Setup

Go 1.24 or newer, standard library only. Linux and root are needed from step 2 onward, since namespaces and cgroups are Linux kernel features. Step 1 runs on any Unix.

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

Later steps are decided as we go. Rough direction: private hostname and PID view, a swapped root filesystem, resource limits, then networking.

## Notes

### Step 1: a child process and its exit status

`run` starts the program, waits for it, and exits with the same status. The status line goes to stderr so it never mixes with the program's own output.

Go's `cmd.Run()` does the fork and exec for you, and the waiting. That is the same fork, exec, wait pattern as tiny-shell's step 3. Everything a container does later hangs off that child: the runtime sets up restrictions around it, then starts it.

The status follows the shell convention. A normal exit gives its own code, 0 to 255. A program killed by signal N gives 128+N, so `kill -9` shows 137. A program that can't be started at all, such as an unknown name, gives 127. Go reports the first two through `ExitError` and the last as a plain error, which is why `run` has three branches.

The child inherits stdin, stdout and stderr from tiny-docker, so it reads and writes the same terminal.
