// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	"github.com/joomcode/errorx"
	"golang.org/x/sys/unix"

	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
)

// runHopCommand runs a hop's external command, such as kubeadm upgrade apply.
var runHopCommand = runInOwnSession

// procDir is where running processes are read from.
var procDir = "/proc"

// The files in the logs dir that keep each hop command's output. Each run
// overwrites its file; the /proc guard keeps a second run off a file that a
// command left by a stopped run still writes.
const (
	kubeadmUpgradeOutput = "kubeadm-upgrade-apply.log"
	ciliumUpgradeOutput  = "cilium-upgrade.log"
)

// The output quoted in an error is bounded: the action history keeps it.
const (
	outputTailLines = 20
	outputTailBytes = 4 << 10
)

// Each output file must be the one its hop passes to runHopCommand, so a
// refusal names the file the running command writes.
var hopCommands = []struct{ binary, subcommand, output string }{
	{"kubeadm", "upgrade", kubeadmUpgradeOutput},
	{"cilium", "upgrade", ciliumUpgradeOutput},
}

func hopOutputPath(name string) string {
	return path.Join(models.Paths().LogsDir, name)
}

// runInOwnSession runs script with bash in a session of its own, its output
// going to outputFile. A Ctrl-C on the terminal signals the whole foreground
// process group, so a command in the CLI's group dies before the CLI can let
// it finish; in its own session only the CLI gets the signal. The output goes
// to a file, not a pipe: a pipe breaks when the CLI dies, and the command
// dies at its next write. Nothing else stops it then, so a hop first checks
// with stillRunning that none is left.
func runInOwnSession(script, outputFile string) error {
	if strings.TrimSpace(script) == "" {
		return errorx.IllegalArgument.New("a script is required")
	}
	if outputFile == "" {
		return errorx.IllegalArgument.New("a file for the command's output is required")
	}
	f, err := createOutputFile(outputFile)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	logx.As().Info().Str("output", outputFile).Msg("Running a hop command; its output goes to the file")
	c := exec.Command("bash", "-c", script)
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	c.Stdout, c.Stderr = f, f
	if err := c.Start(); err != nil {
		return errorx.ExternalError.Wrap(err, "could not start the command")
	}
	runErr := c.Wait()
	if runErr == nil {
		return nil
	}
	// The tail is read through f: the path can name another file by now.
	tail, err := readTail(f, outputTailLines, outputTailBytes)
	if err != nil {
		return automa.StepExecutionError.New("command failed: %s\nerror: %v\nits output is in %s, which could not be read: %v",
			script, runErr, outputFile, err)
	}
	if tail == "" {
		tail = "(none)"
	}
	return automa.StepExecutionError.New("command failed: %s\nerror: %v\nlast lines of its output (all of it is in %s):\n%s",
		script, runErr, outputFile, tail)
}

// createOutputFile creates file for root alone. The logs dir and its parent
// are writable by the weaver group, so the file is made through a handle on
// the dir, which must not be a symlink and must belong to the user that runs
// the upgrade. Whatever has the file's name is removed first, and the file is
// created exclusively: O_EXCL also refuses a symlink put there in between.
func createOutputFile(file string) (*os.File, error) {
	dir, name := filepath.Dir(file), filepath.Base(file)
	if err := os.MkdirAll(dir, models.DefaultDirOrExecPerm); err != nil {
		return nil, errorx.ExternalError.Wrap(err, "could not create the directory for %s", file)
	}
	dfd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, errorx.ExternalError.Wrap(err, "could not open %s as a directory that is not a symlink", dir)
	}
	defer func() { _ = unix.Close(dfd) }()
	var st unix.Stat_t
	if err := unix.Fstat(dfd, &st); err != nil {
		return nil, errorx.ExternalError.Wrap(err, "could not read the owner of %s", dir)
	}
	if euid := os.Geteuid(); int(st.Uid) != euid {
		return nil, errorx.ExternalError.New("%s belongs to uid %d, not to uid %d that runs the upgrade", dir, st.Uid, euid)
	}
	if err := unix.Unlinkat(dfd, name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return nil, errorx.ExternalError.Wrap(err, "could not remove the previous %s", file)
	}
	fd, err := unix.Openat(dfd, name, unix.O_CREAT|unix.O_EXCL|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, errorx.ExternalError.Wrap(err, "could not create %s for the command's output", file)
	}
	return os.NewFile(uintptr(fd), file), nil
}

// readTail returns up to the last lines of f, from no more than its last
// maxBytes, with secrets masked. Masking runs before the lines are cut, so a
// secret keeps the line that gives its context.
func readTail(f *os.File, lines, maxBytes int) (string, error) {
	if f == nil || lines <= 0 || maxBytes <= 0 {
		return "", errorx.IllegalArgument.New("a file and positive lines and maxBytes are required, got %d and %d", lines, maxBytes)
	}
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	start := max(info.Size()-int64(maxBytes), 0)
	// One byte more tells whether the window starts on a line boundary.
	from := max(start-1, 0)
	buf := make([]byte, info.Size()-from)
	if _, err := f.ReadAt(buf, from); err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	cut := false
	if start > 0 {
		cut = buf[0] != '\n'
		buf = buf[1:]
	}
	buf = bytes.TrimRight(buf, "\n")
	if cut {
		if i := bytes.IndexByte(buf, '\n'); i >= 0 {
			buf = buf[i+1:]
		} else if j := bytes.IndexAny(buf, " \t"); j >= 0 {
			// A single line keeps its end, without the cut first word: part
			// of a secret that masking would no longer recognize.
			buf = append([]byte("..."), buf[j+1:]...)
		} else {
			buf = []byte("...")
		}
	}
	if len(buf) == 0 {
		return "", nil
	}
	all := strings.Split(redactSecrets(string(buf)), "\n")
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	return strings.Join(all, "\n"), nil
}

var (
	pemBlock = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]+-----.*?(-----END [A-Z0-9 ]+-----|\z)`)
	// The tail can start inside a block, after its BEGIN line.
	pemBlockEnd    = regexp.MustCompile(`(?s)\A.*?-----END [A-Z0-9 ]+-----`)
	bootstrapToken = regexp.MustCompile(`\b[a-z0-9]{6}\.[a-z0-9]{16}\b`)
	// Flags, log lines, YAML (certificateKey: <key>) and JSON.
	certificateKey = regexp.MustCompile(`(?i)(certificate[-_ ]?key["']?\s*[:=]?\s*["']?)[0-9a-f]{64}\b`)
	// kubeadm prints a certificate key alone on the line after its label,
	// which the byte bound can cut off.
	keyAloneOnALine = regexp.MustCompile(`(?m)^([ \t]*)[0-9a-f]{64}[ \t]*$`)
)

// redactSecrets masks the secrets kubeadm can print, should one appear in
// output quoted into an error: PEM blocks, bootstrap tokens and certificate
// keys.
func redactSecrets(s string) string {
	s = pemBlock.ReplaceAllString(s, "[redacted PEM block]")
	s = pemBlockEnd.ReplaceAllString(s, "[redacted PEM block]")
	s = bootstrapToken.ReplaceAllString(s, "[redacted token]")
	s = certificateKey.ReplaceAllString(s, "${1}[redacted key]")
	return keyAloneOnALine.ReplaceAllString(s, "${1}[redacted key]")
}

// hopCommandNotStarted fails a hop whose command did not run: its output file
// could not be set up, or bash did not start. runInOwnSession reports a
// command that ran and failed as a StepExecutionError.
func hopCommandNotStarted(err error, output string) error {
	if errorx.IsOfType(err, automa.StepExecutionError) {
		return nil
	}
	return errx.Decorate(err, reasons.PreconditionNotMet,
		fmt.Sprintf("The command did not run. Fix the cause above (root must be able to create files in %s), then re-run the upgrade", path.Dir(output)))
}

// stillRunning fails when `binary subcommand` runs on the host, as one left by
// a stopped run can: a second one on top of it is not safe. Its output goes to
// outputFile.
func stillRunning(binary, subcommand, outputFile string) error {
	if binary == "" || subcommand == "" || outputFile == "" {
		return errorx.IllegalArgument.New("a binary, a subcommand and an output file are required")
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
		fmt.Sprintf("If a stopped run started it, follow its output: sudo tail -f %s", outputFile),
		fmt.Sprintf("Wait until it ends ('ps -p %d' shows no process), then run the command again", pid))
}

// noHopCommandRunning fails while a hop's external command still runs.
func noHopCommandRunning() error {
	for _, c := range hopCommands {
		if err := stillRunning(c.binary, c.subcommand, hopOutputPath(c.output)); err != nil {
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
