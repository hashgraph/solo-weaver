// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/automa-saga/errx"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// silentSystemBus points the system bus at a unix socket that accepts
// connections and never answers, so every systemd query blocks until its
// context ends.
func silentSystemBus(t *testing.T) {
	t.Helper()

	// t.TempDir() is too long for a unix socket path on macOS (104 bytes).
	dir, err := os.MkdirTemp("/tmp", "sw-dbus-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	sock := filepath.Join(dir, "bus")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		var held []net.Conn
		defer func() {
			for _, c := range held {
				_ = c.Close()
			}
		}()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			held = append(held, c)
		}
	}()

	// godbus reads the first on linux and the second on darwin.
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path="+sock)
	t.Setenv("DBUS_LAUNCHD_SESSION_BUS_SOCKET", sock)
}

func TestInstall_RefusesWhenTheDaemonStateCannotBeRead(t *testing.T) {
	// If the guard ever let this through, keep the run away from the host's daemon config.
	t.Cleanup(models.SetPaths(t.TempDir()))
	silentSystemBus(t)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	installCmd.SetContext(ctx)
	t.Cleanup(func() { installCmd.SetContext(context.Background()) })

	err := installCmd.RunE(installCmd, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not determine whether solo-provisioner-daemon is running")
	reason, ok := errx.ReasonOf(err)
	require.True(t, ok, "the refusal carries a reason")
	assert.Equal(t, reasons.ServiceOperationFailed, reason)
	hints, ok := errx.Hints(err)
	require.True(t, ok, "the refusal carries hints")
	assert.Equal(t, []string{
		"Check the daemon: sudo systemctl is-active solo-provisioner-daemon",
		"Check for a job still queued: sudo systemctl list-jobs",
	}, hints)
}
