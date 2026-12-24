// SPDX-License-Identifier: Apache-2.0

//go:build !integration

package service

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	godbus "github.com/godbus/dbus/v5"
	"github.com/hashgraph/solo-weaver/cmd/cli/commands/common"
	daemon "github.com/hashgraph/solo-weaver/internal/daemon"
	workflowsteps "github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const reRunHint = "once the cause is fixed, re-run sudo solo-provisioner daemon service install with the same flags"

// installFlags holds the install flag values a test sets; the rest stay empty.
type installFlags struct {
	components, bnOrbit, fromConfig string
	cnNodeID, cnOrbit, cnUpgradeDir string
}

// setInstallFlags sets every install flag global for one test and restores
// them, and the command's context, afterwards.
func setInstallFlags(t *testing.T, f installFlags) {
	t.Helper()
	prev := []string{flagComponents, flagCNNodeID, flagCNOrbit, flagCNUpgradeDir,
		flagBNOrbit, flagFromConfig, flagDaemonBin, flagDaemonChecksum}
	prevCtx := installCmd.Context()
	flagComponents, flagCNNodeID, flagCNOrbit, flagCNUpgradeDir = f.components, f.cnNodeID, f.cnOrbit, f.cnUpgradeDir
	flagBNOrbit, flagFromConfig, flagDaemonBin, flagDaemonChecksum = f.bnOrbit, f.fromConfig, "", ""
	t.Cleanup(func() {
		flagComponents, flagCNNodeID, flagCNOrbit, flagCNUpgradeDir = prev[0], prev[1], prev[2], prev[3]
		flagBNOrbit, flagFromConfig, flagDaemonBin, flagDaemonChecksum = prev[4], prev[5], prev[6], prev[7]
		installCmd.SetContext(prevCtx)
	})
}

// fakeServiceRunning makes install see the daemon service as running or not,
// and fails the test if install gets as far as running its workflow.
func fakeServiceRunning(t *testing.T, running bool) {
	t.Helper()
	prevRunning, prevRun := isServiceRunning, runInstallWorkflow
	isServiceRunning = func(context.Context, string) (bool, error) { return running, nil }
	runInstallWorkflow = func(context.Context, automa.Builder) error {
		t.Fatal("install must not reach its workflow in this test")
		return nil
	}
	t.Cleanup(func() { isServiceRunning, runInstallWorkflow = prevRunning, prevRun })
}

// workflowReturns makes the install workflow run during(), if set, and return err.
func workflowReturns(err error, during func()) {
	runInstallWorkflow = func(context.Context, automa.Builder) error {
		if during != nil {
			during()
		}
		return err
	}
}

// runInstall roots the Weaver paths at a temp dir, writes cfg as daemon.yaml
// there, runs the install command, and returns its error and the file's bytes
// before and after.
func runInstall(t *testing.T, cfg daemon.DaemonConfig) (err error, before, after []byte) {
	t.Helper()
	t.Cleanup(models.SetPaths(t.TempDir()))
	path := models.Paths().DaemonConfigPath
	require.NoError(t, daemon.WriteDaemonConfig(path, cfg))
	before, readErr := os.ReadFile(path)
	require.NoError(t, readErr)

	err = runInstallCmd()

	after, readErr = os.ReadFile(path)
	require.NoError(t, readErr)
	return err, before, after
}

// runInstallWithoutConfig runs the install command with no daemon.yaml.
func runInstallWithoutConfig(t *testing.T) error {
	t.Helper()
	t.Cleanup(models.SetPaths(t.TempDir()))
	return runInstallCmd()
}

func runInstallCmd() error {
	installCmd.SetContext(context.Background())
	return installCmd.RunE(installCmd, nil)
}

func disabledBlockNodeConfig() daemon.DaemonConfig {
	return daemon.DaemonConfig{Components: daemon.DaemonComponents{BlockNode: disabledBlockNode()}}
}

func enabledBlockNodeConfig() daemon.DaemonConfig {
	return daemon.DaemonConfig{Components: daemon.DaemonComponents{BlockNode: enabledBlockNode()}}
}

// resolveCase2 writes cfg as daemon.yaml under a temp Weaver home and resolves
// the install config against it, as install does when the file exists.
func resolveCase2(t *testing.T, cfg daemon.DaemonConfig) (daemon.DaemonConfig, models.WeaverPaths, error) {
	t.Helper()
	paths := *models.NewWeaverPaths(t.TempDir())
	require.NoError(t, daemon.WriteDaemonConfig(paths.DaemonConfigPath, cfg))
	got, err := resolveDaemonConfig(installCmd, nil, paths, common.RootFlags{})
	return got, paths, err
}

func TestInstall_DisabledComponentFailsBeforeRunningCheck(t *testing.T) {
	setInstallFlags(t, installFlags{components: "block-node"})
	fakeServiceRunning(t, true)

	err, _, _ := runInstall(t, disabledBlockNodeConfig())

	require.Error(t, err)
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.PreconditionNotMet, reason, "got %v", err)
}

func TestInstall_DisabledComponentLeavesDaemonYAMLUnchanged(t *testing.T) {
	// A different orbit makes any rewrite of daemon.yaml show in its bytes.
	setInstallFlags(t, installFlags{components: "block-node", bnOrbit: "other-orbit"})
	fakeServiceRunning(t, false)

	err, before, after := runInstall(t, disabledBlockNodeConfig())

	require.Error(t, err)
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.PreconditionNotMet, reason, "got %v", err)
	assert.Equal(t, string(before), string(after), "daemon.yaml must be unchanged")
}

func TestInstall_RunningServiceStillRefusedWhenComponentsAreFine(t *testing.T) {
	setInstallFlags(t, installFlags{components: "block-node"})
	fakeServiceRunning(t, true)

	err, _, _ := runInstall(t, enabledBlockNodeConfig())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "already running")
}

func TestInstall_FromConfigChecksTheSourceFile(t *testing.T) {
	src := writeDaemonYAML(t, disabledBlockNodeConfig())
	setInstallFlags(t, installFlags{components: "block-node", fromConfig: src})
	fakeServiceRunning(t, true)

	err, before, after := runInstall(t, enabledBlockNodeConfig())

	require.Error(t, err)
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.PreconditionNotMet, reason, "got %v", err)
	assert.Contains(t, err.Error(), src+": block-node (disabled)")
	hints, _ := errx.Hints(err)
	assert.Equal(t, []string{"Fix " + src + " so it enables every component named in --components, " +
		"or drop those names from --components, then re-run the same command"}, hints)
	assert.Equal(t, string(before), string(after), "daemon.yaml must not be replaced")
}

func TestInstall_FromConfigWithoutComponentsIsNotChecked(t *testing.T) {
	src := writeDaemonYAML(t, disabledBlockNodeConfig())
	setInstallFlags(t, installFlags{fromConfig: src})
	fakeServiceRunning(t, true)

	err, _, _ := runInstall(t, enabledBlockNodeConfig())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "already running")
}

func TestInstall_UnknownComponentFailsBeforeRunningCheckOnFreshInstall(t *testing.T) {
	setInstallFlags(t, installFlags{components: "block-node,blok-node"})
	fakeServiceRunning(t, true)

	err := runInstallWithoutConfig(t)

	require.Error(t, err)
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.InvalidArgument, reason, "got %v", err)
}

func TestInstall_FromConfigRejectsUnknownComponents(t *testing.T) {
	src := filepath.Join(t.TempDir(), "new-daemon.yaml")
	setInstallFlags(t, installFlags{components: "blok-node", fromConfig: src})
	fakeServiceRunning(t, true)

	err := runInstallWithoutConfig(t)

	require.Error(t, err)
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.InvalidArgument, reason, "got %v", err)
}

func TestInstall_AbsentBlockNodeLeavesDaemonYAMLUnchanged(t *testing.T) {
	// --bn-orbit does not make an absent block-node acceptable.
	setInstallFlags(t, installFlags{components: "block-node", bnOrbit: "bn-orbit"})
	fakeServiceRunning(t, false)

	err, before, after := runInstall(t, daemon.DaemonConfig{
		Components: daemon.DaemonComponents{ConsensusNode: enabledConsensusNode()},
	})

	require.Error(t, err)
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.PreconditionNotMet, reason, "got %v", err)
	assert.Contains(t, err.Error(), "block-node (absent)")
	assert.Equal(t, string(before), string(after), "daemon.yaml must be unchanged")
}

func TestInstall_FromConfigSourceThatCannotBeReadFailsBeforeRunningCheck(t *testing.T) {
	src := filepath.Join(t.TempDir(), "absent.yaml")
	setInstallFlags(t, installFlags{fromConfig: src})
	fakeServiceRunning(t, true)

	err, before, after := runInstall(t, enabledBlockNodeConfig())

	require.Error(t, err)
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.FileMissing, reason, "got %v", err)
	assert.Contains(t, err.Error(), "--from-config "+src+" cannot be read")
	assert.NotContains(t, err.Error(), "already running")
	assert.Equal(t, string(before), string(after), "daemon.yaml must be unchanged")
}

func TestInstall_PipedFromConfigIsCopiedWhole(t *testing.T) {
	data, err := os.ReadFile(writeDaemonYAML(t, enabledBlockNodeConfig()))
	require.NoError(t, err)
	src, _ := pipeSource(t, data)
	setInstallFlags(t, installFlags{components: "block-node", fromConfig: src})
	fakeServiceRunning(t, false)
	workflowReturns(nil, nil)

	err, _, after := runInstall(t, daemon.DaemonConfig{
		Components: daemon.DaemonComponents{ConsensusNode: enabledConsensusNode()},
	})

	require.NoError(t, err)
	assert.Equal(t, string(data), string(after), "daemon.yaml must be the piped source")
}

func TestResolveDaemonConfig_RefusesAbsentConsensusNodeEvenWithItsFlags(t *testing.T) {
	setInstallFlags(t, installFlags{components: "consensus-node", cnNodeID: "0", cnOrbit: "solo"})
	paths := *models.NewWeaverPaths(t.TempDir())
	require.NoError(t, daemon.WriteDaemonConfig(paths.DaemonConfigPath, enabledBlockNodeConfig()))
	before, err := os.ReadFile(paths.DaemonConfigPath)
	require.NoError(t, err)

	_, err = resolveDaemonConfig(installCmd, nil, paths, common.RootFlags{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "consensus-node (absent)")
	after, readErr := os.ReadFile(paths.DaemonConfigPath)
	require.NoError(t, readErr)
	assert.Equal(t, string(before), string(after), "daemon.yaml must be unchanged")
}

func TestInstall_ConfigWrittenAfterPrecheckIsCheckedAgain(t *testing.T) {
	setInstallFlags(t, installFlags{components: "consensus-node"})
	fakeServiceRunning(t, false)
	t.Cleanup(models.SetPaths(t.TempDir()))
	path := models.Paths().DaemonConfigPath
	// Another run writes a block-node-only daemon.yaml after the pre-check
	// found none, while install asks whether the service is running.
	isServiceRunning = func(context.Context, string) (bool, error) {
		require.NoError(t, daemon.WriteDaemonConfig(path, enabledBlockNodeConfig()))
		return false, nil
	}

	err := runInstallCmd()

	require.Error(t, err)
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.PreconditionNotMet, reason, "got %v", err)
	assert.Contains(t, err.Error(), "consensus-node (absent)")
}

func TestApplyFlagOverrides_SameValueIsNoChange(t *testing.T) {
	setInstallFlags(t, installFlags{bnOrbit: "block-node", cnOrbit: "solo"})
	cfg := daemon.DaemonConfig{Components: daemon.DaemonComponents{
		ConsensusNode: enabledConsensusNode(), BlockNode: enabledBlockNode(),
	}}

	assert.False(t, applyFlagOverrides(&cfg))

	flagBNOrbit = "other"
	assert.True(t, applyFlagOverrides(&cfg))
	assert.Equal(t, "other", cfg.Components.BlockNode.Orbit)
}

func TestInstall_WorkflowFailureAddsReRunHint(t *testing.T) {
	setInstallFlags(t, installFlags{components: "block-node"})
	fakeServiceRunning(t, false)
	workflowReturns(errx.Decorate(errorx.IllegalState.New(`namespaces "nope" not found`), reasons.PreconditionNotMet,
		"create the namespace"), nil)

	err, _, _ := runInstall(t, enabledBlockNodeConfig())

	require.Error(t, err)
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.PreconditionNotMet, reason, "the step's reason must be kept")
	hints, _ := errx.Hints(err)
	assert.Equal(t, []string{"create the namespace", reRunHint}, hints)
}

func TestInstall_WorkflowFailureAfterStartPointsAtCheck(t *testing.T) {
	setInstallFlags(t, installFlags{components: "block-node"})
	fakeServiceRunning(t, false)
	workflowReturns(errx.Decorate(errorx.IllegalState.New("daemon component prerequisites not met"),
		reasons.PreconditionNotMet, "re-run: solo-provisioner daemon service check"), func() {
		// The workflow started the service, then a later check failed.
		isServiceRunning = func(context.Context, string) (bool, error) { return true, nil }
	})

	err, _, _ := runInstall(t, enabledBlockNodeConfig())

	require.Error(t, err)
	hints, _ := errx.Hints(err)
	assert.Equal(t, []string{
		"re-run: solo-provisioner daemon service check",
		"the daemon is running with " + models.Paths().DaemonConfigPath +
			"; once the cause is fixed, run sudo solo-provisioner daemon service check. " +
			"To re-run install, stop the daemon first: sudo solo-provisioner daemon service stop",
	}, hints)
}

func TestInstall_WorkflowFailureKeepsAStringResolution(t *testing.T) {
	setInstallFlags(t, installFlags{components: "block-node"})
	fakeServiceRunning(t, false)
	workflowReturns(errorx.IllegalState.New("requires superuser privilege").
		WithProperty(models.ErrPropertyResolution, "Run the command with 'sudo' or as root user"), nil)

	err, _, _ := runInstall(t, enabledBlockNodeConfig())

	require.Error(t, err)
	hints, _ := errx.Hints(err)
	assert.Equal(t, []string{"Run the command with 'sudo' or as root user", reRunHint}, hints)
}

func TestInstall_WorkflowFailureKeepsHintsFromAWrappedCause(t *testing.T) {
	setInstallFlags(t, installFlags{components: "block-node"})
	fakeServiceRunning(t, false)
	inner := errx.Decorate(errorx.IllegalState.New("cannot write kubeconfig"), reasons.PreconditionNotMet,
		"check /opt/solo/weaver/config is writable")
	workflowReturns(errorx.InternalError.Wrap(inner, "step failed"), nil)

	err, _, _ := runInstall(t, enabledBlockNodeConfig())

	require.Error(t, err)
	hints, _ := errx.Hints(err)
	assert.Equal(t, []string{"check /opt/solo/weaver/config is writable", reRunHint}, hints)
}

func TestInstall_WorkflowFailureOfAPlainError(t *testing.T) {
	setInstallFlags(t, installFlags{components: "block-node"})
	fakeServiceRunning(t, false)
	workflowReturns(errors.New("connection refused"), nil)

	err, _, _ := runInstall(t, enabledBlockNodeConfig())

	require.Error(t, err)
	assert.True(t, errorx.IsOfType(err, errorx.ExternalError), "got %v", err)
	assert.Contains(t, err.Error(), "connection refused")
	hints, _ := errx.Hints(err)
	assert.Equal(t, []string{reRunHint}, hints)
}

func TestResolveDaemonConfig_MalformedFileHintKeepsOtherComponents(t *testing.T) {
	setInstallFlags(t, installFlags{components: "consensus-node"})
	paths := *models.NewWeaverPaths(t.TempDir())
	require.NoError(t, os.MkdirAll(filepath.Dir(paths.DaemonConfigPath), 0o755))
	// A hand-added consensus_node block without its orbit.
	require.NoError(t, os.WriteFile(paths.DaemonConfigPath, []byte(
		"schemaVersion: 1\ncomponents:\n  consensus_node:\n    enabled: true\n    node_id: \"0\"\n"+
			"    kubeconfig: /k\n  block_node:\n    enabled: true\n    orbit: block-node\n"+
			"    kubeconfig: /b\n    monitors:\n      traffic_shaper: true\n"), 0o644))

	_, err := resolveDaemonConfig(installCmd, nil, paths, common.RootFlags{})

	require.Error(t, err)
	hints := resolutionHints(err)
	require.NotEmpty(t, hints)
	assert.Contains(t, strings.Join(strings.Fields(hints[0]), " "), "fix what the error names in "+
		paths.DaemonConfigPath+", keeping the other components as they are, then re-run the same command")
	assert.Contains(t, hints[0], "sudo cp "+paths.DaemonConfigPath+" "+paths.DaemonConfigPath+".bak")
}

func TestInstall_FailureWithAnUnprovisionedConsensusNodeSaysToRemoveIt(t *testing.T) {
	setInstallFlags(t, installFlags{components: "consensus-node"})
	fakeServiceRunning(t, false)
	cn := enabledConsensusNode()
	cn.Kubeconfig = filepath.Join(t.TempDir(), "daemon-cn.kubeconfig") // never written
	workflowReturns(errorx.IllegalState.New(`namespaces "nope" not found`), func() {
		// The unit was installed by an earlier install.
		unit := models.Paths().DaemonServiceSandboxPath
		require.NoError(t, os.MkdirAll(filepath.Dir(unit), 0o755))
		require.NoError(t, os.WriteFile(unit, []byte("[Unit]\n"), 0o644))
	})

	err, _, _ := runInstall(t, daemon.DaemonConfig{Components: daemon.DaemonComponents{
		ConsensusNode: cn, BlockNode: enabledBlockNode(),
	}})

	require.Error(t, err)
	hints, _ := errx.Hints(err)
	assert.Equal(t, []string{
		"consensus-node has no kubeconfig yet (" + cn.Kubeconfig + "), so the daemon cannot start with " +
			models.Paths().DaemonConfigPath + "; to start it without consensus-node, set " +
			"components.consensus_node.enabled: false in that file (or remove the block), then: " +
			"sudo solo-provisioner daemon service start",
		reRunHint,
	}, hints)
}

func TestInstall_FailureWithOnlyAnUnprovisionedConsensusNodeJustSaysReRun(t *testing.T) {
	setInstallFlags(t, installFlags{components: "consensus-node"})
	fakeServiceRunning(t, false)
	workflowReturns(errorx.IllegalState.New("cluster unreachable"), nil)
	cn := enabledConsensusNode()
	cn.Kubeconfig = filepath.Join(t.TempDir(), "daemon-cn.kubeconfig") // never written

	err, _, _ := runInstall(t, daemon.DaemonConfig{Components: daemon.DaemonComponents{ConsensusNode: cn}})

	require.Error(t, err)
	hints, _ := errx.Hints(err)
	assert.Equal(t, []string{reRunHint}, hints, "removing the only component, or starting a unit "+
		"that was never installed, is not a fix")
}

func TestInstall_FromConfigMalformedSourceIsNotCopied(t *testing.T) {
	src := filepath.Join(t.TempDir(), "bad.yaml")
	require.NoError(t, os.WriteFile(src, []byte("components:\n  block_node:\n    enabled: true\n"+
		"    monitors:\n      traffic_shaper: true\n"), 0o644))
	setInstallFlags(t, installFlags{components: "block-node", fromConfig: src})
	fakeServiceRunning(t, false)

	err, before, after := runInstall(t, enabledBlockNodeConfig())

	require.Error(t, err)
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.InvalidArgument, reason, "got %v", err)
	hints, _ := errx.Hints(err)
	assert.Equal(t, []string{"Fix " + src + ", then re-run the same command"}, hints)
	assert.Equal(t, string(before), string(after), "daemon.yaml must not be replaced")
}

func TestInstall_FromConfigNamesTheSourceByItsAbsolutePath(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, daemon.WriteDaemonConfig(filepath.Join(dir, "daemon.yaml"), disabledBlockNodeConfig()))
	t.Chdir(dir)
	setInstallFlags(t, installFlags{components: "block-node", fromConfig: "daemon.yaml"})
	fakeServiceRunning(t, true)

	err, _, _ := runInstall(t, enabledBlockNodeConfig())

	require.Error(t, err)
	assert.Contains(t, err.Error(), filepath.Join(dir, "daemon.yaml")+": block-node (disabled)")
}

func TestInstall_FromConfigMalformedSourceIsNotCopiedWithoutComponents(t *testing.T) {
	src := filepath.Join(t.TempDir(), "bad.yaml")
	require.NoError(t, os.WriteFile(src, []byte("components: [not, a, map\n"), 0o644))
	setInstallFlags(t, installFlags{fromConfig: src})
	fakeServiceRunning(t, false)

	err, before, after := runInstall(t, enabledBlockNodeConfig())

	require.Error(t, err)
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.InvalidArgument, reason, "got %v", err)
	assert.Equal(t, string(before), string(after), "daemon.yaml must not be replaced")
}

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

func TestInstall_WorkflowFailureWhenTheDaemonStateIsUnknown(t *testing.T) {
	setInstallFlags(t, installFlags{components: "block-node"})
	fakeServiceRunning(t, false)
	workflowReturns(errors.New("connection refused"), nil)
	// Install's own check answers; the one after the failed workflow does not.
	calls := 0
	isServiceRunning = func(context.Context, string) (bool, error) {
		calls++
		if calls == 1 {
			return false, nil
		}
		return false, errorx.ExternalError.New("failed to connect to systemd")
	}

	err, _, _ := runInstall(t, enabledBlockNodeConfig())

	require.Error(t, err)
	hints, _ := errx.Hints(err)
	require.NotEmpty(t, hints)
	assert.Contains(t, hints[0], "could not tell whether the daemon is running")
	assert.Contains(t, hints[0], "sudo systemctl is-active solo-provisioner-daemon")
	assert.Contains(t, hints, reRunHint)
}

// Only a timeout means systemd is not answering. A request it refused carries
// no reason, so install asks again and gives the full hints.
func TestInstall_AsksSystemdAgainAfterARefusedRequest(t *testing.T) {
	setInstallFlags(t, installFlags{components: "block-node"})
	fakeServiceRunning(t, false)
	workflowReturns(errorx.ExternalError.Wrap(
		godbus.Error{Name: "org.freedesktop.systemd1.OnlyByDependency", Body: []interface{}{"refused by the test"}},
		"failed to start solo-provisioner-daemon"), nil)
	calls := 0
	isServiceRunning = func(context.Context, string) (bool, error) {
		calls++
		return false, nil
	}

	err, _, _ := runInstall(t, enabledBlockNodeConfig())

	require.Error(t, err)
	assert.Equal(t, 2, calls, "systemd answered, so asking again is safe")
	hints, _ := errx.Hints(err)
	assert.Contains(t, hints, reRunHint)
}

// The component check runs after the daemon started, so a /status it could
// not read leaves the daemon running, and install refuses to run over it.
func TestInstall_AnUnreadableStatusSaysToStopTheRunningDaemonFirst(t *testing.T) {
	setInstallFlags(t, installFlags{components: "block-node"})
	fakeServiceRunning(t, false)
	workflowReturns(workflowsteps.DaemonStatusUnreadableError(nil), nil)
	calls := 0
	isServiceRunning = func(context.Context, string) (bool, error) {
		calls++
		return calls > 1, nil
	}

	err, _, _ := runInstall(t, enabledBlockNodeConfig())

	require.Error(t, err)
	assert.Equal(t, 2, calls, "systemd answered; only the daemon's socket did not")
	hints, _ := errx.Hints(err)
	assert.Contains(t, strings.Join(hints, "\n"), "To re-run install, stop the daemon first")
	assert.NotContains(t, hints, reRunHint, "install refuses to run while the daemon runs")
}

func TestInstall_DoesNotAskSystemdAgainAfterAStepTimedOut(t *testing.T) {
	setInstallFlags(t, installFlags{components: "block-node"})
	fakeServiceRunning(t, false)
	workflowReturns(errx.Decorate(errorx.TimeoutElapsed.New("timed out waiting for systemd"),
		reasons.ServiceOperationFailed, "Check for a job still queued: sudo systemctl list-jobs"), nil)
	calls := 0
	isServiceRunning = func(context.Context, string) (bool, error) {
		calls++
		return false, nil
	}

	err, _, _ := runInstall(t, enabledBlockNodeConfig())

	require.Error(t, err)
	assert.Equal(t, 1, calls, "a timed-out step means systemd is not answering; asking again waits out another bound")
	hints, _ := errx.Hints(err)
	assert.Contains(t, hints, "Check for a job still queued: sudo systemctl list-jobs")
}
