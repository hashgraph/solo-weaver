// SPDX-License-Identifier: Apache-2.0

// Integration tests for cluster setup and teardown.
//
// Build Tag: cluster_setup
//
// These tests are NOT part of the standard `integration` test suite.
// They are executed in a specific order by the Taskfile `test:integration:verbose` task:
//
//   Phase 1: go test -tags='integration' ./internal/... ./pkg/... ./cmd/...
//            → Runs general integration tests (before cluster setup)
//
//   Phase 2: go test -tags='cluster_setup' -run '^Test_ClusterSetup$' ./internal/workflows/...
//            → Creates the Kubernetes cluster and leaves it running
//
//   Phase 3: go test -tags='require_cluster' -run '^TestWithCluster_' ./internal/...
//            → Runs tests that require a running cluster (kube client tests, helm tests)
//
//   Phase 4: go test -tags='cluster_setup' -run '^Test_ClusterTeardown$' ./internal/workflows/...
//            → Tears down the cluster
//
// Dependencies:
//   - Test_ClusterSetup: No dependencies, creates a fresh cluster
//   - Test_ClusterTeardown: Should run after all cluster-dependent tests complete
//
// Note: These tests modify system state (kubeadm, bind mounts, systemd services).
// They require root privileges and should only run in isolated VM environments.

//go:build cluster_setup

package workflows

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/automa-saga/automa"
	"github.com/hashgraph/solo-weaver/internal/testutil"
	"github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/models"
	osx "github.com/hashgraph/solo-weaver/pkg/os"
	"github.com/stretchr/testify/require"
)

// Test_ClusterSetup creates the cluster and leaves it running for other tests.
// This test is run first via -tags='cluster_setup' before other cluster-dependent tests.
func Test_ClusterSetup(t *testing.T) {
	testutil.Reset(t)

	installWf, err := InstallClusterWorkflow(false, nil, "", "").
		WithExecutionMode(automa.StopOnError).
		Build()
	require.NoError(t, err)

	report := installWf.Execute(context.Background())
	require.NotNil(t, report)
	require.NoError(t, report.Error)

	require.NoError(t, steps.PrintWorkflowReport(report, ""))
	require.Equal(t, automa.StatusSuccess, report.Status)
}

// Test_ClusterTeardown removes the cluster after all cluster-dependent tests have run.
// This test is run last via -tags='cluster_setup' -run 'Test_ClusterTeardown'.
func Test_ClusterTeardown(t *testing.T) {
	// A subtest, so a failed seed still lets the teardown run.
	t.Run("seed_dangling_daemon_unit", seedDanglingDaemonUnit)

	uninstallWf, err := UninstallClusterWorkflow().
		WithExecutionMode(automa.ContinueOnError).
		Build()
	require.NoError(t, err)

	report := uninstallWf.Execute(context.Background())
	require.NotNil(t, report)
	require.NoError(t, report.Error)

	require.NoError(t, steps.PrintWorkflowReport(report, ""))
	require.Equal(t, automa.StatusSuccess, report.Status)

	// Verify system is clean after uninstall
	t.Run("verify_cleanup", func(t *testing.T) {
		// Verify crio service is stopped
		testutil.AssertBashCommand(t, "systemctl is-active crio || true", "inactive\n")

		// Verify the daemon service is stopped and none of its unit links survive, dangling or not
		testutil.AssertBashCommand(t, "systemctl is-active solo-provisioner-daemon || true", "inactive\n")
		for _, unitPath := range []string{
			"/usr/lib/systemd/system/solo-provisioner-daemon.service",
			"/etc/systemd/system/solo-provisioner-daemon.service",
			"/etc/systemd/system/multi-user.target.wants/solo-provisioner-daemon.service",
		} {
			testutil.AssertBashCommand(t, "[ ! -L "+unitPath+" ] && [ ! -e "+unitPath+" ] && echo 'removed' || echo 'exists'", "removed\n")
		}

		// Verify kubernetes directories are not mounted
		testutil.AssertBashCommandFails(t, "mountpoint -q /etc/kubernetes")
		testutil.AssertBashCommandFails(t, "mountpoint -q /var/lib/kubelet")
		testutil.AssertBashCommandFails(t, "mountpoint -q /var/run/cilium")

		// Verify systemd service files are removed
		testutil.AssertBashCommand(t, "[ ! -f /usr/lib/systemd/system/crio.service ] && echo 'removed' || echo 'exists'", "removed\n")
		testutil.AssertBashCommand(t, "[ ! -d /usr/lib/systemd/system/kubelet.service.d ] && echo 'removed' || echo 'exists'", "removed\n")
		testutil.AssertBashCommand(t, "[ ! -f /usr/lib/systemd/system/kubelet.service ] && echo 'removed' || echo 'exists'", "removed\n")

		// Verify configuration directories are removed
		testutil.AssertBashCommand(t, "[ ! -d /etc/containers ] && echo 'removed' || echo 'exists'", "removed\n")
		testutil.AssertBashCommand(t, "[ ! -d /etc/crio ] && echo 'removed' || echo 'exists'", "removed\n")

		// Verify .kube directories are removed
		testutil.AssertBashCommand(t, "[ ! -d /root/.kube ] && echo 'removed' || echo 'exists'", "removed\n")
		testutil.AssertBashCommand(t, "[ ! -d /home/weaver/.kube ] && echo 'removed' || echo 'exists'", "removed\n")

		// Verify weaver directory cleanup (downloads, bin, and logs should be preserved)
		testutil.AssertBashCommand(t, "[ -d /opt/solo/weaver/downloads ] && echo 'preserved' || echo 'missing'", "preserved\n")
		testutil.AssertBashCommand(t, "[ -d /opt/solo/weaver/bin ] && echo 'preserved' || echo 'missing'", "preserved\n")
		testutil.AssertBashCommand(t, "[ -d /opt/solo/weaver/logs ] && echo 'preserved' || echo 'missing'", "preserved\n")

		// Verify that only the downloads, bin, and logs folders exist under /opt/solo/weaver,
		// besides the state folder, which is emptied but keeps the action history and the lock files
		testutil.AssertBashCommand(t, "ls -1 /opt/solo/weaver | grep -vx state | sort", "bin\ndownloads\nlogs\n")
		testutil.AssertBashCommand(t, "ls -A /opt/solo/weaver/state 2>/dev/null | grep -vx action_history.yaml | grep -v '\\.lock$' | wc -l | tr -d ' '", "0\n")
	})
}

// seedDanglingDaemonUnit leaves the daemon unit enabled with its file gone, as an
// earlier uninstall did, so the teardown has three dangling links to remove.
func seedDanglingDaemonUnit(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	p := models.Paths()
	require.NoError(t, os.MkdirAll(filepath.Dir(p.DaemonServiceSandboxPath), 0o755))
	require.NoError(t, os.WriteFile(p.DaemonServiceSandboxPath,
		[]byte("[Service]\nExecStart=/bin/true\n\n[Install]\nWantedBy=multi-user.target\n"), 0o644))
	_ = os.Remove(p.DaemonServiceSymlinkPath)
	require.NoError(t, os.Symlink(p.DaemonServiceSandboxPath, p.DaemonServiceSymlinkPath))
	require.NoError(t, osx.DaemonReload(ctx))
	require.NoError(t, osx.EnableService(ctx, "solo-provisioner-daemon"))
	for _, link := range []string{
		"/etc/systemd/system/solo-provisioner-daemon.service",
		"/etc/systemd/system/multi-user.target.wants/solo-provisioner-daemon.service",
	} {
		_, err := os.Lstat(link)
		require.NoError(t, err, "enable should create %s", link)
	}
	require.NoError(t, os.Remove(p.DaemonServiceSandboxPath))
	require.NoError(t, osx.DaemonReload(ctx))
}
