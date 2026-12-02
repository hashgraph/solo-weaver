// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/hashgraph/solo-weaver/pkg/software"
)

// These tests pin the time-of-use checksum guards wired into the kubeadm
// steps. They stub the package verifier so the failure paths return before any
// binary is executed, which is exactly the tampering-blocks-execution invariant
// the guards exist to enforce.

func TestInitializeCluster_FailsWhenKubeadmVerificationFails(t *testing.T) {
	stubAPIServer(t, assert.AnError) // no cluster answers: a fresh host
	noControlPlane(t)
	calls := stubVerifyExecutables(t, func(string) error { return assert.AnError })

	step, err := InitializeCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.Error(t, report.Error)
	assert.Equal(t, automa.StatusFailed, report.Status)
	require.ErrorIs(t, report.Error, assert.AnError)
	// kubeadm is verified before it runs; failing it must abort the init.
	assert.Equal(t, []string{"kubeadm"}, *calls)

	// An init that never ran leaves nothing in the rollback scope.
	rollback := step.Rollback(context.Background())
	require.NoError(t, rollback.Error)
	assert.Equal(t, automa.StatusSkipped, rollback.Status)
	assert.Equal(t, []string{"kubeadm"}, *calls, "kubeadm reset must not run after a failed init")
}

func TestInitializeCluster_RollbackFailsWhenKubeadmVerificationFails(t *testing.T) {
	calls := stubVerifyExecutables(t, func(string) error { return assert.AnError })

	step, err := InitializeCluster().Build()
	require.NoError(t, err)
	// A cluster this run initialized is in the rollback scope.
	step.State().Local().Set(InitializedByThisStep, true)

	report := step.Rollback(context.Background())
	require.Error(t, report.Error)
	assert.Equal(t, automa.StatusFailed, report.Status)
	require.ErrorIs(t, report.Error, assert.AnError)
	assert.Equal(t, []string{"kubeadm"}, *calls)
}

func TestResetCluster_FailsWhenKubeadmVerificationFails(t *testing.T) {
	// A kubeadm that fails its checksum must not run, and the uninstall must not
	// report a reset that never happened.
	stubVerifyExecutables(t, func(string) error {
		return software.NewChecksumError("/opt/solo/weaver/sandbox/bin/kubeadm", "sha512", "expected", "actual")
	})
	stubRecordedKubeadm(t, "")
	noControlPlane(t)
	scripts := stubKubeadm(t, nil)

	step, err := ResetCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.Error(t, report.Error)
	assert.Equal(t, automa.StatusFailed, report.Status)
	assert.Empty(t, *scripts, "kubeadm must not run")
	assert.True(t, errorx.IsOfType(report.Error, software.ChecksumError), "the checksum failure must stay visible: %v", report.Error)
	assert.Contains(t, report.Error.Error(), "Kubernetes reset was not run")

	reason, ok := errx.ReasonOf(report.Error)
	require.True(t, ok)
	assert.Equal(t, reasons.PreconditionNotMet, reason)
	hints, ok := errx.Hints(report.Error)
	require.True(t, ok)
	assert.NotEmpty(t, hints)
	assertCheckRefusesLikeTheStep(t, report.Error)
}

func TestResetCluster_FailsWhenKubeadmCannotBeRead(t *testing.T) {
	// Only a missing kubeadm may skip the reset; one that exists but cannot be
	// read is not proof it is gone.
	stubVerifyExecutables(t, func(string) error {
		return software.NewFileSystemError(assert.AnError)
	})

	step, err := ResetCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.Error(t, report.Error)
	assert.Equal(t, automa.StatusFailed, report.Status)
	// Not a checksum mismatch, so it must not be reported as one.
	assert.Contains(t, report.Error.Error(), "kubeadm could not be verified, so the Kubernetes reset was not run")
	assert.NotContains(t, report.Error.Error(), "does not match a known kubeadm release")

	reason, ok := errx.ReasonOf(report.Error)
	require.True(t, ok)
	assert.Equal(t, reasons.PreconditionNotMet, reason)
	hints, ok := errx.Hints(report.Error)
	require.True(t, ok)
	assert.Equal(t, []string{
		"Check that /opt/solo/weaver/sandbox/bin/kubeadm and /opt/solo/weaver/state/system.yaml are readable, " +
			"then re-run 'solo-provisioner kube cluster uninstall'",
	}, hints)
	assertCheckRefusesLikeTheStep(t, report.Error)
}

func TestResetCluster_RefusesWhenKubeadmIsAbsentButAControlPlaneIsOnHost(t *testing.T) {
	// Without kubeadm the reset cannot run; a control plane still on the host
	// means there is a cluster to reset, so the teardown must not go on.
	dir := leftoverControlPlane(t, "", "admin.conf", "manifests/etcd.yaml")
	stubVerifyExecutables(t, func(string) error {
		return software.NewFileNotFoundError("/opt/solo/weaver/sandbox/bin/kubeadm")
	})
	stubRecordedKubeadm(t, "")
	scripts := stubKubeadm(t, nil)

	step, err := ResetCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.Error(t, report.Error)
	assert.Equal(t, automa.StatusFailed, report.Status)
	assert.Empty(t, *scripts, "kubeadm must not run")
	assert.True(t, errorx.IsOfType(report.Error, software.FileNotFoundError), "the missing kubeadm must stay visible: %v", report.Error)
	assert.Contains(t, report.Error.Error(), "Kubernetes reset was not run")
	assert.Contains(t, report.Error.Error(), filepath.Join(dir, "admin.conf"))
	assert.Contains(t, report.Error.Error(), filepath.Join(dir, "manifests/etcd.yaml"))

	reason, ok := errx.ReasonOf(report.Error)
	require.True(t, ok)
	assert.Equal(t, reasons.PreconditionNotMet, reason)
	assertCheckRefusesLikeTheStep(t, report.Error)
}

func TestResetCluster_RefusalSaysHowToRestoreKubeadm(t *testing.T) {
	listed := listedKubeadmVersions(t)[0]
	stubRecordedKubeadm(t, "")

	tests := []struct {
		name        string
		version     string
		restoreHint string
	}{
		{
			name:    "control plane version in the catalog",
			version: listed,
			restoreHint: "Restore kubeadm " + listed + " with 'sudo curl -fL --create-dirs -o /opt/solo/weaver/sandbox/bin/kubeadm " +
				"https://dl.k8s.io/release/v" + listed + "/bin/linux/" + runtime.GOARCH + "/kubeadm && " +
				"sudo chmod 0755 /opt/solo/weaver/sandbox/bin/kubeadm', then re-run 'solo-provisioner kube cluster uninstall'",
		},
		{
			// Any kubeadm of a version this catalog does not list fails verification.
			name:    "control plane version not in the catalog",
			version: "9.99.0",
			restoreHint: "Re-run 'solo-provisioner kube cluster uninstall' with a solo-provisioner release whose catalog " +
				"lists kubeadm 9.99.0 (the one that installed it, or a later one)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := leftoverControlPlane(t, tt.version, "admin.conf", "manifests/kube-apiserver.yaml")
			stubVerifyExecutables(t, func(string) error {
				return software.NewFileNotFoundError("/opt/solo/weaver/sandbox/bin/kubeadm")
			})

			step, err := ResetCluster().Build()
			require.NoError(t, err)

			report := step.Execute(context.Background())
			require.Error(t, report.Error)
			hints, ok := errx.Hints(report.Error)
			require.True(t, ok)
			assert.Equal(t, []string{
				tt.restoreHint,
				"If the cluster is already gone ('sudo kubectl --kubeconfig /etc/kubernetes/admin.conf get --raw /readyz' fails " +
					"and 'sudo pgrep -x \"kube-apiserver|etcd|kube-controller|kube-scheduler\"' prints nothing), remove " +
					filepath.Join(dir, "admin.conf") + ", " + filepath.Join(dir, "manifests/kube-apiserver.yaml") +
					", then re-run 'solo-provisioner kube cluster uninstall'",
			}, hints)
		})
	}
}

func TestResetCluster_RefusesWhenKubeadmIsAbsentAndTheControlPlaneStillRuns(t *testing.T) {
	// A teardown that skipped the reset leaves no files, but the control
	// plane's containers keep running and hold 6443.
	noControlPlane(t)
	scripts := stubKubeadm(t, nil)
	stubControlPlaneProcesses(t, []string{"etcd (pid 790)", "kube-apiserver (pid 812)"}, nil)
	stubVerifyExecutables(t, func(string) error {
		return software.NewFileNotFoundError("/opt/solo/weaver/sandbox/bin/kubeadm")
	})
	stubRecordedKubeadm(t, "")

	step, err := ResetCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.Error(t, report.Error)
	assert.Equal(t, automa.StatusFailed, report.Status)
	assert.Empty(t, *scripts, "kubeadm must not run")
	assert.Contains(t, report.Error.Error(), "kubeadm is missing and a Kubernetes control plane is still on this host "+
		"(etcd (pid 790), kube-apiserver (pid 812)), so the Kubernetes reset was not run")

	reason, ok := errx.ReasonOf(report.Error)
	require.True(t, ok)
	assert.Equal(t, reasons.PreconditionNotMet, reason)
	hints, ok := errx.Hints(report.Error)
	require.True(t, ok)
	assert.Equal(t, []string{
		"Reboot the host to stop the control-plane processes left running, then re-run 'solo-provisioner kube cluster uninstall'",
		"If these processes are not this cluster's (another Kubernetes or etcd on this host: check them with 'ps -o pid,ppid,args -p <pid>'), " +
			"stop them, then re-run 'solo-provisioner kube cluster uninstall'",
	}, hints)
	assertCheckRefusesLikeTheStep(t, report.Error)
}

func TestResetCluster_RefusalWithFilesAndProcessesOnlySaysHowToRestoreKubeadm(t *testing.T) {
	// The escape hint's "the cluster is already gone" is false while its
	// processes run, and "remove" must never name a process.
	listed := listedKubeadmVersions(t)[0]
	dir := leftoverControlPlane(t, listed, "manifests/kube-apiserver.yaml")
	stubControlPlaneProcesses(t, []string{"kube-apiserver (pid 812)"}, nil)
	stubRecordedKubeadm(t, "")
	stubVerifyExecutables(t, func(string) error {
		return software.NewFileNotFoundError("/opt/solo/weaver/sandbox/bin/kubeadm")
	})

	_, err := planClusterReset()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "("+filepath.Join(dir, "manifests/kube-apiserver.yaml")+", kube-apiserver (pid 812))")
	hints, ok := errx.Hints(err)
	require.True(t, ok)
	assert.Equal(t, []string{
		"Restore kubeadm " + listed + " with 'sudo curl -fL --create-dirs -o /opt/solo/weaver/sandbox/bin/kubeadm " +
			"https://dl.k8s.io/release/v" + listed + "/bin/linux/" + runtime.GOARCH + "/kubeadm && " +
			"sudo chmod 0755 /opt/solo/weaver/sandbox/bin/kubeadm', then re-run 'solo-provisioner kube cluster uninstall'",
	}, hints)
}

func TestResetCluster_RefusesWhenTheProcessesCannotBeChecked(t *testing.T) {
	// A scan that cannot see the processes is not proof that none run.
	noControlPlane(t)
	scripts := stubKubeadm(t, nil)
	stubControlPlaneProcesses(t, nil, assert.AnError)
	stubVerifyExecutables(t, func(string) error {
		return software.NewFileNotFoundError("/opt/solo/weaver/sandbox/bin/kubeadm")
	})

	step, err := ResetCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.Error(t, report.Error)
	assert.Equal(t, automa.StatusFailed, report.Status)
	assert.Empty(t, *scripts, "kubeadm must not run")
	assert.Contains(t, report.Error.Error(), "could not check for running Kubernetes control-plane processes, so the Kubernetes reset was not run")
	assert.Contains(t, report.Error.Error(), assert.AnError.Error())

	reason, ok := errx.ReasonOf(report.Error)
	require.True(t, ok)
	assert.Equal(t, reasons.PreconditionNotMet, reason)
	hints, ok := errx.Hints(report.Error)
	require.True(t, ok)
	assert.Equal(t, []string{"Check that /proc is readable, then re-run this command"}, hints)
	assertCheckRefusesLikeTheStep(t, report.Error)
}

func TestResetCluster_RefusesWhenTheControlPlaneCannotBeChecked(t *testing.T) {
	// A Kubernetes config dir that cannot be read is not proof that no cluster
	// is left, so a missing kubeadm must not be skipped past it.
	notADir := filepath.Join(t.TempDir(), "kubernetes")
	require.NoError(t, os.WriteFile(notADir, []byte("not a directory"), 0o600))
	orig := kubernetesConfigDirs
	kubernetesConfigDirs = func() []string { return []string{notADir} }
	t.Cleanup(func() { kubernetesConfigDirs = orig })
	stubVerifyExecutables(t, func(string) error {
		return software.NewFileNotFoundError("/opt/solo/weaver/sandbox/bin/kubeadm")
	})

	step, err := ResetCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.Error(t, report.Error)
	assert.Equal(t, automa.StatusFailed, report.Status)
	assert.Contains(t, report.Error.Error(), "could not check for a Kubernetes control plane, so the Kubernetes reset was not run")

	reason, ok := errx.ReasonOf(report.Error)
	require.True(t, ok)
	assert.Equal(t, reasons.PreconditionNotMet, reason)
	hints, ok := errx.Hints(report.Error)
	require.True(t, ok)
	assert.Equal(t, []string{"Check that /etc/kubernetes is readable, then re-run this command"}, hints)
}

func TestResetCluster_SkipsResetWhenKubeadmIsAbsent(t *testing.T) {
	// An already-removed kubeadm on a host with no control plane leaves nothing
	// to reset; teardown goes on, and the run does not claim a reset.
	noControlPlane(t)
	stubVerifyExecutables(t, func(string) error {
		return software.NewFileNotFoundError("/opt/solo/weaver/sandbox/bin/kubeadm")
	})
	scripts := stubKubeadm(t, nil)

	step, err := ResetCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.NoError(t, report.Error)
	assert.Equal(t, automa.StatusSkipped, report.Status)
	assert.Equal(t, "kubeadm is absent and no control plane was found; nothing to reset", report.Detail)
	assert.Empty(t, *scripts, "there is no kubeadm to run")
	assert.NoError(t, CheckClusterResettable(), "a reset the step may skip is not a refusal")
}

func TestResetCluster_RunsKubeadmResetWhenKubeadmVerifies(t *testing.T) {
	stubVerifyExecutables(t, func(string) error { return nil })
	stubCRI(t, nil)
	scripts := stubKubeadm(t, nil)
	// A running control plane is what the reset stops through CRI-O.
	scans := 0
	runningControlPlane = func() ([]string, error) {
		scans++
		if len(*scripts) == 0 {
			return []string{"kube-apiserver (pid 812)"}, nil
		}
		return nil, nil
	}

	step, err := ResetCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.NoError(t, report.Error)
	assert.Equal(t, automa.StatusSuccess, report.Status)
	require.Len(t, *scripts, 1)
	assert.Contains(t, (*scripts)[0], "/opt/solo/weaver/sandbox/bin/kubeadm reset --force")
	assert.True(t, strings.HasPrefix((*scripts)[0], "mkdir -p /opt/solo/weaver/logs && "),
		"the log dir exists before the redirect: %s", (*scripts)[0])
	assert.True(t, strings.HasSuffix((*scripts)[0], " > /opt/solo/weaver/logs/kubeadm-reset.log 2>&1"),
		"kubeadm's output is kept for the operator: %s", (*scripts)[0])
	assert.Equal(t, 1, scans, "checked once, after the reset")
	assert.NoError(t, CheckClusterResettable(), "a reset the step may run is not a refusal")
}

func TestResetCluster_FailsWhenTheControlPlaneOutlivesTheReset(t *testing.T) {
	// A reset through a CRI-O that does not know the containers (restarted
	// after a teardown wiped its state, or hung) exits 0 and stops nothing.
	stubVerifyExecutables(t, func(string) error { return nil })
	stubCRI(t, nil)
	scripts := stubKubeadm(t, nil)
	stubControlPlaneProcesses(t, []string{"kube-apiserver (pid 812)", "etcd (pid 790)"}, nil)
	stubPostResetWait(t)

	step, err := ResetCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.Error(t, report.Error)
	assert.Equal(t, automa.StatusFailed, report.Status)
	require.Len(t, *scripts, 1, "the reset ran")
	assert.Contains(t, report.Error.Error(), "kubeadm reset finished but the control plane is still running "+
		"(kube-apiserver (pid 812), etcd (pid 790)), so the rest of the uninstall was not run")

	reason, ok := errx.ReasonOf(report.Error)
	require.True(t, ok)
	assert.Equal(t, reasons.PreconditionNotMet, reason)
	hints, ok := errx.Hints(report.Error)
	require.True(t, ok)
	assert.Equal(t, []string{
		"Read kubeadm's output in /opt/solo/weaver/logs/kubeadm-reset.log: it shows whether it failed to remove containers",
		"Reboot the host to stop the control-plane processes left running, then re-run 'solo-provisioner kube cluster uninstall'",
		"If these processes are not this cluster's (another Kubernetes or etcd on this host: check them with 'ps -o pid,ppid,args -p <pid>'), " +
			"stop them, then re-run 'solo-provisioner kube cluster uninstall'",
	}, hints)
	assert.NoError(t, CheckClusterResettable(), "only the reset's outcome shows it")
}

func TestResetCluster_WaitsForTheControlPlaneToExitAfterTheReset(t *testing.T) {
	// A killed process may still be listed for a moment after the reset.
	stubVerifyExecutables(t, func(string) error { return nil })
	stubCRI(t, nil)
	stubKubeadm(t, nil)
	scans := 0
	orig := runningControlPlane
	runningControlPlane = func() ([]string, error) {
		scans++
		if scans < 3 {
			return []string{"kube-apiserver (pid 812)"}, nil
		}
		return nil, nil
	}
	t.Cleanup(func() { runningControlPlane = orig })
	stubPostResetWait(t)

	step, err := ResetCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.NoError(t, report.Error)
	assert.Equal(t, automa.StatusSuccess, report.Status)
	assert.Equal(t, 3, scans)
}

func TestResetCluster_FailsWhenTheProcessesCannotBeCheckedAfterTheReset(t *testing.T) {
	stubVerifyExecutables(t, func(string) error { return nil })
	stubCRI(t, nil)
	stubKubeadm(t, nil)
	stubControlPlaneProcesses(t, nil, assert.AnError)

	step, err := ResetCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.Error(t, report.Error)
	assert.Equal(t, automa.StatusFailed, report.Status)
	assert.Contains(t, report.Error.Error(), "kubeadm reset finished but could not check for running Kubernetes "+
		"control-plane processes, so the rest of the uninstall was not run")
	assert.Contains(t, report.Error.Error(), assert.AnError.Error())

	reason, ok := errx.ReasonOf(report.Error)
	require.True(t, ok)
	assert.Equal(t, reasons.PreconditionNotMet, reason)
	hints, ok := errx.Hints(report.Error)
	require.True(t, ok)
	assert.Equal(t, []string{"Check that /proc is readable, then re-run this command"}, hints)
}

// stubPostResetWait makes the re-scan after a reset short.
func stubPostResetWait(t *testing.T) {
	t.Helper()
	origPoll, origWait := postResetPoll, postResetWait
	postResetPoll, postResetWait = time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { postResetPoll, postResetWait = origPoll, origWait })
}

func TestResetCluster_FailsWhenKubeadmResetFails(t *testing.T) {
	// A reset that ran and failed may have wiped etcd's data but left the
	// control plane running, so the teardown must not go on as if it worked.
	stubVerifyExecutables(t, func(string) error { return nil })
	failKubeadmReset(t)

	step, err := ResetCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.Error(t, report.Error)
	assert.Equal(t, automa.StatusFailed, report.Status)
	assert.True(t, errorx.IsOfType(report.Error, errorx.ExternalError), "a failed host command is external: %v", report.Error)
	assert.Contains(t, report.Error.Error(), "kubeadm reset failed, so the rest of the uninstall was not run")
	assert.Contains(t, report.Error.Error(), assert.AnError.Error(), "the command's error stays in the cause")

	reason, ok := errx.ReasonOf(report.Error)
	require.True(t, ok)
	assert.Equal(t, ReasonHostCommandFailed, reason)
	hints, ok := errx.Hints(report.Error)
	require.True(t, ok)
	assert.Equal(t, []string{
		"Read kubeadm's output in /opt/solo/weaver/logs/kubeadm-reset.log: it says what failed",
		"If it failed to unmount a path under /var/lib/kubelet, stop what holds it ('sudo fuser -vm <path>') or reboot the host, " +
			"then re-run 'solo-provisioner kube cluster uninstall'",
		"Fix what it reports, then re-run 'solo-provisioner kube cluster uninstall'",
	}, hints)
}

// assertCheckRefusesLikeTheStep: the uninstall's pre-check must refuse with
// exactly what reset-cluster would fail with, so the operator sees one error.
func assertCheckRefusesLikeTheStep(t *testing.T, stepErr error) {
	t.Helper()
	err := CheckClusterResettable()
	require.Error(t, err)
	assert.Equal(t, stepErr.Error(), err.Error())
	stepReason, _ := errx.ReasonOf(stepErr)
	reason, ok := errx.ReasonOf(err)
	require.True(t, ok)
	assert.Equal(t, stepReason, reason)
	stepHints, _ := errx.Hints(stepErr)
	hints, _ := errx.Hints(err)
	assert.Equal(t, stepHints, hints)
}

// Rollback scope: init-cluster resets a cluster only when this run initialized
// it. On a host that already has a cluster the step skips, and under
// --rollback-on-error its rollback must leave that cluster alone.

// stubKubeconfigCopies counts the full and missing-only kubeconfig copies.
func stubKubeconfigCopies(t *testing.T) (full, missingOnly *int) {
	t.Helper()
	full, missingOnly = new(int), new(int)
	origCopy, origRestore := configureKubeconfig, restoreMissingKubeconfigs
	configureKubeconfig = func() error { *full++; return nil }
	restoreMissingKubeconfigs = func() error { *missingOnly++; return nil }
	t.Cleanup(func() { configureKubeconfig, restoreMissingKubeconfigs = origCopy, origRestore })
	return full, missingOnly
}

func TestInitializeCluster_ExistingClusterIsSkippedAndNotRolledBack(t *testing.T) {
	probed := stubAPIServer(t, nil) // the API server answers: a cluster exists
	full, missingOnly := stubKubeconfigCopies(t)
	calls := stubVerifyExecutables(t, func(string) error {
		t.Fatal("no binary may be verified or run on an existing cluster")
		return nil
	})

	step, err := InitializeCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.NoError(t, report.Error)
	assert.Equal(t, automa.StatusSkipped, report.Status)
	assert.Equal(t, []string{"/etc/kubernetes/admin.conf"}, *probed)
	assert.Zero(t, *full, "an existing cluster's kubeconfigs are never overwritten")
	assert.Equal(t, 1, *missingOnly, "missing kubeconfigs are restored")

	rollback := step.Rollback(context.Background())
	require.NoError(t, rollback.Error)
	assert.Equal(t, automa.StatusSkipped, rollback.Status)
	assert.Empty(t, *calls, "kubeadm reset must not run for a cluster this run did not create")
}

// A failed restore of a missing kubeconfig fails the step: later steps need it.
func TestInitializeCluster_ExistingClusterKubeconfigRestoreFailureFails(t *testing.T) {
	stubAPIServer(t, nil)
	stubKubeconfigCopies(t)
	restoreMissingKubeconfigs = func() error { return assert.AnError }

	step, err := InitializeCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.Error(t, report.Error)
	assert.Equal(t, automa.StatusFailed, report.Status)
	reason, _ := errx.ReasonOf(report.Error)
	assert.Equal(t, reasons.PermissionDenied, reason)
}

// kubeadm init that fails preflight has written nothing, and whatever made it
// fail (a non-empty /var/lib/etcd, a running kubelet) is not this run's to reset.
func TestInitializeCluster_FailedPreflightIsNotReset(t *testing.T) {
	stubAPIServer(t, assert.AnError)
	noControlPlane(t)
	stubVerifyExecutables(t, func(string) error { return nil })
	scripts := stubKubeadm(t, nil)
	runBashScript = func(s []string, _ string) (string, error) {
		*scripts = append(*scripts, s...)
		if hasScript(s, "kubeadm init phase preflight") {
			return "", assert.AnError
		}
		return "", nil
	}

	step, err := InitializeCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.Error(t, report.Error)
	assert.Equal(t, automa.StatusFailed, report.Status)
	reason, _ := errx.ReasonOf(report.Error)
	assert.Equal(t, reasons.PreconditionNotMet, reason)
	assert.False(t, hasScript(*scripts, "kubeadm init --upload-certs"), "init must not run after a failed preflight")

	rollback := step.Rollback(context.Background())
	require.NoError(t, rollback.Error)
	assert.Equal(t, automa.StatusSkipped, rollback.Status)
	assert.False(t, hasScript(*scripts, "kubeadm reset"))
}

// stubKubeadm makes every kubeadm command succeed, records the scripts run,
// and makes the kubeconfig copy return copyErr.
func stubKubeadm(t *testing.T, copyErr error) *[]string {
	t.Helper()
	scripts := &[]string{}
	origRun, origCopy := runBashScript, configureKubeconfig
	runBashScript = func(s []string, _ string) (string, error) {
		*scripts = append(*scripts, s...)
		return "", nil
	}
	configureKubeconfig = func() error { return copyErr }
	t.Cleanup(func() { runBashScript, configureKubeconfig = origRun, origCopy })
	// A stubbed reset leaves no control-plane process running; tests that need
	// one stub the scan after this.
	stubControlPlaneProcesses(t, nil, nil)
	return scripts
}

func hasScript(scripts []string, fragment string) bool {
	for _, s := range scripts {
		if strings.Contains(s, fragment) {
			return true
		}
	}
	return false
}

func TestInitializeCluster_FreshInitIsRolledBackWithReset(t *testing.T) {
	stubAPIServer(t, assert.AnError) // no cluster answers: a fresh host
	noControlPlane(t)
	stubVerifyExecutables(t, func(string) error { return nil })
	scripts := stubKubeadm(t, nil)

	step, err := InitializeCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.NoError(t, report.Error)
	assert.Equal(t, automa.StatusSuccess, report.Status)
	assert.True(t, hasScript(*scripts, "kubeadm init phase preflight"), "preflight must run before init")
	assert.True(t, hasScript(*scripts, "kubeadm init --upload-certs"), "init must run on a fresh host")

	rollback := step.Rollback(context.Background())
	require.NoError(t, rollback.Error)
	assert.Equal(t, automa.StatusSuccess, rollback.Status)
	assert.True(t, hasScript(*scripts, "kubeadm reset --force"), "a cluster this run initialized is reset on rollback")
}

// The record is set as soon as kubeadm init succeeds: a failure in the
// kubeconfig copy still leaves a half-made cluster for rollback to reset.
func TestInitializeCluster_KubeconfigCopyFailureStillResets(t *testing.T) {
	stubAPIServer(t, assert.AnError)
	noControlPlane(t)
	stubVerifyExecutables(t, func(string) error { return nil })
	scripts := stubKubeadm(t, assert.AnError)

	step, err := InitializeCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.Error(t, report.Error)
	assert.Equal(t, automa.StatusFailed, report.Status)

	rollback := step.Rollback(context.Background())
	require.NoError(t, rollback.Error)
	assert.Equal(t, automa.StatusSuccess, rollback.Status)
	assert.True(t, hasScript(*scripts, "kubeadm reset --force"))
}

// End to end through the engine: under RollbackOnError a later failure drives
// init-cluster's rollback with the snapshot Execute left, and a skipped init
// stays skipped.
func TestInitializeCluster_ExistingClusterSurvivesWorkflowRollback(t *testing.T) {
	stubAPIServer(t, nil) // existing cluster
	stubKubeconfigCopies(t)
	calls := stubVerifyExecutables(t, func(string) error {
		t.Fatal("no binary may be verified or run on an existing cluster")
		return nil
	})
	failing := automa.NewStepBuilder().WithId("later-step-fails").
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			return automa.FailureReport(stp, automa.WithError(assert.AnError))
		})

	wf, err := automa.NewWorkflowBuilder().WithId("test-rollback-scope").
		WithExecutionMode(automa.RollbackOnError).
		Steps(InitializeCluster(), failing).
		Build()
	require.NoError(t, err)

	report := wf.Execute(context.Background())
	require.Error(t, report.Error)

	// automa attaches each step's rollback report to that step's own report.
	var initRollback *automa.Report
	for _, sr := range report.StepReports {
		if sr.Id == "init-cluster" {
			initRollback = sr.Rollback
		}
	}
	require.NotNil(t, initRollback, "init-cluster is in the rollback set even though it skipped")
	assert.Equal(t, automa.StatusSkipped, initRollback.Status)
	assert.Empty(t, *calls)
}

// kubeadm init that fails after preflight leaves a half-made control plane
// behind and does not clean it up, so a fresh host's failed init is this run's
// to reset.
func TestInitializeCluster_FailedFreshInitIsReset(t *testing.T) {
	stubAPIServer(t, assert.AnError)
	noControlPlane(t)
	stubVerifyExecutables(t, func(string) error { return nil })
	scripts := stubKubeadm(t, nil)
	runBashScript = func(s []string, _ string) (string, error) {
		*scripts = append(*scripts, s...)
		if hasScript(s, "kubeadm init --upload-certs") {
			return "", assert.AnError
		}
		return "", nil
	}

	step, err := InitializeCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.Error(t, report.Error)
	assert.Equal(t, automa.StatusFailed, report.Status)
	reason, _ := errx.ReasonOf(report.Error)
	assert.Equal(t, ReasonHostCommandFailed, reason)

	rollback := step.Rollback(context.Background())
	require.NoError(t, rollback.Error)
	assert.Equal(t, automa.StatusSuccess, rollback.Status)
	assert.True(t, hasScript(*scripts, "kubeadm reset --force"), "a failed init on a fresh host is reset")
}

// A control plane whose API server does not answer is never initialized over:
// the step fails before kubeadm runs and its rollback has nothing to reset.
func TestInitializeCluster_DeadControlPlaneIsNeitherInitializedNorReset(t *testing.T) {
	stubAPIServer(t, assert.AnError)
	leftoverControlPlane(t, "", "admin.conf", "manifests/etcd.yaml")
	calls := stubVerifyExecutables(t, func(string) error { return nil })
	scripts := stubKubeadm(t, nil)

	step, err := InitializeCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.Error(t, report.Error)
	assert.Equal(t, automa.StatusFailed, report.Status)
	reason, _ := errx.ReasonOf(report.Error)
	assert.Equal(t, reasons.PreconditionNotMet, reason)
	assert.Empty(t, *scripts, "kubeadm must not run over an existing control plane")

	rollback := step.Rollback(context.Background())
	require.NoError(t, rollback.Error)
	assert.Equal(t, automa.StatusSkipped, rollback.Status)
	assert.Empty(t, *calls)
}

func TestResetCluster_HintsNameTheKubeadmVersionVerificationEnforces(t *testing.T) {
	// A re-run verifies kubeadm against the recorded version when the catalog
	// lists it, and against any listed version otherwise, so a hint names the
	// recorded version, else the control plane's, and sends the operator to
	// another release when this catalog lists neither.
	listed := listedKubeadmVersions(t)
	recorded, manifest := listed[0], listed[1]
	const kubeadmPath = "/opt/solo/weaver/sandbox/bin/kubeadm"
	curl := func(v string) string {
		return "Restore kubeadm " + v + " with 'sudo curl -fL --create-dirs -o " + kubeadmPath + " " +
			"https://dl.k8s.io/release/v" + v + "/bin/linux/" + runtime.GOARCH + "/kubeadm && " +
			"sudo chmod 0755 " + kubeadmPath + "', then re-run 'solo-provisioner kube cluster uninstall'"
	}
	release := func(v string) string {
		return "Re-run 'solo-provisioner kube cluster uninstall' with a solo-provisioner release whose catalog " +
			"lists kubeadm " + v + " (the one that installed it, or a later one)"
	}
	replace := func(v string) string {
		return "Replace it with the official kubeadm " + v + " binary, then re-run 'solo-provisioner kube cluster uninstall'"
	}
	unknown := "Check '" + kubeadmPath + "': it does not match a known kubeadm release, so it was not run"
	missing := software.NewFileNotFoundError(kubeadmPath)
	tampered := software.NewChecksumError(kubeadmPath, "sha512", "expected", "actual")

	tests := []struct {
		name      string
		verifyErr error
		recorded  string
		manifest  string
		want      []string // hints before the escape hint
	}{
		{"missing, recorded listed", missing, recorded, manifest, []string{curl(recorded)}},
		{"missing, recorded listed, manifest unlisted", missing, recorded, "9.97.0", []string{curl(recorded)}},
		{"missing, recorded unlisted, manifest listed", missing, "9.98.0", manifest, []string{curl(manifest), release("9.98.0")}},
		{"missing, recorded and manifest unlisted", missing, "9.98.0", "9.97.0", []string{release("9.98.0")}},
		{"missing, nothing recorded, manifest unlisted", missing, "", "9.97.0", []string{release("9.97.0")}},
		{"missing, no version known", missing, "", "", []string{"Put the kubeadm of the solo-provisioner release that created " +
			"this cluster back at " + kubeadmPath + ", then re-run 'solo-provisioner kube cluster uninstall'"}},
		{"checksum, recorded listed", tampered, recorded, manifest, []string{
			"Check '" + kubeadmPath + "': it is not the recorded kubeadm " + recorded + ", so it was not run", replace(recorded)}},
		{"checksum, recorded unlisted", tampered, "9.98.0", manifest, []string{unknown, replace(manifest), release("9.98.0")}},
		{"checksum, nothing recorded, manifest listed", tampered, "", manifest, []string{unknown, replace(manifest)}},
		{"checksum, nothing recorded, manifest unlisted", tampered, "", "9.97.0", []string{unknown, release("9.97.0")}},
		{"checksum, no version known", tampered, "", "", []string{unknown,
			"Replace it with the official kubeadm binary for the installed Kubernetes version, then re-run 'solo-provisioner kube cluster uninstall'"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			leftoverControlPlane(t, tt.manifest, "admin.conf", "manifests/kube-apiserver.yaml")
			stubRecordedKubeadm(t, tt.recorded)
			stubVerifyExecutables(t, func(string) error { return tt.verifyErr })

			_, err := planClusterReset()
			require.Error(t, err)
			hints, ok := errx.Hints(err)
			require.True(t, ok)
			if tt.verifyErr == missing {
				require.NotEmpty(t, hints)
				hints = hints[:len(hints)-1] // drop the escape hint, pinned elsewhere
			}
			assert.Equal(t, tt.want, hints)
		})
	}
}

// listedKubeadmVersions returns the catalog's kubeadm versions, in a fixed order.
func listedKubeadmVersions(t *testing.T) []string {
	t.Helper()
	catalog, err := software.LoadInfrastructureCatalog()
	require.NoError(t, err)
	kubeadm, err := catalog.GetHostArtifact("kubeadm")
	require.NoError(t, err)
	var versions []string
	for v := range kubeadm.Versions {
		versions = append(versions, string(v))
	}
	sort.Strings(versions)
	require.GreaterOrEqual(t, len(versions), 2, "the test needs two listed kubeadm versions")
	return versions
}

// stubRecordedKubeadm makes kubeadm's recorded version read as version.
func stubRecordedKubeadm(t *testing.T, version string) {
	t.Helper()
	orig := readRecordedVersion
	readRecordedVersion = func(string) (string, error) { return version, nil }
	t.Cleanup(func() { readRecordedVersion = orig })
}

// TestAfterClusterReset_TearsDownOnlyAfterACompletedReset: the teardown after
// reset-cluster runs only when the reset ran or was rightly skipped, in every
// error mode, so --continue-on-error cannot tear down past a failed reset.
func TestAfterClusterReset_TearsDownOnlyAfterACompletedReset(t *testing.T) {
	const kubeadmPath = "/opt/solo/weaver/sandbox/bin/kubeadm"
	outcomes := map[string]struct {
		stage    func(t *testing.T)
		teardown bool
	}{
		"reset fails": {func(t *testing.T) {
			stubVerifyExecutables(t, func(string) error { return nil })
			failKubeadmReset(t)
		}, false},
		"reset refused": {func(t *testing.T) {
			stubVerifyExecutables(t, func(string) error {
				return software.NewChecksumError(kubeadmPath, "sha512", "expected", "actual")
			})
			stubRecordedKubeadm(t, "")
			noControlPlane(t)
			stubKubeadm(t, nil)
		}, false},
		"reset runs": {func(t *testing.T) {
			stubVerifyExecutables(t, func(string) error { return nil })
			stubCRI(t, nil)
			stubKubeadm(t, nil)
		}, true},
		"reset leaves the control plane running": {func(t *testing.T) {
			stubVerifyExecutables(t, func(string) error { return nil })
			stubCRI(t, nil)
			stubKubeadm(t, nil)
			stubControlPlaneProcesses(t, []string{"kube-apiserver (pid 812)"}, nil)
			stubPostResetWait(t)
		}, false},
		"reset skipped": {func(t *testing.T) {
			stubVerifyExecutables(t, func(string) error { return software.NewFileNotFoundError(kubeadmPath) })
			noControlPlane(t)
			stubKubeadm(t, nil)
		}, true},
	}
	for _, mode := range []automa.TypeMode{automa.StopOnError, automa.RollbackOnError, automa.ContinueOnError} {
		for name, o := range outcomes {
			t.Run(mode.String()+"/"+name, func(t *testing.T) {
				o.stage(t)
				ran := 0
				wf := buildUninstallWithTripwire(t, mode, &ran)

				report := wf.Execute(context.Background())
				assert.Equal(t, o.teardown, ran == 1, "teardown ran %d times", ran)
				if !o.teardown {
					// The operator sees the reset's error, never the gate's.
					reason, _ := errx.ReasonOf(FailureOf(report))
					assert.NotEqual(t, reasons.Internal, reason, "%v", FailureOf(report))
				}
				if !o.teardown && mode == automa.ContinueOnError {
					// The gate's own failure says the teardown was held back,
					// not that the code is wired wrong.
					gate := stepReport(report, "teardown-after-reset")
					require.NotNil(t, gate)
					reason, _ := errx.ReasonOf(gate.Error)
					assert.Equal(t, reasons.PreconditionNotMet, reason, "%v", gate.Error)
				}
			})
		}
	}
}

func TestAfterClusterReset_IgnoresAResetCompletedInAnEarlierRun(t *testing.T) {
	stubVerifyExecutables(t, func(string) error { return nil })
	stubCRI(t, nil)
	stubKubeadm(t, nil)
	ran := 0
	wf := buildUninstallWithTripwire(t, automa.ContinueOnError, &ran)
	wf.Execute(context.Background())
	require.Equal(t, 1, ran)

	failKubeadmReset(t)
	wf.Execute(context.Background())
	assert.Equal(t, 1, ran, "a reset that failed in this run must stop the teardown")
}

func TestAfterClusterReset_WithoutAResetStepIsAnInternalError(t *testing.T) {
	ran := 0
	tripwire := automa.NewStepBuilder().WithId("tripwire").WithExecute(
		func(_ context.Context, stp automa.Step) *automa.Report {
			ran++
			return automa.SuccessReport(stp)
		})
	wf, err := automa.NewWorkflowBuilder().WithId("uninstall").
		Steps(AfterClusterReset(tripwire)).
		WithExecutionMode(automa.ContinueOnError).WithRollbackMode(automa.ContinueOnError).
		Build()
	require.NoError(t, err)

	report := wf.Execute(context.Background())
	assert.Equal(t, 0, ran, "no reset ran, so no teardown")
	reason, _ := errx.ReasonOf(FailureOf(report))
	assert.Equal(t, reasons.Internal, reason, "a gate with no reset before it is a wiring bug: %v", FailureOf(report))
}

// stepReport finds the report of the step with id anywhere in report's tree.
func stepReport(report *automa.Report, id string) *automa.Report {
	if report == nil {
		return nil
	}
	if report.Id == id {
		return report
	}
	for _, r := range report.StepReports {
		if found := stepReport(r, id); found != nil {
			return found
		}
	}
	return nil
}

// buildUninstallWithTripwire builds reset-cluster followed by the gated
// teardown, whose only step counts its runs.
func buildUninstallWithTripwire(t *testing.T, mode automa.TypeMode, ran *int) automa.Step {
	t.Helper()
	tripwire := automa.NewStepBuilder().WithId("tripwire").WithExecute(
		func(_ context.Context, stp automa.Step) *automa.Report {
			*ran++
			return automa.SuccessReport(stp)
		})
	wf, err := automa.NewWorkflowBuilder().WithId("uninstall").
		Steps(ResetCluster(), AfterClusterReset(tripwire)).
		WithExecutionMode(mode).WithRollbackMode(automa.ContinueOnError).
		Build()
	require.NoError(t, err)
	return wf
}

// failKubeadmReset makes every kubeadm reset exit non-zero.
func failKubeadmReset(t *testing.T) {
	t.Helper()
	stubCRI(t, nil)
	stubKubeadm(t, nil)
	runBashScript = func(s []string, _ string) (string, error) {
		if hasScript(s, "kubeadm reset") {
			return "", assert.AnError
		}
		return "", nil
	}
}

func TestResetCluster_RefusesWhenCRIOIsDownAndAControlPlaneIsOnHost(t *testing.T) {
	// With CRI-O down, kubeadm reset exits 0 without stopping the control
	// plane's containers, so the reset must not run.
	dir := leftoverControlPlane(t, "", "admin.conf", "manifests/etcd.yaml")
	stubVerifyExecutables(t, func(string) error { return nil })
	stubCRI(t, assert.AnError)
	scripts := stubKubeadm(t, nil)

	step, err := ResetCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.Error(t, report.Error)
	assert.Equal(t, automa.StatusFailed, report.Status)
	assert.Empty(t, *scripts, "kubeadm must not run")
	assert.Contains(t, report.Error.Error(), assert.AnError.Error(), "the dial error says why CRI-O is unreachable")
	found := filepath.Join(dir, "admin.conf") + ", " + filepath.Join(dir, "manifests/etcd.yaml")
	assert.Contains(t, report.Error.Error(), "CRI-O is not reachable at /opt/solo/weaver/sandbox/var/run/crio/crio.sock "+
		"and a Kubernetes control plane is still on this host ("+found+"), so the Kubernetes reset was not run")

	reason, ok := errx.ReasonOf(report.Error)
	require.True(t, ok)
	assert.Equal(t, reasons.PreconditionNotMet, reason)
	hints, ok := errx.Hints(report.Error)
	require.True(t, ok)
	assert.Equal(t, []string{
		"Start CRI-O with 'sudo systemctl start crio', then re-run 'solo-provisioner kube cluster uninstall'",
		"If it does not start, check 'sudo systemctl status crio' and 'sudo journalctl -u crio'",
		"If CRI-O cannot be started, reboot the host to stop the containers it left, remove " + found +
			", then re-run 'solo-provisioner kube cluster uninstall'",
	}, hints)
	assertCheckRefusesLikeTheStep(t, report.Error)
}

func TestResetCluster_RefusesWhenCRIOIsDownAndTheControlPlaneStillRuns(t *testing.T) {
	noControlPlane(t)
	scripts := stubKubeadm(t, nil)
	stubControlPlaneProcesses(t, []string{"kube-apiserver (pid 812)"}, nil)
	stubVerifyExecutables(t, func(string) error { return nil })
	stubCRI(t, assert.AnError)

	step, err := ResetCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.Error(t, report.Error)
	assert.Empty(t, *scripts, "kubeadm must not run")
	assert.Contains(t, report.Error.Error(), "CRI-O is not reachable at /opt/solo/weaver/sandbox/var/run/crio/crio.sock "+
		"and a Kubernetes control plane is still on this host (kube-apiserver (pid 812)), so the Kubernetes reset was not run")
	hints, ok := errx.Hints(report.Error)
	require.True(t, ok)
	// The teardown that left these removed CRI-O's state, so a restarted CRI-O
	// would not know them and the reset would stop nothing.
	assert.Equal(t, []string{
		"Reboot the host to stop the control-plane processes left running, then re-run 'solo-provisioner kube cluster uninstall'",
		"If these processes are not this cluster's (another Kubernetes or etcd on this host: check them with 'ps -o pid,ppid,args -p <pid>'), " +
			"stop them, then re-run 'solo-provisioner kube cluster uninstall'",
	}, hints)
	assertCheckRefusesLikeTheStep(t, report.Error)
}

func TestResetCluster_RefusesWithCRIODownWhenTheProcessesCannotBeChecked(t *testing.T) {
	noControlPlane(t)
	scripts := stubKubeadm(t, nil)
	stubControlPlaneProcesses(t, nil, assert.AnError)
	stubVerifyExecutables(t, func(string) error { return nil })
	stubCRI(t, assert.AnError)

	step, err := ResetCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.Error(t, report.Error)
	assert.Empty(t, *scripts, "kubeadm must not run")
	assert.Contains(t, report.Error.Error(), "could not check for running Kubernetes control-plane processes, so the Kubernetes reset was not run")
	assert.Contains(t, report.Error.Error(), "CRI-O is not reachable at /opt/solo/weaver/sandbox/var/run/crio/crio.sock")
	reason, ok := errx.ReasonOf(report.Error)
	require.True(t, ok)
	assert.Equal(t, reasons.PreconditionNotMet, reason)
	hints, ok := errx.Hints(report.Error)
	require.True(t, ok)
	assert.Equal(t, []string{"Check that /proc is readable, then re-run this command"}, hints)
	assertCheckRefusesLikeTheStep(t, report.Error)
}

func TestResetCluster_RunsResetWithCRIODownWhenNoControlPlaneIsLeft(t *testing.T) {
	// An uninstall stopped after its reset left CRI-O stopped and nothing to
	// stop, so its re-run must still reset and tear down.
	noControlPlane(t)
	stubVerifyExecutables(t, func(string) error { return nil })
	stubCRI(t, assert.AnError)
	scripts := stubKubeadm(t, nil)

	step, err := ResetCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.NoError(t, report.Error)
	assert.Equal(t, automa.StatusSuccess, report.Status)
	require.Len(t, *scripts, 1)
	assert.NoError(t, CheckClusterResettable())
}

func TestResetCluster_RefusesWithCRIODownWhenTheControlPlaneCannotBeChecked(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "kubernetes")
	require.NoError(t, os.WriteFile(notADir, []byte("not a directory"), 0o600))
	orig := kubernetesConfigDirs
	kubernetesConfigDirs = func() []string { return []string{notADir} }
	t.Cleanup(func() { kubernetesConfigDirs = orig })
	stubVerifyExecutables(t, func(string) error { return nil })
	stubCRI(t, assert.AnError)
	scripts := stubKubeadm(t, nil)

	step, err := ResetCluster().Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.Error(t, report.Error)
	assert.Empty(t, *scripts, "kubeadm must not run")
	assert.Contains(t, report.Error.Error(), "could not check for a Kubernetes control plane, so the Kubernetes reset was not run")
	assert.Contains(t, report.Error.Error(), "CRI-O is not reachable at /opt/solo/weaver/sandbox/var/run/crio/crio.sock")
}

func TestCRIReachable_DialsTheUnixSocket(t *testing.T) {
	// t.TempDir paths can exceed the unix socket path limit on macOS.
	dir, err := os.MkdirTemp("/tmp", "cri")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "crio.sock")

	require.Error(t, criReachable(socket), "no socket: unreachable")

	l, err := net.Listen("unix", socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	assert.NoError(t, criReachable(socket), "a listening socket is reachable")
}

// stubCRI makes the CRI-O socket check answer err.
func stubCRI(t *testing.T, err error) {
	t.Helper()
	orig := criReachable
	criReachable = func(string) error { return err }
	t.Cleanup(func() { criReachable = orig })
}

func TestControlPlaneProcesses_FindsTheControlPlaneByProcessName(t *testing.T) {
	procDir := t.TempDir()
	fakeProcess(t, procDir, "1", "systemd")
	fakeProcess(t, procDir, "790", "etcd")
	fakeProcess(t, procDir, "801", "kube-controller") // the kernel cuts kube-controller-manager to 15 chars
	fakeProcess(t, procDir, "805", "kube-scheduler")
	fakeProcess(t, procDir, "812", "kube-apiserver")
	fakeProcess(t, procDir, "950", "etcdctl") // only the exact names count
	require.NoError(t, os.MkdirAll(filepath.Join(procDir, "sys"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(procDir, "uptime"), []byte("1.0 1.0\n"), 0o600))

	found, err := controlPlaneProcesses(procDir)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"etcd (pid 790)",
		"kube-controller-manager (pid 801)",
		"kube-scheduler (pid 805)",
		"kube-apiserver (pid 812)",
	}, found)
}

func TestControlPlaneProcesses_SkipsAProcessThatExitedDuringTheScan(t *testing.T) {
	procDir := t.TempDir()
	// Exited before its comm was read.
	require.NoError(t, os.MkdirAll(filepath.Join(procDir, "700"), 0o755))

	found, err := controlPlaneProcesses(procDir)
	require.NoError(t, err)
	assert.Empty(t, found)
}

func TestControlPlaneProcesses_FailsWhenProcessesCannotBeRead(t *testing.T) {
	// A scan that cannot see a process is not proof that none is running.
	t.Run("no proc dir", func(t *testing.T) {
		_, err := controlPlaneProcesses(filepath.Join(t.TempDir(), "proc"))
		require.Error(t, err)
	})
	t.Run("unreadable comm", func(t *testing.T) {
		procDir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(procDir, "812", "comm"), 0o755))
		_, err := controlPlaneProcesses(procDir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), filepath.Join(procDir, "812", "comm"))
	})
}

// stubControlPlaneProcesses makes the process scan answer procs and err.
func stubControlPlaneProcesses(t *testing.T, procs []string, err error) {
	t.Helper()
	orig := runningControlPlane
	runningControlPlane = func() ([]string, error) { return procs, err }
	t.Cleanup(func() { runningControlPlane = orig })
}

// fakeProcess writes the comm file of a process under procDir, as /proc
// shows it.
func fakeProcess(t *testing.T, procDir, pid, comm string) {
	t.Helper()
	dir := filepath.Join(procDir, pid)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "comm"), []byte(comm+"\n"), 0o600))
}
