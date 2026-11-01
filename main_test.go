package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// build compiles the program once per test and returns the binary path.
func build(t *testing.T) string {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("creating namespaces needs root")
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
		{"killed by signal", []string{"run", "sh", "-c", "kill -9 $$"}, 137, "killed by signal 9"},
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
