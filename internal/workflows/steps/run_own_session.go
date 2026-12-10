// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/joomcode/errorx"

	"github.com/hashgraph/solo-weaver/pkg/reasons"
)

// runHopScript runs a hop's external command, such as kubeadm upgrade apply.
var runHopScript = runInOwnSession

// procDir is where running processes are read from.
var procDir = "/proc"

// runInOwnSession runs each script with bash in a session of its own and
// returns their combined output. A Ctrl-C on the terminal signals the whole
// foreground process group, so a command in the CLI's group dies before the
// CLI can let it finish; in its own session only the CLI gets the signal.
// Nothing stops such a command when the CLI dies, so a hop first checks with
// stillRunning that none is left.
func runInOwnSession(scripts []string, workDir string) (string, error) {
	if len(scripts) == 0 {
		return "", automa.StepExecutionError.New("no scripts provided")
	}
	var outputs bytes.Buffer
	for _, script := range scripts {
		c := exec.Command("bash", "-c", script)
		c.Dir = workDir
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		var out bytes.Buffer
		c.Stdout, c.Stderr = &out, &out
		if err := c.Run(); err != nil {
			return outputs.String(), automa.StepExecutionError.New("command failed: %s\nerror: %v", script, err)
		}
		outputs.Write(out.Bytes())
	}
	return outputs.String(), nil
}

// stillRunning fails when `binary subcommand` runs on the host, as one left by
// a stopped run can: a second one on top of it is not safe.
func stillRunning(binary, subcommand string) error {
	if binary == "" || subcommand == "" {
		return errorx.IllegalArgument.New("a binary and a subcommand are required")
	}
	pid, err := findProcess(binary, subcommand)
	if err != nil {
		return errx.Decorate(err, reasons.PreconditionNotMet,
			fmt.Sprintf("Check for a running '%s %s': pgrep -af '%s %s'", binary, subcommand, binary, subcommand))
	}
	if pid == 0 {
		return nil
	}
	return errx.Decorate(
		errorx.IllegalState.New("'%s %s' is still running as pid %d, most likely from a run that was stopped", binary, subcommand, pid),
		reasons.PreconditionNotMet,
		fmt.Sprintf("Wait until it ends ('ps -p %d' shows no process), then run the command again", pid))
}

// noHopCommandRunning fails while a hop's external command still runs.
func noHopCommandRunning() error {
	for _, c := range [][2]string{{"kubeadm", "upgrade"}, {"cilium", "upgrade"}} {
		if err := stillRunning(c[0], c[1]); err != nil {
			return err
		}
	}
	return nil
}

// findProcess returns the lowest pid whose command line runs binary with
// subcommand, directly or through sudo, or 0. A host without procDir has none.
func findProcess(binary, subcommand string) (int, error) {
	entries, err := os.ReadDir(procDir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, errorx.ExternalError.Wrap(err, "could not list the running processes")
	}
	var pids []int
	for _, e := range entries {
		if pid, err := strconv.Atoi(e.Name()); err == nil && pid > 0 {
			pids = append(pids, pid)
		}
	}
	sort.Ints(pids)
	for _, pid := range pids {
		// A process that ends while it is read is skipped.
		raw, err := os.ReadFile(filepath.Join(procDir, strconv.Itoa(pid), "cmdline"))
		if err != nil {
			continue
		}
		args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
		for i := 0; i+1 < len(args); i++ {
			if path.Base(args[i]) == binary && args[i+1] == subcommand {
				return pid, nil
			}
		}
	}
	return 0, nil
}
