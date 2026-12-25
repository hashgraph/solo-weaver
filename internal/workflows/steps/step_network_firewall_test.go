// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/automa-saga/automa"
	"github.com/hashgraph/solo-weaver/internal/network/firewall"
	"github.com/hashgraph/solo-weaver/pkg/config"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeFwRunner is an in-memory firewall.Runner for the step unit test so the
// step can be exercised on any platform without touching the kernel or systemd.
type fakeFwRunner struct {
	exists  bool
	deleted bool
	// existsErr makes the presence probe unable to answer, standing in for an
	// nft that cannot list tables.
	existsErr error
}

func (f *fakeFwRunner) List(context.Context) (string, error) { return "", nil }
func (f *fakeFwRunner) Delete(context.Context) error         { f.deleted = true; f.exists = false; return nil }

// Exists mirrors nftexec.TableExists: a failure answers false, never a stale
// presence value.
func (f *fakeFwRunner) Exists(context.Context) (bool, error) {
	if f.existsErr != nil {
		return false, f.existsErr
	}
	return f.exists, nil
}

// Check accepts every document: the step test covers step wiring, not nft's
// verdict on the rendered ruleset (that lives in internal/network/firewall).
func (f *fakeFwRunner) Check(context.Context, string) error { return nil }

// withStubbedFirewall points newFirewallManager at a manager wired to the given
// fake runner, temp paths, and a no-op service apply, restoring it on cleanup.
// It returns the on-disk nft path so tests can assert the artifact was written.
func withStubbedFirewall(t *testing.T, r *fakeFwRunner) string {
	t.Helper()
	dir := t.TempDir()
	nftPath := filepath.Join(dir, "network-weaver-host-firewall.nft")
	orig := newFirewallManager
	newFirewallManager = func(cfg firewall.Config) *firewall.Manager {
		cfg.Runner = r
		cfg.NftPath = nftPath
		cfg.ConfigPath = filepath.Join(dir, "network-weaver-host-firewall.yaml")
		cfg.LockPath = filepath.Join(dir, "lock")
		if cfg.ApplyViaService == nil {
			cfg.ApplyViaService = func(context.Context) error { return nil }
		}
		return firewall.NewManagerWithConfig(cfg)
	}
	t.Cleanup(func() { newFirewallManager = orig })
	return nftPath
}

// setHostConfig replaces the global host config for the duration of the test.
func setHostConfig(t *testing.T, h models.HostConfig) {
	t.Helper()
	saved := config.Get()
	cfg := saved
	cfg.Host = h
	require.NoError(t, config.Set(&cfg))
	t.Cleanup(func() { _ = config.Set(&saved) })
}

func TestNetworkFirewallCreate_SkipsWithoutMgmtCIDRs(t *testing.T) {
	r := &fakeFwRunner{}
	nftPath := withStubbedFirewall(t, r)
	setHostConfig(t, models.HostConfig{}) // no management CIDRs

	step, err := NetworkFirewallCreate(false).Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.NoError(t, report.Error)
	require.Equal(t, automa.StatusSkipped, report.Status)
	// Nothing must have been rendered — a default-drop table with an empty SSH
	// allowlist would lock the host out.
	require.NoFileExists(t, nftPath)
}

func TestNetworkFirewallCreate_SkipsWhenDisabled(t *testing.T) {
	// An explicit --firewall-enabled=false opt-out must skip even when a
	// management allowlist is configured (Disabled is checked first).
	r := &fakeFwRunner{}
	nftPath := withStubbedFirewall(t, r)
	setHostConfig(t, models.HostConfig{
		ManagementCIDRs: []string{"10.0.0.0/8"},
		Disabled:        true,
	})

	step, err := NetworkFirewallCreate(false).Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.NoError(t, report.Error)
	require.Equal(t, automa.StatusSkipped, report.Status)
	require.NoFileExists(t, nftPath)
}

func TestNetworkFirewallCreate_CreatesWhenMgmtCIDRsSet(t *testing.T) {
	r := &fakeFwRunner{exists: false}
	nftPath := withStubbedFirewall(t, r)
	setHostConfig(t, models.HostConfig{
		ManagementCIDRs: []string{"10.0.0.0/8"},
		MgmtPorts:       []int{22},
		PodCIDR:         models.DefaultClusterPodCIDR,
		InClusterPorts:  []int{6443, 10250},
	})

	step, err := NetworkFirewallCreate(false).Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.NoError(t, report.Error)
	require.Equal(t, automa.StatusSuccess, report.Status)
	require.FileExists(t, nftPath)
	assert.Contains(t, report.Metadata[models.ReportMetaWarning],
		firewall.AddInClusterPortCommand(models.NodeExporterPort), "a new table without 9100 hints at it")

	// Create applies the ruleset via the (stubbed) systemd service, so the table
	// is now present in the kernel — model that on the fake so Delete sees it.
	r.exists = true

	// Rollback must delete the table this step created and remove the artifact.
	rollback := step.Rollback(context.Background())
	require.NoError(t, rollback.Error)
	require.Equal(t, automa.StatusSuccess, rollback.Status)
	require.True(t, r.deleted, "rollback should delete the table created by this step")
	require.NoFileExists(t, nftPath, "rollback should remove the on-disk nft artifact")
}

func TestNetworkFirewallCreate_ExplicitEmptyPortsAndPodCIDROverrideDefaults(t *testing.T) {
	// An explicit empty PodCIDR/InClusterPorts (e.g. `--pod-cidr=` /
	// `--in-cluster-ports=` clearing a config-file value) must take effect
	// rather than silently falling back to NewTable()'s defaults.
	r := &fakeFwRunner{}
	nftPath := withStubbedFirewall(t, r)
	setHostConfig(t, models.HostConfig{
		ManagementCIDRs: []string{"10.0.0.0/8"},
		MgmtPorts:       []int{22},
		PodCIDR:         "",
		InClusterPorts:  nil,
	})

	step, err := NetworkFirewallCreate(false).Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.NoError(t, report.Error)
	require.Equal(t, automa.StatusSuccess, report.Status)

	rendered, err := os.ReadFile(nftPath)
	require.NoError(t, err)
	require.NotContains(t, string(rendered), "6443", "default in-cluster ports must not leak in when explicitly cleared")
	require.NotContains(t, string(rendered), "tcp dport @in_cluster_ports", "the in-cluster-ports rule must be omitted when PodCIDR is explicitly empty")
}

func TestNetworkFirewallCreate_RollbackSkipsWhenPreexisting(t *testing.T) {
	// Table already exists → create-if-missing makes no change → rollback must
	// not delete a table this step did not create.
	r := &fakeFwRunner{exists: true}
	withStubbedFirewall(t, r)
	setHostConfig(t, models.HostConfig{ManagementCIDRs: []string{"10.0.0.0/8"}, MgmtPorts: []int{22}})

	step, err := NetworkFirewallCreate(false).Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.NoError(t, report.Error)
	require.Equal(t, automa.StatusSuccess, report.Status)

	rollback := step.Rollback(context.Background())
	require.Equal(t, automa.StatusSkipped, rollback.Status)
	require.False(t, r.deleted, "rollback must not delete a pre-existing table")
}

func TestNetworkFirewallCreate_ReconcileReRendersExistingTable(t *testing.T) {
	// reconcile=true (reconfigure): even though the table already exists, the
	// resolved flags must be re-rendered to disk so changed firewall settings
	// take effect. create-if-missing (reconcile=false) would skip the write.
	r := &fakeFwRunner{exists: true}
	nftPath := withStubbedFirewall(t, r)
	setHostConfig(t, models.HostConfig{
		ManagementCIDRs: []string{"10.0.0.0/8"},
		MgmtPorts:       []int{22},
		PodCIDR:         models.DefaultClusterPodCIDR,
		InClusterPorts:  []int{6443},
	})

	step, err := NetworkFirewallCreate(true).Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.NoError(t, report.Error)
	require.Equal(t, automa.StatusSuccess, report.Status)
	require.FileExists(t, nftPath, "reconcile must re-render the artifact even when the table pre-existed")
	assert.Empty(t, report.Metadata[models.ReportMetaWarning], "a re-render is not a new table, so no hint")

	// The table pre-existed, so rollback must NOT delete it — a re-render is not
	// a creation.
	rollback := step.Rollback(context.Background())
	require.Equal(t, automa.StatusSkipped, rollback.Status)
	require.False(t, r.deleted, "rollback must not delete a table this step only re-rendered")
}

// TestNetworkFirewallCreate_PreservesNamedAllowRules pins that a reconfigure does
// not silently drop the operator's named allow rules. config.yaml has no field
// for them — they are declared with `network firewall create --from-file` — so a
// force re-render built purely from hostCfg would wipe every k8s, Cilium and
// admin rule on the host while reporting success.
func TestNetworkFirewallCreate_PreservesNamedAllowRules(t *testing.T) {
	r := &fakeFwRunner{}
	nftPath := withStubbedFirewall(t, r)

	// Seed a table that carries an allow rule, as `create --from-file` would.
	seeded := firewall.NewTable()
	seeded.Mgmt.CIDRs = []string{"10.0.0.0/8"}
	require.NoError(t, seeded.UpsertAllow(firewall.Rule{
		Name:  "k8s-node",
		CIDRs: []string{"10.0.0.0/24"},
		Ports: []string{"6443", "2379-2380"},
	}))
	require.NoError(t, newFirewallManager(firewall.Config{}).Apply(context.Background(), seeded))
	r.exists = true

	setHostConfig(t, models.HostConfig{
		ManagementCIDRs: []string{"192.168.68.0/24"},
		MgmtPorts:       []int{22},
		PodCIDR:         models.DefaultClusterPodCIDR,
		InClusterPorts:  []int{6443},
	})

	step, err := NetworkFirewallCreate(true).Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())
	require.NoError(t, report.Error)

	rendered, err := os.ReadFile(nftPath)
	require.NoError(t, err)
	require.Contains(t, string(rendered), "192.168.68.0/24", "the reconfigured mgmt allowlist must be applied")
	require.Contains(t, string(rendered), "@k8s-node", "the named allow rule must survive a reconfigure")
	require.Contains(t, string(rendered), "2379-2380")
}

// TestNetworkFirewallCreate_UnanswerableProbeFailsBeforeApplying pins the probe
// contract at the step boundary. The pre-existence probe decides whether
// rollback may delete the table, so a swallowed error would let a rollback
// remove a firewall this step never created.
func TestNetworkFirewallCreate_UnanswerableProbeFailsBeforeApplying(t *testing.T) {
	r := &fakeFwRunner{existsErr: errors.New("nft list tables failed: netlink: Operation not permitted")}
	nftPath := withStubbedFirewall(t, r)
	setHostConfig(t, models.HostConfig{ManagementCIDRs: []string{"10.0.0.0/8"}})

	step, err := NetworkFirewallCreate(false).Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())

	require.Error(t, report.Error)
	require.ErrorIs(t, report.Error, r.existsErr)
	require.Equal(t, automa.StatusFailed, report.Status)
	require.NoFileExists(t, nftPath, "nothing may be applied or persisted while presence is unknown")
}

// A new table that already admits node-exporter's port needs no hint.
func TestNetworkFirewallCreate_NoHintWhenNodeExporterPortOpen(t *testing.T) {
	r := &fakeFwRunner{exists: false}
	withStubbedFirewall(t, r)
	setHostConfig(t, models.HostConfig{
		ManagementCIDRs: []string{"10.0.0.0/8"},
		MgmtPorts:       []int{22},
		PodCIDR:         models.DefaultClusterPodCIDR,
		InClusterPorts:  []int{6443, models.NodeExporterPort},
	})

	step, err := NetworkFirewallCreate(false).Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.NoError(t, report.Error)
	assert.Empty(t, report.Metadata[models.ReportMetaWarning])
}

// A literal-only allowlist needs no DNS refresh timer, so Create stops it.
func TestNetworkFirewallCreate_WarnsWhenTheTimerStopFails(t *testing.T) {
	withStubbedFirewall(t, &fakeFwRunner{exists: false})
	fakeTimerStop(t, errorx.ExternalError.New("access denied"))
	setHostConfig(t, models.HostConfig{
		ManagementCIDRs: []string{"10.0.0.0/8"},
		MgmtPorts:       []int{22},
		PodCIDR:         models.DefaultClusterPodCIDR,
		InClusterPorts:  []int{6443, 10250},
	})

	step, err := NetworkFirewallCreate(false).Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())

	require.Equal(t, automa.StatusSuccess, report.Status)
	warning := report.Metadata[models.ReportMetaWarning]
	require.Contains(t, warning, firewall.DNSRefreshTimer+" was not stopped")
	assert.Contains(t, warning, firewall.AddInClusterPortCommand(models.NodeExporterPort),
		"the node exporter hint stays beside the timer warning")
}

// The timer is removed before the ruleset is applied, so an apply that fails
// after a failed timer stop keeps the stop's warning.
func TestNetworkFirewallCreate_KeepsTheTimerWarningWhenTheApplyFails(t *testing.T) {
	withStubbedFirewall(t, &fakeFwRunner{exists: false})
	stubbed := newFirewallManager
	newFirewallManager = func(cfg firewall.Config) *firewall.Manager {
		cfg.ApplyViaService = func(context.Context) error { return errorx.ExternalError.New("restart failed") }
		return stubbed(cfg)
	}
	fakeTimerStop(t, errorx.ExternalError.New("access denied"))
	setHostConfig(t, models.HostConfig{
		ManagementCIDRs: []string{"10.0.0.0/8"},
		MgmtPorts:       []int{22},
		PodCIDR:         models.DefaultClusterPodCIDR,
		InClusterPorts:  []int{6443, 10250},
	})

	step, err := NetworkFirewallCreate(false).Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())

	require.Equal(t, automa.StatusFailed, report.Status)
	require.Contains(t, report.Metadata[models.ReportMetaWarning], firewall.DNSRefreshTimer+" was not stopped")
}
