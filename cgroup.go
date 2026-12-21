package main

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// This file uses cgroup v1, where each resource has its own tree under
// /sys/fs/cgroup (memory/, pids/, ...). A cgroup is a folder: make one with
// mkdir, set a limit by writing a number into a file inside it, and put a
// process in it by writing the process's ID into its cgroup.procs file.
// Newer systems use cgroup v2 (one tree, different file names), which this
// does not handle.
const cgroupRoot = "/sys/fs/cgroup"

var cgroupControllers = []string{"memory", "pids"}

// limits are the resource caps for one container. Zero means no limit.
type limits struct {
	memoryBytes int64
	pids        int
}

func cgroupDir(controller, name string) string {
	return filepath.Join(cgroupRoot, controller, name)
}

// createCgroups makes the container's cgroup under each controller and writes
// the limits. It runs on the host, before the child starts.
func createCgroups(name string, l limits) error {
	for _, c := range cgroupControllers {
		if err := os.Mkdir(cgroupDir(c, name), 0o755); err != nil {
			return fmt.Errorf("cgroup %s: %w (this needs cgroup v1 and root)", c, err)
		}
	}
	if l.memoryBytes > 0 {
		if err := writeCgroup("memory", name, "memory.limit_in_bytes", strconv.FormatInt(l.memoryBytes, 10)); err != nil {
			return err
		}
	}
	if l.pids > 0 {
		if err := writeCgroup("pids", name, "pids.max", strconv.Itoa(l.pids)); err != nil {
			return err
		}
	}
	return nil
}

func writeCgroup(controller, name, file, value string) error {
	path := filepath.Join(cgroupDir(controller, name), file)
	if err := os.WriteFile(path, []byte(value), 0o644); err != nil {
		return fmt.Errorf("writing %q to %s: %w", value, path, err)
	}
	return nil
}

// joinCgroups moves the calling process into the container's cgroups. Writing
// 0 to cgroup.procs means "the process doing the writing", which avoids
// working out this process's ID as the host sees it. Children inherit their
// parent's cgroup, so everything the container starts is counted too.
func joinCgroups(name string) error {
	for _, c := range cgroupControllers {
		if err := writeCgroup(c, name, "cgroup.procs", "0"); err != nil {
			return err
		}
	}
	return nil
}

// memoryFailures is how many times the memory limit was hit. The kernel only
// removes a cgroup's folder once it is empty, so this is read before cleanup.
func memoryFailures(name string) int64 {
	b, err := os.ReadFile(filepath.Join(cgroupDir("memory", name), "memory.failcnt"))
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	return n
}

// removeCgroups deletes the folders. rmdir fails while any process is still
// inside, and the kernel can take a moment to finish tearing the container
// down, so retry briefly.
func removeCgroups(name string) {
	for _, c := range cgroupControllers {
		dir := cgroupDir(c, name)
		for i := 0; i < 20; i++ {
			if err := os.Remove(dir); err == nil || os.IsNotExist(err) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
}

// parseSize reads 64m, 512k, 1g or a plain number of bytes.
func parseSize(s string) (int64, error) {
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "k"):
		mult, s = 1<<10, strings.TrimSuffix(s, "k")
	case strings.HasSuffix(s, "m"):
		mult, s = 1<<20, strings.TrimSuffix(s, "m")
	case strings.HasSuffix(s, "g"):
		mult, s = 1<<30, strings.TrimSuffix(s, "g")
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("bad size %q (use something like 64m)", s)
	}
	// Past this the product wraps around, possibly to 0, which means no limit.
	if n > math.MaxInt64/mult {
		return 0, fmt.Errorf("bad size: %d times %d bytes is too big", n, mult)
	}
	return n * mult, nil
}
