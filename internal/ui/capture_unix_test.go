// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package ui

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// CaptureOutput rewires fd 1 and 2 of the whole process, and a bug in it can
// close them. Each case therefore runs in a child copy of the test binary
// whose fd 1 and 2 are temp files: a failure stays in the child, and the
// parent can check exactly what reached each file.
const (
	captureScenarioEnv = "SOLO_UI_CAPTURE_SCENARIO"
	captureResultEnv   = "SOLO_UI_CAPTURE_RESULT"
)

// TestCaptureHelperProcess is the child side. It does nothing in a normal run.
func TestCaptureHelperProcess(t *testing.T) {
	scenario := os.Getenv(captureScenarioEnv)
	if scenario == "" {
		return
	}
	problems := runCaptureScenario(scenario)
	result := "ok"
	if len(problems) > 0 {
		result = strings.Join(problems, "\n")
	}
	// The child's stdout may be the thing under test, so the verdict goes to
	// its own file, and the child exits before the test framework writes to fd 1.
	_ = os.WriteFile(os.Getenv(captureResultEnv), []byte(result), 0o600)
	os.Exit(0)
}

// runCaptureHelper runs one scenario in a child and returns what the child
// wrote to its stdout and stderr files.
func runCaptureHelper(t *testing.T, scenario string) (stdout, stderr string) {
	t.Helper()
	dir := t.TempDir()
	outPath := filepath.Join(dir, "stdout")
	errPath := filepath.Join(dir, "stderr")
	resultPath := filepath.Join(dir, "result")

	outFile, err := os.Create(outPath)
	require.NoError(t, err)
	defer outFile.Close()
	errFile, err := os.Create(errPath)
	require.NoError(t, err)
	defer errFile.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCaptureHelperProcess$")
	cmd.Env = append(os.Environ(), captureScenarioEnv+"="+scenario, captureResultEnv+"="+resultPath)
	cmd.Stdout = outFile
	cmd.Stderr = errFile
	runErr := cmd.Run()

	outBytes, _ := os.ReadFile(outPath)
	errBytes, _ := os.ReadFile(errPath)
	result, readErr := os.ReadFile(resultPath)
	require.NoError(t, runErr, "child failed\nstdout:\n%s\nstderr:\n%s", outBytes, errBytes)
	require.NoError(t, readErr, "child wrote no result\nstdout:\n%s\nstderr:\n%s", outBytes, errBytes)
	require.Equal(t, "ok", string(result), "scenario %q", scenario)
	return string(outBytes), string(errBytes)
}

func TestCaptureOutput_RepeatedCyclesSurviveGC(t *testing.T) {
	stdout, stderr := runCaptureHelper(t, "gc-cycles")
	assert.Contains(t, stdout, "stdout after cycle 1")
	assert.Contains(t, stdout, "stdout after cycle 2")
	assert.Contains(t, stdout, "orig in cycle 2")
	assert.Contains(t, stderr, "stderr after cycle 2")
}

func TestCaptureOutput_RedirectsAllWritersToPipe(t *testing.T) {
	stdout, stderr := runCaptureHelper(t, "routes")
	assert.Contains(t, stdout, "via orig")
	assert.Contains(t, stdout, "stdout after restore")
	assert.Contains(t, stderr, "stderr after restore")
	for _, captured := range []string{"via os.Stdout", "via os.Stderr", "via fd 1", "via fd 2"} {
		assert.NotContains(t, stdout, captured)
		assert.NotContains(t, stderr, captured)
	}
}

func TestCaptureOutput_CleanupTwiceIsSafe(t *testing.T) {
	stdout, _ := runCaptureHelper(t, "cleanup-twice")
	assert.Contains(t, stdout, "stdout after second cleanup")
}

func TestCaptureOutput_StdoutRedirectFails(t *testing.T) {
	stdout, stderr := runCaptureHelper(t, "dup2-fails-stdout")
	// The child's logger writes its console output to stdout.
	assert.Contains(t, stdout, "running without output capture")
	assert.Contains(t, stdout, "redirect fd 1")
	assert.Contains(t, stdout, "stdout after failed capture")
	assert.Contains(t, stderr, "stderr after failed capture")
}

func TestCaptureOutput_StderrRedirectFails(t *testing.T) {
	stdout, stderr := runCaptureHelper(t, "dup2-fails-stderr")
	assert.Contains(t, stdout, "running without output capture")
	assert.Contains(t, stdout, "redirect fd 2")
	assert.Contains(t, stdout, "stdout after failed capture")
	assert.Contains(t, stderr, "stderr after failed capture")
}

func TestCaptureOutput_RedirectAndUndoFail(t *testing.T) {
	// The error log goes to fd 1 while it is still on the pipe, so it is not checked here.
	stdout, _ := runCaptureHelper(t, "redirect-and-undo-fail")
	assert.Contains(t, stdout, "orig after failed undo")
	assert.Contains(t, stdout, "stdout after cleanup")
}

func TestCaptureOutput_StdoutRestoreFailsKeepsDraining(t *testing.T) {
	stdout, stderr := runCaptureHelper(t, "restore-fails-stdout")
	assert.NotContains(t, stdout, "stdout after failed restore")
	assert.Contains(t, stderr, "stderr after failed restore")
	assert.Contains(t, stderr, "Terminal output stopped")
}

func TestCaptureOutput_StderrRestoreFailsKeepsDraining(t *testing.T) {
	stdout, stderr := runCaptureHelper(t, "restore-fails-stderr")
	assert.Contains(t, stdout, "stdout after failed restore")
	assert.NotContains(t, stderr, "stderr after failed restore")
	assert.Contains(t, stderr, "Terminal output stopped")
}

// --- child side ---

type fdID struct{ dev, ino uint64 }

func identify(fd int) (fdID, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fdID{}, err
	}
	return fdID{dev: uint64(st.Dev), ino: st.Ino}, nil
}

// forceGC runs collections until pending finalizers have had a chance to run.
func forceGC() {
	for range 3 {
		runtime.GC()
		time.Sleep(20 * time.Millisecond)
	}
}

// nextFreeFd returns the lowest unused fd number; a change between two calls
// means an fd leaked or was closed.
func nextFreeFd() int {
	fd, err := unix.Dup(0)
	if err != nil {
		return -1
	}
	_ = unix.Close(fd)
	return fd
}

type checker struct{ problems []string }

func (c *checker) failf(format string, args ...any) {
	c.problems = append(c.problems, fmt.Sprintf(format, args...))
}

func (c *checker) sameStdio(stage string, want [2]fdID) {
	for i, fd := range []int{1, 2} {
		got, err := identify(fd)
		if err != nil {
			c.failf("%s: fstat fd %d: %v", stage, fd, err)
			continue
		}
		if got != want[i] {
			c.failf("%s: fd %d now points at another file", stage, fd)
		}
	}
}

func (c *checker) write(stage string, f *os.File, msg string) {
	if _, err := fmt.Fprintln(f, msg); err != nil {
		c.failf("%s: write %q: %v", stage, msg, err)
	}
}

// failDup2On makes the given dup2 calls (1-based) fail and returns a restore func.
func failDup2On(ns ...int) func() {
	orig := dup2
	calls := 0
	dup2 = func(oldfd, newfd int) error {
		calls++
		for _, n := range ns {
			if calls == n {
				return unix.EBADF
			}
		}
		return orig(oldfd, newfd)
	}
	return func() { dup2 = orig }
}

func runCaptureScenario(scenario string) []string {
	c := &checker{}
	var stdio [2]fdID
	for i, fd := range []int{1, 2} {
		id, err := identify(fd)
		if err != nil {
			return []string{fmt.Sprintf("fstat fd %d at start: %v", fd, err)}
		}
		stdio[i] = id
	}

	switch scenario {
	case "gc-cycles":
		for cycle := 1; cycle <= 2; cycle++ {
			stage := fmt.Sprintf("cycle %d", cycle)
			orig, cleanup := CaptureOutput()
			if id, err := identify(int(orig.Fd())); err != nil || id != stdio[0] {
				c.failf("%s: origStdout is not the original stdout (err=%v)", stage, err)
			} else if cycle == 2 {
				c.write(stage, orig, "orig in cycle 2")
			}
			cleanup()
			forceGC()
			c.sameStdio(stage, stdio)
			c.write(stage, os.Stdout, fmt.Sprintf("stdout after cycle %d", cycle))
			c.write(stage, os.Stderr, fmt.Sprintf("stderr after cycle %d", cycle))
		}

	case "routes":
		orig, cleanup := CaptureOutput()
		c.write("capture", os.Stdout, "via os.Stdout")
		c.write("capture", os.Stderr, "via os.Stderr")
		if _, err := unix.Write(1, []byte("via fd 1\n")); err != nil {
			c.failf("capture: raw write to fd 1: %v", err)
		}
		if _, err := unix.Write(2, []byte("via fd 2\n")); err != nil {
			c.failf("capture: raw write to fd 2: %v", err)
		}
		c.write("capture", orig, "via orig")
		cleanup()
		c.sameStdio("restore", stdio)
		c.write("restore", os.Stdout, "stdout after restore")
		c.write("restore", os.Stderr, "stderr after restore")

	case "cleanup-twice":
		_, cleanup := CaptureOutput()
		cleanup()
		// A file opened between the calls takes the lowest free fd, which is
		// where the saved stdout copy lived. A second restore must not touch it.
		f, err := os.CreateTemp("", "capture-cleanup-twice")
		if err != nil {
			return []string{fmt.Sprintf("create temp: %v", err)}
		}
		defer os.Remove(f.Name())
		defer f.Close()
		fileID, err := identify(int(f.Fd()))
		if err != nil {
			return []string{fmt.Sprintf("fstat temp: %v", err)}
		}
		cleanup()
		c.sameStdio("second cleanup", stdio)
		if id, err := identify(int(f.Fd())); err != nil || id != fileID {
			c.failf("second cleanup closed or replaced an unrelated fd (err=%v)", err)
		}
		c.write("second cleanup", os.Stdout, "stdout after second cleanup")

	case "dup2-fails-stdout", "dup2-fails-stderr":
		n := 1
		if scenario == "dup2-fails-stderr" {
			n = 2
		}
		restoreSeam := failDup2On(n)
		before := nextFreeFd()
		orig, cleanup := CaptureOutput()
		restoreSeam()
		if orig != os.Stdout {
			c.failf("failed capture: want the os.Stdout fallback")
		}
		c.sameStdio("failed capture", stdio)
		cleanup()
		c.sameStdio("no-op cleanup", stdio)
		if after := nextFreeFd(); after != before {
			c.failf("failed capture leaked fds: next free fd %d, was %d", after, before)
		}
		c.write("failed capture", os.Stdout, "stdout after failed capture")
		c.write("failed capture", os.Stderr, "stderr after failed capture")

	case "redirect-and-undo-fail":
		// Calls: redirect fd 1 (ok), redirect fd 2 (fails), undo fd 1 (fails), undo fd 2 (ok).
		restoreSeam := failDup2On(2, 3)
		orig, cleanup := CaptureOutput()
		restoreSeam()
		if orig == os.Stdout {
			c.failf("fd 1 is still on the pipe, so os.Stdout draws nothing; want the saved stdout")
		} else if id, err := identify(int(orig.Fd())); err != nil || id != stdio[0] {
			c.failf("origStdout is not the original stdout (err=%v)", err)
		} else {
			c.write("failed undo", orig, "orig after failed undo")
		}
		cleanup()
		c.sameStdio("cleanup after failed undo", stdio)
		c.write("cleanup after failed undo", os.Stdout, "stdout after cleanup")

	case "restore-fails-stdout", "restore-fails-stderr":
		stuck, restored := 1, 2
		if scenario == "restore-fails-stderr" {
			stuck, restored = 2, 1
		}
		_, cleanup := CaptureOutput()
		restoreSeam := failDup2On(stuck)
		cleanup()
		restoreSeam()
		cleanup = nil
		forceGC()
		if id, err := identify(restored); err != nil || id != stdio[restored-1] {
			c.failf("fd %d was not restored (err=%v)", restored, err)
		}
		// The stuck fd is still on the pipe. Its reader must stay open, even
		// after GC, or this write gets EPIPE and the runtime kills the process.
		c.write("restore failed", os.Stdout, "stdout after failed restore")
		c.write("restore failed", os.Stderr, "stderr after failed restore")

	default:
		c.failf("unknown scenario %q", scenario)
	}
	return c.problems
}
