// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/automa-saga/errx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunInOwnSession_RunsOutsideTheCLIsProcessGroup(t *testing.T) {
	out, err := runInOwnSession([]string{"echo $$; ps -o pgid= -p $$"}, "")
	require.NoError(t, err)

	ids := strings.Fields(out)
	require.Len(t, ids, 2)
	assert.Equal(t, ids[0], ids[1], "the script leads a process group of its own")
	assert.NotEqual(t, strconv.Itoa(syscall.Getpgrp()), ids[1], "a terminal's Ctrl-C does not reach it")
}

func TestRunInOwnSession_ReportsTheFailingScript(t *testing.T) {
	out, err := runInOwnSession([]string{"echo first", "exit 3", "echo never"}, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "command failed: exit 3")
	assert.Equal(t, "first\n", out)
}

func TestRunInOwnSession_UsesTheWorkDir(t *testing.T) {
	dir := t.TempDir()
	out, err := runInOwnSession([]string{"pwd -P"}, dir)
	require.NoError(t, err)
	want, err := os.Readlink(dir)
	if err != nil {
		want = dir
	}
	assert.Contains(t, strings.TrimSpace(out), strings.TrimPrefix(want, "/private"))
}

func TestRunInOwnSession_NeedsAScript(t *testing.T) {
	_, err := runInOwnSession(nil, "")
	require.Error(t, err)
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

	for _, tc := range []struct {
		name    string
		procs   map[int][]string
		wantPid int
	}{
		{"none", map[int][]string{1: {"/sbin/init"}, 200: {"kubelet", "--config", "upgrade"}}, 0},
		{"kubeadm itself", map[int][]string{1: {"/sbin/init"}, 4321: apply}, 4321},
		{"through sudo, lowest pid", map[int][]string{4321: apply, 4320: viaSudo, 4319: viaBash}, 4320},
		{"another kubeadm subcommand", map[int][]string{77: {"kubeadm", "config", "upgrade"}}, 0},
		{"another binary", map[int][]string{77: {"/usr/bin/kubeadm-helper", "upgrade"}}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeProc(t, tc.procs)
			err := stillRunning("kubeadm", "upgrade")
			if tc.wantPid == 0 {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "'kubeadm upgrade' is still running as pid "+strconv.Itoa(tc.wantPid))
			hints, _ := errx.Hints(err)
			assert.Contains(t, strings.Join(hints, "\n"), "ps -p "+strconv.Itoa(tc.wantPid))
		})
	}

	t.Run("no proc dir", func(t *testing.T) {
		orig := procDir
		procDir = filepath.Join(t.TempDir(), "missing")
		t.Cleanup(func() { procDir = orig })
		require.NoError(t, stillRunning("kubeadm", "upgrade"))
	})
	t.Run("needs a binary and a subcommand", func(t *testing.T) {
		require.Error(t, stillRunning("", "upgrade"))
		require.Error(t, stillRunning("kubeadm", ""))
	})
}
