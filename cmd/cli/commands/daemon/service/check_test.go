// SPDX-License-Identifier: Apache-2.0

//go:build !integration

package service

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/automa-saga/errx"
	"github.com/hashgraph/solo-weaver/internal/daemon"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// shapedBlockNodePaths returns paths whose daemon.yaml enables block-node with
// the traffic shaper, so block-node is an expected daemon component.
func shapedBlockNodePaths(t *testing.T) models.WeaverPaths {
	t.Helper()
	paths := models.WeaverPaths{DaemonConfigPath: filepath.Join(t.TempDir(), "daemon.yaml")}
	require.NoError(t, daemon.WriteDaemonConfig(paths.DaemonConfigPath, daemon.DaemonConfig{
		Components: daemon.DaemonComponents{BlockNode: &daemon.BlockNodeComponentConfig{
			Enabled:    true,
			Kubeconfig: "/opt/solo/weaver/config/daemon-bn.kubeconfig",
			Orbit:      "block-node",
			Monitors:   daemon.BlockNodeMonitors{TrafficShaper: true},
		}},
	}))
	return paths
}

func statusWith(names ...string) *daemon.StatusResponse {
	status := &daemon.StatusResponse{Components: map[string]daemon.ComponentStatus{}}
	for _, name := range names {
		status.Components[name] = daemon.ComponentStatus{}
	}
	return status
}

func TestExpectedComponentsError_AllRunningPasses(t *testing.T) {
	paths := shapedBlockNodePaths(t)

	assert.NoError(t, expectedComponentsError(paths, statusWith(daemon.ComponentNameNetwork, daemon.ComponentNameBlockNode)))
}

func TestExpectedComponentsError_SkippedComponentFails(t *testing.T) {
	paths := shapedBlockNodePaths(t)

	err := expectedComponentsError(paths, statusWith(daemon.ComponentNameNetwork))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "daemon is running without expected component(s): block-node")
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.PreconditionNotMet, reason)
}

func TestExpectedComponentsError_NoStatusFails(t *testing.T) {
	// /health answered, but /status did not: what the daemon runs is unknown.
	paths := shapedBlockNodePaths(t)

	err := expectedComponentsError(paths, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not return a readable /status")
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.ServiceOperationFailed, reason)
	hints, _ := errx.Hints(err)
	assert.Contains(t, hints, "Restart it: sudo systemctl restart solo-provisioner-daemon, "+
		"then re-run: sudo solo-provisioner daemon service check")
}

func TestExpectedComponentsError_DisabledBlockNodeIsNotExpected(t *testing.T) {
	// After block node uninstall the daemon keeps running with block-node
	// disabled; check must still pass there.
	paths := models.WeaverPaths{DaemonConfigPath: filepath.Join(t.TempDir(), "daemon.yaml")}
	require.NoError(t, daemon.WriteDaemonConfig(paths.DaemonConfigPath, daemon.DaemonConfig{
		Components: daemon.DaemonComponents{BlockNode: &daemon.BlockNodeComponentConfig{Enabled: false}},
	}))

	assert.NoError(t, expectedComponentsError(paths, statusWith(daemon.ComponentNameNetwork)))
}

func TestExpectedComponentsError_MalformedConfigFails(t *testing.T) {
	paths := models.WeaverPaths{DaemonConfigPath: filepath.Join(t.TempDir(), "daemon.yaml")}
	require.NoError(t, os.WriteFile(paths.DaemonConfigPath, []byte("components: ["), 0o600))

	err := expectedComponentsError(paths, statusWith(daemon.ComponentNameNetwork))

	require.Error(t, err)
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.PreconditionNotMet, reason)
}

func TestExpectedComponentsError_MissingConfigFails(t *testing.T) {
	paths := models.WeaverPaths{DaemonConfigPath: filepath.Join(t.TempDir(), "daemon.yaml")}

	err := expectedComponentsError(paths, statusWith(daemon.ComponentNameNetwork))

	require.Error(t, err)
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.FileMissing, reason)
	hints, _ := errx.Hints(err)
	assert.Contains(t, hints, "Check the daemon config: sudo ls -l "+paths.DaemonConfigPath)
	assert.Contains(t, hints, "Or recreate it: sudo solo-provisioner daemon service stop && "+
		"sudo solo-provisioner daemon service install (it asks for the components, or pass --components)")
}
