// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashgraph/solo-weaver/pkg/config"
)

func TestRunInOwnSession_RunsOutsideTheCLIsProcessGroup(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out.log")
	require.NoError(t, runInOwnSession("echo $$; ps -o pgid= -p $$", out))

	ids := strings.Fields(readFile(t, out))
	require.Len(t, ids, 2)
	assert.Equal(t, ids[0], ids[1], "the script leads a process group of its own")
	assert.NotEqual(t, strconv.Itoa(syscall.Getpgrp()), ids[1], "a terminal's Ctrl-C does not reach it")
}

func TestRunInOwnSession_KeepsTheOutputInTheFile(t *testing.T) {
	out := filepath.Join(t.TempDir(), "logs", "out.log")
	require.NoError(t, os.MkdirAll(filepath.Dir(out), 0o755))
	require.NoError(t, os.WriteFile(out, []byte("an earlier run\n"), 0o644))

	require.NoError(t, runInOwnSession("echo to stdout; echo to stderr >&2", out))

	assert.Equal(t, "to stdout\nto stderr\n", readFile(t, out), "each run overwrites the file")
	info, err := os.Stat(out)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}

func TestRunInOwnSession_CreatesTheDirectory(t *testing.T) {
	out := filepath.Join(t.TempDir(), "logs", "out.log")
	require.NoError(t, runInOwnSession("echo hi", out))
	assert.Equal(t, "hi\n", readFile(t, out))
}

func TestRunInOwnSession_AFailureQuotesTheLastLines(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out.log")
	err := runInOwnSession("for i in $(seq 1 30); do echo line $i; done; echo 'bad version' >&2; exit 3", out)
	require.Error(t, err)

	msg := err.Error()
	assert.Contains(t, msg, "command failed: for i in")
	assert.Contains(t, msg, "exit status 3")
	assert.Contains(t, msg, "all of it is in "+out)
	assert.Contains(t, msg, "line 30\nbad version")
	assert.Contains(t, msg, "line 12\n")
	assert.NotContains(t, msg, "line 11\n", "only the last lines are quoted")
	assert.Contains(t, readFile(t, out), "line 1\n", "the file keeps all of it")
}

func TestRunInOwnSession_AFailureWithNoOutput(t *testing.T) {
	err := runInOwnSession("exit 1", filepath.Join(t.TempDir(), "out.log"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "(none)")
}

func TestRunInOwnSession_AFailureMasksSecrets(t *testing.T) {
	err := runInOwnSession("printf 'token %s.%s\\n' abcdef 0123456789abcdef; exit 1", filepath.Join(t.TempDir(), "out.log"))
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "abcdef.0123456789abcdef")
	assert.Contains(t, err.Error(), "token [redacted token]")
}

func TestRunInOwnSession_NoFileNoRun(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-dir")
	require.NoError(t, os.WriteFile(blocker, nil, 0o644))
	marker := filepath.Join(dir, "ran")

	err := runInOwnSession("touch "+marker, filepath.Join(blocker, "out.log"))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not create the directory")
	assert.NoFileExists(t, marker, "the command must not run without its output file")
}

func TestRunInOwnSession_RejectsEmptyInputs(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out.log")
	assert.ErrorContains(t, runInOwnSession("", out), "a script is required")
	assert.ErrorContains(t, runInOwnSession("  ", out), "a script is required")
	assert.ErrorContains(t, runInOwnSession("true", ""), "a file for the command's output is required")
	assert.NoFileExists(t, out)
}

// outliveEnv makes the test binary act as a CLI that starts a hop command and
// dies while the command still writes.
const outliveEnv = "SOLO_WEAVER_TEST_OUTLIVE_DIR"

func TestRunInOwnSession_TheCommandOutlivesTheCLI(t *testing.T) {
	if dir := os.Getenv(outliveEnv); dir != "" {
		script := "for i in $(seq 1 40); do echo line $i; echo err $i >&2; sleep 0.05; done; echo done > " + filepath.Join(dir, "marker")
		out := filepath.Join(dir, "out.log")
		go func() { _ = runInOwnSession(script, out) }()
		// Die once the command writes, so it is mid-run.
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if info, err := os.Stat(out); err == nil && info.Size() > 0 {
				os.Exit(0)
			}
		}
		os.Exit(3)
	}

	dir := t.TempDir()
	cli := exec.Command(os.Args[0], "-test.run=^TestRunInOwnSession_TheCommandOutlivesTheCLI$")
	cli.Env = append(os.Environ(), outliveEnv+"="+dir)
	require.NoError(t, cli.Run(), "the command wrote nothing within 10 s")

	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(dir, "marker"))
		return err == nil
	}, 10*time.Second, 50*time.Millisecond, "the command died with the CLI")
	assert.Contains(t, readFile(t, filepath.Join(dir, "out.log")), "err 40\n")
}

func TestRunInOwnSession_DoesNotFollowWhatIsAtThePath(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	require.NoError(t, os.WriteFile(victim, []byte("keep\n"), 0o644))
	for _, link := range []func(string, string) error{os.Symlink, os.Link} {
		out := filepath.Join(dir, "out.log")
		require.NoError(t, link(victim, out))

		require.NoError(t, runInOwnSession("echo hi", out))

		assert.Equal(t, "keep\n", readFile(t, victim), "the file the link names is untouched")
		assert.Equal(t, "hi\n", readFile(t, out))
		info, err := os.Lstat(out)
		require.NoError(t, err)
		assert.True(t, info.Mode().IsRegular())
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		require.NoError(t, os.Remove(out))
	}
}

func TestRunInOwnSession_RefusesALogsDirThatIsASymlink(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "elsewhere")
	require.NoError(t, os.Mkdir(real, 0o755))
	logs := filepath.Join(dir, "logs")
	require.NoError(t, os.Symlink(real, logs))
	marker := filepath.Join(dir, "ran")

	err := runInOwnSession("touch "+marker, filepath.Join(logs, "out.log"))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a symlink")
	assert.True(t, hopCommandDidNotStart(err))
	assert.NoFileExists(t, marker)
	assert.NoFileExists(t, filepath.Join(real, "out.log"))
}

func TestRunInOwnSession_RefusesALogsDirOfAnotherUser(t *testing.T) {
	dir := "/"
	if os.Geteuid() == 0 {
		dir = t.TempDir()
		require.NoError(t, os.Chown(dir, 65534, 65534))
	}
	out := filepath.Join(dir, "solo-weaver-test-out.log")
	marker := filepath.Join(t.TempDir(), "ran")

	err := runInOwnSession("touch "+marker, out)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "that runs the upgrade")
	assert.True(t, hopCommandDidNotStart(err))
	assert.NoFileExists(t, marker)
	assert.NoFileExists(t, out)
}

func TestRunInOwnSession_QuotesTheFileTheCommandWrote(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out.log")
	script := "echo written; rm " + out + "; echo decoy > " + out + "; exit 1"

	err := runInOwnSession(script, out)

	require.Error(t, err)
	msg := err.Error()
	assert.True(t, strings.HasSuffix(msg, ":\nwritten"), msg)
}

func TestRunInOwnSession_AFailureMasksAKeyWhoseLabelIsCutOff(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out.log")
	h := "0123456789abcdef"
	script := "echo 'Using certificate key:'; printf '%s%s%s%s\\n' " + strings.Repeat(h+" ", 4) + "; for i in $(seq 1 19); do echo line $i; done; exit 1"

	err := runInOwnSession(script, out)

	require.Error(t, err)
	assert.NotContains(t, err.Error(), strings.Repeat(h, 4))
	assert.Contains(t, err.Error(), "[redacted key]\nline 1\n")
}

func TestRunInOwnSession_BashThatDoesNotStartIsNotAFailedCommand(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	out := filepath.Join(t.TempDir(), "out.log")

	err := runInOwnSession("true", out)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not start the command")
	assert.True(t, hopCommandDidNotStart(err))
	assert.False(t, hopCommandDidNotStart(automa.StepExecutionError.New("command failed")))
	assert.False(t, hopCommandDidNotStart(nil))
}

func TestHopCommandNotStartedError_NamesWhatTheLogsDirMustBe(t *testing.T) {
	err := hopCommandNotStartedError(errorx.ExternalError.New("cause"), "/opt/solo/weaver/logs/out.log")

	hints, _ := errx.Hints(err)
	all := strings.Join(hints, "\n")
	assert.Contains(t, all, "The command did not run")
	assert.Contains(t, all, "/opt/solo/weaver/logs must be a directory owned by root, not a symlink")
	assert.Contains(t, all, "sudo chown root:"+config.WeaverGroupName()+" /opt/solo/weaver/logs")
}

func TestRunInOwnSession_AFailureMasksSecretsInTheScript(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out.log")
	token := "abcdef.0123456789abcdef"
	key := strings.Repeat("0123456789abcdef", 4)

	err := runInOwnSession("true --token "+token+" --certificate-key "+key+"; exit 1", out)

	require.Error(t, err)
	assert.NotContains(t, err.Error(), token)
	assert.NotContains(t, err.Error(), key)
	assert.Contains(t, err.Error(), "--token [redacted token] --certificate-key [redacted key]")
}

func TestReadTail(t *testing.T) {
	file := filepath.Join(t.TempDir(), "out.log")
	write := func(s string) { require.NoError(t, os.WriteFile(file, []byte(s), 0o600)) }
	tail := func(_ string, lines, maxBytes int) (string, error) {
		f, err := os.Open(file)
		require.NoError(t, err)
		defer func() { _ = f.Close() }()
		return readTail(f, lines, maxBytes)
	}

	write("a\nb\nc\n")
	got, err := tail(file, 2, 1024)
	require.NoError(t, err)
	assert.Equal(t, "b\nc", got)

	write("")
	got, err = tail(file, 2, 1024)
	require.NoError(t, err)
	assert.Empty(t, got)

	write(strings.Repeat("x", 100) + "\nshort\n")
	got, err = tail(file, 5, 20)
	require.NoError(t, err)
	assert.Equal(t, "short", got, "a line cut by the byte bound is dropped")

	write(strings.Repeat("y", 90) + " tail end")
	got, err = tail(file, 5, 20)
	require.NoError(t, err)
	assert.Equal(t, "...tail end", got, "a single line longer than the bound keeps its end, without the cut word")

	write(strings.Repeat("y", 90) + " tail end\n")
	got, err = tail(file, 5, 20)
	require.NoError(t, err)
	assert.Equal(t, "...tail end", got, "so does one that ends the file with a newline")

	write(strings.Repeat("z", 100))
	got, err = tail(file, 5, 20)
	require.NoError(t, err)
	assert.Equal(t, "...", got, "a cut line with no space keeps nothing")

	write("token abcdef.0123456789abcdef end")
	got, err = tail(file, 5, 18)
	require.NoError(t, err)
	assert.Equal(t, "...end", got, "a token cut by the bound is not quoted")

	write("\n\n\n")
	got, err = tail(file, 5, 20)
	require.NoError(t, err)
	assert.Empty(t, got)

	write("a\nbcd\n")
	got, err = tail(file, 5, 4)
	require.NoError(t, err)
	assert.Equal(t, "bcd", got, "a window that starts on a line boundary keeps its first line")

	write("x\n" + strings.Repeat("0123456789abcdef", 4) + "\n")
	got, err = tail(file, 5, 1024)
	require.NoError(t, err)
	assert.Equal(t, "x\n[redacted key]", got, "the tail is masked")

	_, err = readTail(nil, 2, 1024)
	assert.Error(t, err)
	_, err = tail(file, 0, 1024)
	assert.Error(t, err)
	_, err = tail(file, 2, -1)
	assert.Error(t, err)
}

func TestRedactSecrets(t *testing.T) {
	key := strings.Repeat("0123456789abcdef", 4)
	for _, tc := range []struct{ name, in, want string }{
		{"bootstrap token", "token: abcdef.0123456789abcdef", "token: [redacted token]"},
		{"certificate key", "--certificate-key " + key, "--certificate-key [redacted key]"},
		{"certificate key alone on a line", "[upload-certs] Using certificate key:\n" + key, "[upload-certs] Using certificate key:\n[redacted key]"},
		{"certificate key in YAML", "  certificateKey: " + key, "  certificateKey: [redacted key]"},
		{"certificate key in JSON", `{"certificateKey":"` + key + `"}`, `{"certificateKey":"[redacted key]"}`},
		{"certificate key flag with =", "--certificate-key=" + key, "--certificate-key=[redacted key]"},
		{"certificate key whose label is cut off", "  " + key + "\nnext", "  [redacted key]\nnext"},
		{"64 hex chars inside a line kept", "container " + key + " exited", "container " + key + " exited"},
		{"image digest kept", "image@sha256:" + key, "image@sha256:" + key},
		{"container id kept", "cri-o://" + key, "cri-o://" + key},
		{"PEM block", "a\n-----BEGIN RSA PRIVATE KEY-----\nMIIE\n-----END RSA PRIVATE KEY-----\nb", "a\n[redacted PEM block]\nb"},
		{"PEM block cut by the tail", "a\n-----BEGIN CERTIFICATE-----\nMIIE", "a\n[redacted PEM block]"},
		{"PEM block whose BEGIN is before the tail", "MIIE\nAbCd\n-----END PRIVATE KEY-----\nb", "[redacted PEM block]\nb"},
		{"plain kubeadm output", "[upgrade/version] You have chosen to change the cluster version to \"v1.34.13\"", "[upgrade/version] You have chosen to change the cluster version to \"v1.34.13\""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, redactSecrets(tc.in))
		})
	}
}

func readFile(t *testing.T, file string) string {
	t.Helper()
	b, err := os.ReadFile(file)
	require.NoError(t, err)
	return string(b)
}

// fakeProc points procDir at a directory with one cmdline per pid.
func fakeProc(t *testing.T, cmdlines map[int][]string) {
	t.Helper()
	dir := t.TempDir()
	for pid, args := range cmdlines {
		p := filepath.Join(dir, strconv.Itoa(pid))
		require.NoError(t, os.MkdirAll(p, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(p, "cmdline"), []byte(strings.Join(args, "\x00")+"\x00"), 0o644))
	}
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "self"), 0o755))
	orig := procDir
	procDir = dir
	t.Cleanup(func() { procDir = orig })
}

func TestStillRunning(t *testing.T) {
	apply := []string{"/opt/solo/weaver/sandbox/bin/kubeadm", "upgrade", "apply", "v1.34.13", "--yes"}
	viaSudo := append([]string{"sudo"}, apply...)
	viaBash := []string{"bash", "-c", strings.Join(viaSudo, " ")}
	upgradeApply := []string{"upgrade", "apply"}

	for _, tc := range []struct {
		name    string
		args    []string
		procs   map[int][]string
		wantPid int
	}{
		{"none", upgradeApply, map[int][]string{1: {"/sbin/init"}, 200: {"kubelet", "--config", "upgrade"}}, 0},
		{"kubeadm itself", upgradeApply, map[int][]string{1: {"/sbin/init"}, 4321: apply}, 4321},
		{"through sudo, lowest pid", upgradeApply, map[int][]string{4321: apply, 4320: viaSudo, 4319: viaBash}, 4320},
		{"upgrade plan", upgradeApply, map[int][]string{77: {"kubeadm", "upgrade", "plan"}}, 0},
		{"upgrade diff through sudo", upgradeApply, map[int][]string{77: {"sudo", "kubeadm", "upgrade", "diff", "v1.34.13"}}, 0},
		{"upgrade node", []string{"upgrade", "node"}, map[int][]string{78: {"/usr/bin/kubeadm", "upgrade", "node"}}, 78},
		{"upgrade node through sudo", []string{"upgrade", "node"}, map[int][]string{79: {"sudo", "kubeadm", "upgrade", "node"}}, 79},
		{"a command line shorter than the arguments", upgradeApply, map[int][]string{77: {"kubeadm", "upgrade"}, 78: {"kubeadm"}}, 0},
		{"another kubeadm subcommand", upgradeApply, map[int][]string{77: {"kubeadm", "config", "upgrade", "apply"}}, 0},
		{"another binary", upgradeApply, map[int][]string{77: {"/usr/bin/kubeadm-helper", "upgrade", "apply"}}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeProc(t, tc.procs)
			err := stillRunning("kubeadm", tc.args, "/logs/kubeadm-upgrade-apply.log")
			if tc.wantPid == 0 {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "'kubeadm "+strings.Join(tc.args, " ")+"' is still running as pid "+strconv.Itoa(tc.wantPid)+", left by a stopped run or started by hand")
			hints, _ := errx.Hints(err)
			assert.Contains(t, strings.Join(hints, "\n"), "ps -p "+strconv.Itoa(tc.wantPid))
			assert.Contains(t, strings.Join(hints, "\n"), "If a stopped run started it, follow its output: sudo tail -f /logs/kubeadm-upgrade-apply.log")
		})
	}

	t.Run("no output file names no file to follow", func(t *testing.T) {
		fakeProc(t, map[int][]string{78: {"kubeadm", "upgrade", "node"}})
		err := stillRunning("kubeadm", []string{"upgrade", "node"}, "")
		require.Error(t, err)
		hints, _ := errx.Hints(err)
		assert.NotContains(t, strings.Join(hints, "\n"), "tail -f")
	})
	t.Run("no proc dir", func(t *testing.T) {
		orig := procDir
		procDir = filepath.Join(t.TempDir(), "missing")
		t.Cleanup(func() { procDir = orig })
		require.NoError(t, stillRunning("kubeadm", upgradeApply, "/logs/out.log"))
	})
	t.Run("needs a binary and non-empty arguments", func(t *testing.T) {
		require.Error(t, stillRunning("", upgradeApply, "/logs/out.log"))
		require.Error(t, stillRunning("kubeadm", nil, "/logs/out.log"))
		require.Error(t, stillRunning("kubeadm", []string{"upgrade", ""}, "/logs/out.log"))
		_, err := findProcess("kubeadm", nil)
		require.Error(t, err)
	})
}

func TestNoHopCommandRunning(t *testing.T) {
	for _, tc := range []struct {
		name  string
		procs map[int][]string
		want  string
	}{
		{"none", map[int][]string{1: {"/sbin/init"}}, ""},
		{"kubeadm upgrade plan only reads", map[int][]string{77: {"sudo", "kubeadm", "upgrade", "plan"}}, ""},
		{"kubeadm upgrade apply", map[int][]string{77: {"kubeadm", "upgrade", "apply", "v1.34.13"}}, "'kubeadm upgrade apply' is still running as pid 77"},
		{"kubeadm upgrade node", map[int][]string{78: {"kubeadm", "upgrade", "node"}}, "'kubeadm upgrade node' is still running as pid 78"},
		{"cilium upgrade", map[int][]string{79: {"cilium", "upgrade", "--version", "1.20.2"}}, "'cilium upgrade' is still running as pid 79"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeProc(t, tc.procs)
			err := noHopCommandRunning()
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}
