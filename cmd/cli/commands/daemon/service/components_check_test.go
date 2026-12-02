// SPDX-License-Identifier: Apache-2.0

//go:build !integration

package service

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/automa-saga/errx"
	daemon "github.com/hashgraph/solo-weaver/internal/daemon"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testCNKubeconfig = "/opt/solo/weaver/config/daemon-cn.kubeconfig"

// writeDaemonYAML writes cfg to a temp daemon.yaml and returns its path.
func writeDaemonYAML(t *testing.T, cfg daemon.DaemonConfig) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "daemon.yaml")
	require.NoError(t, daemon.WriteDaemonConfig(path, cfg))
	return path
}

func disabledBlockNode() *daemon.BlockNodeComponentConfig {
	return &daemon.BlockNodeComponentConfig{
		Enabled:    false,
		Orbit:      "block-node",
		Kubeconfig: "/opt/solo/weaver/config/daemon-bn.kubeconfig",
		Monitors:   daemon.BlockNodeMonitors{TrafficShaper: false},
	}
}

func enabledBlockNode() *daemon.BlockNodeComponentConfig {
	bn := disabledBlockNode()
	bn.Enabled, bn.Monitors.TrafficShaper = true, true
	return bn
}

func enabledConsensusNode() *daemon.ConsensusNodeComponentConfig {
	return &daemon.ConsensusNodeComponentConfig{
		Enabled:    true,
		NodeID:     "0",
		Orbit:      "solo",
		Kubeconfig: testCNKubeconfig,
		Monitors:   daemon.ConsensusNodeMonitors{Upgrade: true, Migration: true},
	}
}

// blockNodeHints are the hints for a block-node that would not be provisioned.
var blockNodeHints = []string{
	"For block-node, if the daemon is running, stop it first so the next command provisions block-node for it: " +
		"sudo solo-provisioner daemon service stop",
	"For block-node, if the block node is installed: sudo solo-provisioner block node reconfigure --profile=<profile> --traffic-shaping-enabled",
	"For block-node, if it is not: sudo solo-provisioner block node install --profile=<profile> --traffic-shaping-enabled",
	"For block-node, if you stopped the daemon and that command fails, start it again: sudo solo-provisioner daemon service start",
}

// problemNames runs componentProblems and returns "name (state)" per problem.
func problemNames(cfg daemon.DaemonConfig, requested string) []string {
	var got []string
	for _, p := range componentProblems("daemon.yaml", cfg, componentRequest{components: requested}) {
		got = append(got, p.name+" ("+p.state+")")
	}
	return got
}

func TestPrecheckRequestedComponents_DisabledBlockNodeFails(t *testing.T) {
	path := writeDaemonYAML(t, daemon.DaemonConfig{
		Components: daemon.DaemonComponents{BlockNode: disabledBlockNode()},
	})

	err := precheckRequestedComponents(path, componentRequest{components: "block-node"})

	require.Error(t, err)
	assert.True(t, errorx.IsOfType(err, errorx.IllegalState), "want IllegalState, got %v", err)
	reason, ok := errx.ReasonOf(err)
	require.True(t, ok)
	assert.Equal(t, reasons.PreconditionNotMet, reason)
	assert.Contains(t, err.Error(), "block-node (disabled)")
	assert.Contains(t, err.Error(), path)
	hints, _ := errx.Hints(err)
	assert.Equal(t, blockNodeHints, hints)
}

func TestComponentProblems_BlockNode(t *testing.T) {
	shaperOff := disabledBlockNode()
	shaperOff.Enabled = true

	tests := []struct {
		name      string
		bn        *daemon.BlockNodeComponentConfig
		requested string
		want      []string
	}{
		{"absent", nil, "block-node", []string{"block-node (absent)"}},
		{"disabled", disabledBlockNode(), "block-node", []string{"block-node (disabled)"}},
		{"enabled without traffic shaper", shaperOff, "block-node", []string{"block-node (traffic_shaper: false)"}},
		{"enabled", enabledBlockNode(), "block-node", nil},
		{"disabled but not requested", disabledBlockNode(), "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := daemon.DaemonConfig{Components: daemon.DaemonComponents{BlockNode: tt.bn}}
			assert.Equal(t, tt.want, problemNames(cfg, tt.requested))
		})
	}
}

func TestComponentProblems_ConsensusNode(t *testing.T) {
	disabled := enabledConsensusNode()
	disabled.Enabled = false
	noMonitors := enabledConsensusNode()
	noMonitors.Monitors = daemon.ConsensusNodeMonitors{}
	oneMonitor := enabledConsensusNode()
	oneMonitor.Monitors.Upgrade = false

	tests := []struct {
		name string
		cn   *daemon.ConsensusNodeComponentConfig
		want []string
	}{
		{"absent", nil, []string{"consensus-node (absent)"}},
		{"disabled", disabled, []string{"consensus-node (disabled)"}},
		{"enabled without monitors", noMonitors, []string{"consensus-node (no monitors)"}},
		{"enabled with one monitor", oneMonitor, nil},
		{"enabled", enabledConsensusNode(), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := daemon.DaemonConfig{Components: daemon.DaemonComponents{ConsensusNode: tt.cn, BlockNode: enabledBlockNode()}}
			assert.Equal(t, tt.want, problemNames(cfg, "consensus-node"))
		})
	}
}

func TestPrecheckRequestedComponents_LeavesUnreadableFileToResolve(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "absent.yaml")
	malformed := filepath.Join(dir, "malformed.yaml")
	require.NoError(t, os.WriteFile(malformed, []byte("components: [not, a, map\n"), 0o600))

	assert.NoError(t, precheckRequestedComponents(missing, componentRequest{components: "block-node"}))
	assert.NoError(t, precheckRequestedComponents(malformed, componentRequest{components: "block-node"}))
}

func TestPrecheckRequestedComponents_NamesEveryProblem(t *testing.T) {
	path := writeDaemonYAML(t, daemon.DaemonConfig{
		Components: daemon.DaemonComponents{BlockNode: disabledBlockNode()},
	})

	err := precheckRequestedComponents(path, componentRequest{
		components: "consensus-node,block-node", cnKubeconfig: testCNKubeconfig,
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "consensus-node (absent), block-node (disabled)")
	hints, _ := errx.Hints(err)
	for _, h := range hints {
		assert.NotContains(t, h, "uninstall", "no hint may remove the daemon config")
	}
}

func TestPrecheckRequestedComponents_ConsensusNodeHints(t *testing.T) {
	disabled := enabledConsensusNode()
	disabled.Enabled = false
	bnOnly := writeDaemonYAML(t, daemon.DaemonConfig{Components: daemon.DaemonComponents{BlockNode: enabledBlockNode()}})
	disabledCN := writeDaemonYAML(t, daemon.DaemonConfig{Components: daemon.DaemonComponents{ConsensusNode: disabled}})

	tests := []struct {
		name string
		path string
		want []string
	}{
		{"absent", bnOnly, []string{
			"For consensus-node, stop the daemon: sudo solo-provisioner daemon service stop",
			"For consensus-node, add components.consensus_node to " + bnOnly + " with enabled: true, node_id, orbit, " +
				"kubeconfig: " + testCNKubeconfig + ", and monitors.upgrade and monitors.migration: true",
			"For consensus-node, then: sudo solo-provisioner daemon service install --components=consensus-node (with any other flags you used)",
			"For consensus-node, if that install fails, remove components.consensus_node from " + bnOnly +
				" and start the daemon again: sudo solo-provisioner daemon service start",
		}},
		{"disabled", disabledCN, []string{
			"For consensus-node, stop the daemon: sudo solo-provisioner daemon service stop",
			"For consensus-node, set components.consensus_node.enabled: true, and monitors.upgrade or " +
				"monitors.migration: true, in " + disabledCN,
			"For consensus-node, then: sudo solo-provisioner daemon service install --components=consensus-node (with any other flags you used)",
			"For consensus-node, if that install fails, undo the edit in " + disabledCN +
				" and start the daemon again: sudo solo-provisioner daemon service start",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := precheckRequestedComponents(tt.path, componentRequest{
				components: "consensus-node", cnKubeconfig: testCNKubeconfig,
			})

			require.Error(t, err)
			hints, _ := errx.Hints(err)
			assert.Equal(t, tt.want, hints)
		})
	}
}

func TestPrecheckRequestedComponents_AbsentBlockNodeFailsLikeDisabled(t *testing.T) {
	cnOnly := writeDaemonYAML(t, daemon.DaemonConfig{Components: daemon.DaemonComponents{ConsensusNode: enabledConsensusNode()}})

	err := precheckRequestedComponents(cnOnly, componentRequest{components: "block-node"})

	require.Error(t, err)
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.PreconditionNotMet, reason)
	assert.Contains(t, err.Error(), "block-node (absent)")
	hints, _ := errx.Hints(err)
	assert.Equal(t, blockNodeHints, hints)
}

func TestPrecheckRequestedComponents_FromConfigSourceThatCannotBeReadFails(t *testing.T) {
	src := filepath.Join(t.TempDir(), "absent.yaml")

	err := precheckRequestedComponents(src, componentRequest{fromConfig: true})

	require.Error(t, err)
	assert.True(t, errorx.IsOfType(err, errorx.IllegalArgument), "want IllegalArgument, got %v", err)
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.FileMissing, reason)
	assert.Contains(t, err.Error(), "--from-config "+src+" cannot be read")
	hints, _ := errx.Hints(err)
	assert.Equal(t, []string{"Check that " + src + " exists and is readable: ls -la " + src +
		", then re-run the same command"}, hints)
}

func TestPrecheckRequestedComponents_FromConfigDirectoryFails(t *testing.T) {
	dir := t.TempDir()

	err := precheckRequestedComponents(dir, componentRequest{fromConfig: true})

	require.Error(t, err)
	assert.True(t, errorx.IsOfType(err, errorx.IllegalArgument), "want IllegalArgument, got %v", err)
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.InvalidArgument, reason)
	assert.Equal(t, 1, strings.Count(err.Error(), dir), "name the path once: %v", err)
	assert.Contains(t, err.Error(), "--from-config "+dir+" is a directory")
	hints, _ := errx.Hints(err)
	assert.Equal(t, []string{"Pass the path of a daemon config file, then re-run the same command"}, hints)
}

// pipeSource returns a /dev/fd path to a pipe holding data, and the read end.
func pipeSource(t *testing.T, data []byte) (string, *os.File) {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	_, err = w.Write(data)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return fmt.Sprintf("/dev/fd/%d", r.Fd()), r
}

func TestPrecheckRequestedComponents_PipedFromConfigIsNotRead(t *testing.T) {
	data, err := os.ReadFile(writeDaemonYAML(t, disabledBlockNodeConfig()))
	require.NoError(t, err)
	src, r := pipeSource(t, data)

	err = precheckRequestedComponents(src, componentRequest{components: "block-node", fromConfig: true})

	require.NoError(t, err)
	left, readErr := io.ReadAll(r)
	require.NoError(t, readErr)
	assert.Equal(t, string(data), string(left), "the pipe must still hold the whole source for the copy")
}

func TestPrecheckRequestedComponents_UnknownNamesFailFirst(t *testing.T) {
	disabledPath := writeDaemonYAML(t, daemon.DaemonConfig{
		Components: daemon.DaemonComponents{BlockNode: disabledBlockNode()},
	})
	missingPath := filepath.Join(t.TempDir(), "absent.yaml")

	for _, path := range []string{disabledPath, missingPath} {
		err := precheckRequestedComponents(path, componentRequest{components: "blok-node,block-node"})

		require.Error(t, err)
		assert.True(t, errorx.IsOfType(err, errorx.IllegalArgument), "want IllegalArgument, got %v", err)
		reason, _ := errx.ReasonOf(err)
		assert.Equal(t, reasons.InvalidArgument, reason)
		assert.Contains(t, err.Error(), "unknown --components blok-node")
		assert.NotContains(t, err.Error(), "block-node (disabled)")
		hints, _ := errx.Hints(err)
		assert.Equal(t, []string{"Re-run with known names only: sudo solo-provisioner daemon service install " +
			"--components=<one or more of consensus-node,block-node> (with any other flags you used)"}, hints)
	}
}
