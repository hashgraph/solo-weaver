// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/golang/mock/gomock"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/release"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/pkg/helm"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/hashgraph/solo-weaver/pkg/software"
)

func healthyCilium(version string) ciliumHealth {
	return ciliumHealth{
		AgentVersion: version, AgentsDesired: 1, AgentsUpdated: 1, AgentsAvailable: 1, AgentsRolledOut: true,
		OperatorDesired: 1, OperatorAvailable: 1, HostLegacyRouting: "true", LBAcceleration: "disabled",
	}
}

func TestCiliumHealthProblems(t *testing.T) {
	assert.Empty(t, healthyCilium("1.19.10").problems("1.19.10"))

	tests := []struct {
		name   string
		mutate func(*ciliumHealth)
		want   string
	}{
		{"agent on another version", func(h *ciliumHealth) { h.AgentVersion = "1.18.16" }, `the agent runs "1.18.16", not 1.19.10`},
		{"rollout not observed", func(h *ciliumHealth) { h.AgentsRolledOut = false }, "agents: 1 desired"},
		{"agent not updated", func(h *ciliumHealth) { h.AgentsUpdated = 0 }, "agents: 1 desired, 0 updated"},
		{"agent not available", func(h *ciliumHealth) { h.AgentsAvailable = 0 }, "0 available"},
		{"no agents scheduled", func(h *ciliumHealth) { h.AgentsDesired, h.AgentsUpdated, h.AgentsAvailable = 0, 0, 0 }, "agents: 0 desired"},
		{"operator down", func(h *ciliumHealth) { h.OperatorAvailable = 0 }, "operator: 0 of 1 available"},
		{"host legacy routing lost", func(h *ciliumHealth) { h.HostLegacyRouting = "false" }, `enable-host-legacy-routing is "false"`},
		{"acceleration on", func(h *ciliumHealth) { h.LBAcceleration = "best-effort" }, `bpf-lb-acceleration is "best-effort"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := healthyCilium("1.19.10")
			tt.mutate(&h)
			p := h.problems("1.19.10")
			require.Len(t, p, 1)
			assert.Contains(t, p[0], tt.want)
		})
	}
}

func TestCiliumHopUpgradeCommand(t *testing.T) {
	cmd := ciliumHopUpgradeCommand("1.19.10", "/charts/cilium-1.19.10/cilium", "/cfg/cilium-config.yaml")
	assert.Contains(t, cmd, `cilium upgrade --version "1.19.10" --chart-directory '/charts/cilium-1.19.10/cilium' --values '/cfg/cilium-config.yaml' --wait`)
}

// ciliumHopHarness stubs every outside effect of a Cilium hop.
type ciliumHopHarness struct {
	health   []ciliumHealth // returned in turn; the last one repeats
	charts   []string
	scripts  []string
	outputs  []string // the files the scripts' output went to
	runErr   error    // returned by the next script run, as a command that failed
	startErr error    // returned by the next script run, as a command that did not start
	verified []string // the artifacts whose installed versions were read
	cliAt    []string // the versions the installed cilium CLI matches
	config   string
	helm     *helm.MockManager
}

func newCiliumHopHarness(t *testing.T, health ...ciliumHealth) *ciliumHopHarness {
	t.Helper()
	h := &ciliumHopHarness{health: health, cliAt: []string{hopCLI}, helm: helm.NewMockManager(gomock.NewController(t))}
	origHealth, origFetch, origRender, origHelm, origRun, origIdentify, origPoll :=
		readCiliumHealth, fetchCiliumChart, rerenderCiliumConfig, newCiliumHopHelm, runHopCommand, identifyInstalledVersions, ciliumPollInterval
	origProc := procDir
	t.Cleanup(func() {
		readCiliumHealth, fetchCiliumChart, rerenderCiliumConfig, newCiliumHopHelm, runHopCommand, identifyInstalledVersions, ciliumPollInterval =
			origHealth, origFetch, origRender, origHelm, origRun, origIdentify, origPoll
		procDir = origProc
	})

	readCiliumHealth = func(context.Context, *kube.Client) (ciliumHealth, error) {
		next := h.health[0]
		if len(h.health) > 1 {
			h.health = h.health[1:]
		}
		return next, nil
	}
	fetchCiliumChart = func(_ context.Context, r ciliumChartSpec) (string, error) {
		h.charts = append(h.charts, r.Version)
		return "/charts/cilium-" + r.Version + "/cilium", nil
	}
	h.config = writeCiliumConfig(t, "k8sServiceHost: 10.0.0.5\nk8sServicePort: 6443\nhubble:\n  relay:\n    enabled: true\n")
	rerenderCiliumConfig = func() (string, error) { return h.config, nil }
	newCiliumHopHelm = func() (helm.Manager, error) { return h.helm, nil }
	procDir = t.TempDir()
	runHopCommand = func(script, output string) error {
		h.scripts, h.outputs = append(h.scripts, script), append(h.outputs, output)
		err, startErr := h.runErr, h.startErr
		h.runErr, h.startErr = nil, nil
		if startErr != nil {
			return startErr
		}
		if err != nil {
			return automa.StepExecutionError.Wrap(err, "command failed")
		}
		return nil
	}
	identifyInstalledVersions = func(name string) ([]string, error) {
		h.verified = append(h.verified, name)
		return h.cliAt, nil
	}
	ciliumPollInterval = time.Millisecond
	return h
}

func runSteps(t *testing.T, builders []automa.Builder) []*automa.Report {
	t.Helper()
	return runStepsCtx(t, context.Background(), builders)
}

func runStepsCtx(t *testing.T, ctx context.Context, builders []automa.Builder) []*automa.Report {
	t.Helper()
	var reports []*automa.Report
	for _, b := range builders {
		stp, err := b.Build()
		require.NoError(t, err)
		rpt := stp.Execute(ctx)
		reports = append(reports, rpt)
		if rpt.Status == automa.StatusFailed {
			break
		}
	}
	return reports
}

// hopCLI is the cilium CLI version the tested hops run with.
const hopCLI = "0.20.1"

// The hop's own steps, without the bandwidth guard, which reads the cluster
// through its own client.
func hopSteps(from, to string) []automa.Builder {
	all := CiliumHopSteps(from, to, hopCLI, func(context.Context) (*kube.Client, error) { return &kube.Client{}, nil })
	return all[:len(all)-1]
}

func TestCiliumHop_UpgradesThroughPreflight(t *testing.T) {
	h := newCiliumHopHarness(t,
		healthyCilium("1.18.16"), // check-cilium-healthy: not done
		healthyCilium("1.18.16"), // check-cilium-healthy: healthy at from
		healthyCilium("1.18.16"), // prepare: not done
		healthyCilium("1.19.10"), // wait-cilium-healthy
	)
	gomock.InOrder(
		h.helm.EXPECT().IsInstalled(ciliumPreflightRelease, "kube-system").Return(false, nil),
		h.helm.EXPECT().InstallChart(gomock.Any(), ciliumPreflightRelease, "/charts/cilium-1.19.10/cilium", "1.19.10", "kube-system", gomock.Any()).
			DoAndReturn(func(_ context.Context, _, _, _, _ string, o helm.InstallChartOptions) (*release.Release, error) {
				assert.Empty(t, o.ValueOpts.ValueFiles, "our values would put Hubble relay in the pre-flight release")
				assert.Equal(t, []string{"preflight.enabled=true", "agent=false", "operator.enabled=false",
					"k8sServiceHost=10.0.0.5", "k8sServicePort=6443"}, o.ValueOpts.Values)
				assert.True(t, o.Wait)
				return &release.Release{}, nil
			}),
		h.helm.EXPECT().IsInstalled(ciliumPreflightRelease, "kube-system").Return(true, nil),
		h.helm.EXPECT().UninstallChart(ciliumPreflightRelease, "kube-system").Return(nil),
	)

	reports := runSteps(t, hopSteps("1.18.16", "1.19.10"))

	require.Len(t, reports, 5)
	for _, r := range reports {
		require.NoError(t, r.Error)
		assert.Equal(t, automa.StatusSuccess, r.Status)
	}
	assert.Equal(t, []string{"1.19.10"}, h.charts)
	assert.Equal(t, []string{"cilium"}, h.verified)
	require.Len(t, h.scripts, 1)
	assert.Contains(t, h.scripts[0], `cilium upgrade --version "1.19.10" --chart-directory`)
	assert.Equal(t, []string{hopOutputPath(ciliumUpgradeOutput)}, h.outputs)
}

func writeCiliumConfig(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "cilium-config.yaml")
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
	return p
}

func TestCiliumPreflightValues_RejectsBadConfig(t *testing.T) {
	for name, content := range map[string]string{
		"no host":        "k8sServicePort: 6443\n",
		"blank host":     "k8sServiceHost: ' '\nk8sServicePort: 6443\n",
		"no port":        "k8sServiceHost: 10.0.0.5\n",
		"port too large": "k8sServiceHost: 10.0.0.5\nk8sServicePort: 70000\n",
		"negative port":  "k8sServiceHost: 10.0.0.5\nk8sServicePort: -1\n",
		"not yaml":       "k8sServiceHost: [\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ciliumPreflightValues(writeCiliumConfig(t, content))
			require.Error(t, err)
			assert.True(t, errorx.IsOfType(err, errorx.IllegalFormat), err.Error())
		})
	}
	t.Run("missing file", func(t *testing.T) {
		_, err := ciliumPreflightValues(filepath.Join(t.TempDir(), "absent.yaml"))
		require.Error(t, err)
		assert.True(t, errorx.IsOfType(err, errorx.IllegalState), err.Error())
	})
}

func TestCiliumHop_BadConfigStopsBeforePreflight(t *testing.T) {
	h := newCiliumHopHarness(t, healthyCilium("1.18.16"))
	h.config = writeCiliumConfig(t, "k8sServicePort: 6443\n")

	reports := runSteps(t, hopSteps("1.18.16", "1.19.10"))

	require.Len(t, reports, 3)
	assert.Equal(t, automa.StatusFailed, reports[2].Status)
	assert.Contains(t, reports[2].Error.Error(), "k8sServiceHost")
	assert.Empty(t, h.scripts) // the mock fails the test on any helm call
}

func TestCiliumHop_DoneHopSkipsEverything(t *testing.T) {
	h := newCiliumHopHarness(t, healthyCilium("1.19.10"))

	reports := runSteps(t, hopSteps("1.18.16", "1.19.10"))

	require.Len(t, reports, 5)
	for _, r := range reports[:4] {
		assert.Equal(t, automa.StatusSkipped, r.Status, r.Id)
	}
	assert.Equal(t, automa.StatusSuccess, reports[4].Status) // the health gate passes
	assert.Empty(t, h.charts)
	assert.Empty(t, h.scripts)
}

func setCiliumStartTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	orig := ciliumStartTimeout
	ciliumStartTimeout = d
	t.Cleanup(func() { ciliumStartTimeout = orig })
}

// countCiliumReads counts the harness's reads of Cilium's health.
func countCiliumReads(t *testing.T) *int {
	t.Helper()
	reads := 0
	read := readCiliumHealth
	readCiliumHealth = func(ctx context.Context, k *kube.Client) (ciliumHealth, error) {
		reads++
		return read(ctx, k)
	}
	return &reads
}

func ciliumWith(version string, mutate func(*ciliumHealth)) ciliumHealth {
	h := healthyCilium(version)
	mutate(&h)
	return h
}

// Right after a Kubernetes minor hop or a helm rollback, Cilium is still
// rolling out: the check waits for it instead of refusing.
func TestCiliumHop_PreCheckWaitsForARollout(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*ciliumHealth)
		want   string
	}{
		{"agents restarting", func(h *ciliumHealth) { h.AgentsAvailable = 0 }, "agents: 1 desired, 1 updated, 0 available"},
		{"rollout not observed", func(h *ciliumHealth) { h.AgentsRolledOut = false }, "agents: 1 desired"},
		{"operator restarting", func(h *ciliumHealth) { h.OperatorAvailable = 0 }, "operator: 0 of 1 available"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sick := ciliumWith("1.18.16", tc.mutate)
			h := newCiliumHopHarness(t, sick, sick, healthyCilium("1.18.16"))
			reads := countCiliumReads(t)
			details := captureStepDetails(t)
			setCiliumStartTimeout(t, time.Minute)

			reports := runSteps(t, hopSteps("1.18.16", "1.19.10")[:1])

			require.Len(t, reports, 1)
			assert.Equal(t, automa.StatusSuccess, reports[0].Status, "%v", reports[0].Error)
			assert.Equal(t, 3, *reads, "the done check, one read while it rolls out, one when it is ready")
			require.NotEmpty(t, *details)
			assert.Contains(t, (*details)[0], "waiting for Cilium 1.18.16 to roll out: "+tc.want)
			assert.Empty(t, h.charts)
		})
	}
	t.Run("API server not answering yet", func(t *testing.T) {
		newCiliumHopHarness(t, healthyCilium("1.18.16"))
		setCiliumStartTimeout(t, time.Minute)
		failures := 2 // the done check and the first wait
		read := readCiliumHealth
		readCiliumHealth = func(ctx context.Context, k *kube.Client) (ciliumHealth, error) {
			if failures > 0 {
				failures--
				return ciliumHealth{}, assert.AnError
			}
			return read(ctx, k)
		}

		reports := runSteps(t, hopSteps("1.18.16", "1.19.10")[:1])

		assert.Equal(t, automa.StatusSuccess, reports[0].Status, "%v", reports[0].Error)
	})
}

// A wrong version or setting does not fix itself: the check refuses at once.
func TestCiliumHop_PreCheckRefusesAWrongSettingAtOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*ciliumHealth)
		want   string
	}{
		{"agent on another version", func(h *ciliumHealth) { h.AgentVersion = "1.17.0" }, `the agent runs "1.17.0", not 1.18.16`},
		{"host legacy routing lost", func(h *ciliumHealth) { h.HostLegacyRouting = "false" }, `enable-host-legacy-routing is "false"`},
		{"acceleration on", func(h *ciliumHealth) { h.LBAcceleration = "best-effort" }, `bpf-lb-acceleration is "best-effort"`},
		{"also rolling out", func(h *ciliumHealth) { h.LBAcceleration, h.AgentsAvailable = "best-effort", 0 }, "0 available"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newCiliumHopHarness(t, ciliumWith("1.18.16", tc.mutate))
			reads := countCiliumReads(t)
			setCiliumStartTimeout(t, time.Hour)

			reports := runSteps(t, hopSteps("1.18.16", "1.19.10"))

			require.Len(t, reports, 1)
			assert.Equal(t, automa.StatusFailed, reports[0].Status)
			assert.ErrorContains(t, reports[0].Error, "Cilium 1.18.16 is not healthy before the upgrade: ")
			assert.ErrorContains(t, reports[0].Error, tc.want)
			assert.Equal(t, 2, *reads, "no wait")
			reason, _ := errx.ReasonOf(reports[0].Error)
			assert.Equal(t, reasons.PreconditionNotMet, reason)
			hints, _ := errx.Hints(reports[0].Error)
			assert.Contains(t, hints, "Fix Cilium before upgrading it")
			assert.Empty(t, h.charts)
			assert.Empty(t, h.scripts)
		})
	}
}

// apiErr is err as a read of Cilium returns it: wrapped by errorx, which
// errors.As cannot see through.
func apiErr(err error) error {
	return errorx.ExternalError.Wrap(err, "failed to read DaemonSet kube-system/cilium")
}

var ciliumGR = schema.GroupResource{Group: "apps", Resource: "daemonsets"}

// A read error that waiting will not change refuses at once; one that a
// restarting API server gives is waited on.
func TestCiliumHop_PreCheckReadErrors(t *testing.T) {
	authHint := "Check its access: sudo kubectl --kubeconfig /etc/kubernetes/admin.conf auth can-i get daemonsets -n kube-system"
	for _, tc := range []struct {
		name   string
		err    error
		reason errx.Reason
		hint   string
	}{
		{"not found", kerrors.NewNotFound(ciliumGR, "cilium"), reasons.PreconditionNotMet, "Fix Cilium before upgrading it"},
		{"forbidden", kerrors.NewForbidden(ciliumGR, "cilium", errors.New("no access")), reasons.K8sAPIFailed, authHint},
		{"unauthorized", kerrors.NewUnauthorized("the token has expired"), reasons.K8sAPIFailed, authHint},
	} {
		t.Run(tc.name+" refuses at once", func(t *testing.T) {
			h := newCiliumHopHarness(t, healthyCilium("1.18.16"))
			setCiliumStartTimeout(t, time.Hour)
			reads := 0
			readCiliumHealth = func(context.Context, *kube.Client) (ciliumHealth, error) {
				reads++
				return ciliumHealth{}, apiErr(tc.err)
			}

			reports := runSteps(t, hopSteps("1.18.16", "1.19.10"))

			require.Len(t, reports, 1)
			assert.Equal(t, automa.StatusFailed, reports[0].Status)
			assert.Equal(t, 2, reads, "no wait")
			reason, _ := errx.ReasonOf(reports[0].Error)
			assert.Equal(t, tc.reason, reason)
			hints, _ := errx.Hints(reports[0].Error)
			assert.Contains(t, hints, tc.hint)
			assert.Empty(t, h.charts)
		})
	}
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"connection refused", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}},
		{"too many requests", kerrors.NewTooManyRequests("slow down", 1)},
		{"server error", kerrors.NewInternalError(errors.New("etcd is not ready"))},
		{"timeout", context.DeadlineExceeded},
	} {
		t.Run(tc.name+" waits", func(t *testing.T) {
			newCiliumHopHarness(t, healthyCilium("1.18.16"))
			setCiliumStartTimeout(t, time.Minute)
			failures := 2 // the done check and the first wait
			read := readCiliumHealth
			readCiliumHealth = func(ctx context.Context, k *kube.Client) (ciliumHealth, error) {
				if failures > 0 {
					failures--
					return ciliumHealth{}, apiErr(tc.err)
				}
				return read(ctx, k)
			}

			reports := runSteps(t, hopSteps("1.18.16", "1.19.10")[:1])

			assert.Equal(t, automa.StatusSuccess, reports[0].Status, "%v", reports[0].Error)
		})
	}
}

// An error with no message is still not ready.
func TestCiliumHop_AnEmptyReadErrorIsNotReady(t *testing.T) {
	t.Run("before the upgrade", func(t *testing.T) {
		newCiliumHopHarness(t, healthyCilium("1.18.16"))
		setCiliumStartTimeout(t, 10*time.Millisecond)
		readCiliumHealth = func(context.Context, *kube.Client) (ciliumHealth, error) { return ciliumHealth{}, errors.New("") }

		reports := runSteps(t, hopSteps("1.18.16", "1.19.10"))

		require.Len(t, reports, 1)
		assert.Equal(t, automa.StatusFailed, reports[0].Status)
	})
	t.Run("at the health gate", func(t *testing.T) {
		h := newCiliumHopHarness(t, healthyCilium("1.18.16"), healthyCilium("1.18.16"), healthyCilium("1.18.16"))
		h.helm.EXPECT().IsInstalled(gomock.Any(), gomock.Any()).Return(false, nil).AnyTimes()
		h.helm.EXPECT().InstallChart(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&release.Release{}, nil)
		orig := ciliumHealthTimeout
		ciliumHealthTimeout = 10 * time.Millisecond
		t.Cleanup(func() { ciliumHealthTimeout = orig })
		reads := 0
		read := readCiliumHealth
		readCiliumHealth = func(ctx context.Context, k *kube.Client) (ciliumHealth, error) {
			if reads++; reads > 3 {
				return ciliumHealth{}, errors.New("")
			}
			return read(ctx, k)
		}

		reports := runSteps(t, hopSteps("1.18.16", "1.19.10"))

		last := reports[len(reports)-1]
		assert.Equal(t, "wait-cilium-healthy", last.Id)
		assert.Equal(t, automa.StatusFailed, last.Status)
		assert.ErrorContains(t, last.Error, "the read failed")
	})
}

func TestReadFailed(t *testing.T) {
	assert.Equal(t, "the read failed", readFailed(errors.New("")))
	assert.Equal(t, "connection refused", readFailed(errors.New("connection refused")))
}

func TestCiliumHop_PreCheckTimesOut(t *testing.T) {
	t.Run("still rolling out", func(t *testing.T) {
		h := newCiliumHopHarness(t, ciliumWith("1.18.16", func(h *ciliumHealth) { h.AgentsAvailable = 0 }))
		setCiliumStartTimeout(t, 10*time.Millisecond)

		reports := runSteps(t, hopSteps("1.18.16", "1.19.10"))

		require.Len(t, reports, 1)
		assert.Equal(t, automa.StatusFailed, reports[0].Status)
		assert.ErrorContains(t, reports[0].Error,
			"Cilium 1.18.16 is not healthy before the upgrade after 10ms: agents: 1 desired, 1 updated, 0 available")
		reason, _ := errx.ReasonOf(reports[0].Error)
		assert.Equal(t, reasons.PreconditionNotMet, reason)
		hints, _ := errx.Hints(reports[0].Error)
		assert.Contains(t, hints, "Check the agents: sudo kubectl --kubeconfig /etc/kubernetes/admin.conf -n kube-system rollout status ds/cilium")
		assert.Contains(t, hints, "Check the operator: sudo kubectl --kubeconfig /etc/kubernetes/admin.conf -n kube-system rollout status deploy/cilium-operator")
		assert.Empty(t, h.charts)
		assert.Empty(t, h.scripts)
	})
	t.Run("API server never answered", func(t *testing.T) {
		newCiliumHopHarness(t, healthyCilium("1.18.16"))
		setCiliumStartTimeout(t, 10*time.Millisecond)
		readCiliumHealth = func(context.Context, *kube.Client) (ciliumHealth, error) { return ciliumHealth{}, assert.AnError }

		reports := runSteps(t, hopSteps("1.18.16", "1.19.10"))

		require.Len(t, reports, 1)
		assert.Equal(t, automa.StatusFailed, reports[0].Status)
		assert.ErrorContains(t, reports[0].Error, assert.AnError.Error())
		hints, _ := errx.Hints(reports[0].Error)
		assert.Contains(t, hints, "Run the command again once both have rolled out")
	})
}

// The first Ctrl-C ends the wait: the hop has not changed Cilium yet.
func TestCiliumHop_PreCheckStopRequest(t *testing.T) {
	stopped := WithStopRequest(context.Background(), func() bool { return true })

	t.Run("while Cilium rolls out", func(t *testing.T) {
		h := newCiliumHopHarness(t, ciliumWith("1.18.16", func(h *ciliumHealth) { h.OperatorAvailable = 0 }))
		setCiliumStartTimeout(t, time.Hour)

		reports := runStepsCtx(t, stopped, hopSteps("1.18.16", "1.19.10"))

		require.Len(t, reports, 1)
		assert.Equal(t, automa.StatusFailed, reports[0].Status)
		assert.True(t, errorx.IsOfType(reports[0].Error, ErrStoppedBeforeChange), "%v", reports[0].Error)
		assert.ErrorContains(t, reports[0].Error, "Cilium was not changed")
		assert.Empty(t, h.charts)
		assert.Empty(t, h.scripts)
	})
	t.Run("Cilium is healthy", func(t *testing.T) {
		newCiliumHopHarness(t, healthyCilium("1.18.16"))

		reports := runStepsCtx(t, stopped, hopSteps("1.18.16", "1.19.10")[:1])

		assert.Equal(t, automa.StatusSuccess, reports[0].Status, "the hop runs; the walk stops after it")
	})
}

// The second Ctrl-C cancels the run's context, which ends the wait at once.
func TestCiliumHop_PreCheckCancelled(t *testing.T) {
	h := newCiliumHopHarness(t, ciliumWith("1.18.16", func(h *ciliumHealth) { h.AgentsAvailable = 0 }))
	setCiliumStartTimeout(t, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reads := 0
	read := readCiliumHealth
	readCiliumHealth = func(c context.Context, k *kube.Client) (ciliumHealth, error) {
		if reads++; reads == 2 {
			cancel()
		}
		return read(c, k)
	}

	reports := runStepsCtx(t, ctx, hopSteps("1.18.16", "1.19.10"))

	require.Len(t, reports, 1)
	assert.Equal(t, automa.StatusFailed, reports[0].Status)
	assert.ErrorContains(t, reports[0].Error, "stopped waiting for Cilium 1.18.16 to roll out")
	assert.Empty(t, h.charts)
}

func TestCiliumHop_FailedPreflightIsRemovedAndCiliumUntouched(t *testing.T) {
	h := newCiliumHopHarness(t, healthyCilium("1.18.16"))
	gomock.InOrder(
		h.helm.EXPECT().IsInstalled(ciliumPreflightRelease, "kube-system").Return(true, nil), // left by an earlier run
		h.helm.EXPECT().UninstallChart(ciliumPreflightRelease, "kube-system").Return(nil),
		h.helm.EXPECT().InstallChart(gomock.Any(), ciliumPreflightRelease, gomock.Any(), "1.19.10", "kube-system", gomock.Any()).
			Return(nil, assert.AnError),
		h.helm.EXPECT().IsInstalled(ciliumPreflightRelease, "kube-system").Return(true, nil),
		h.helm.EXPECT().UninstallChart(ciliumPreflightRelease, "kube-system").Return(nil),
	)

	reports := runSteps(t, hopSteps("1.18.16", "1.19.10"))

	require.Len(t, reports, 3)
	assert.Equal(t, automa.StatusFailed, reports[2].Status)
	assert.Contains(t, reports[2].Error.Error(), "pre-flight check for 1.19.10 did not become ready")
	assert.Empty(t, h.scripts, "cilium upgrade must not run after a failed pre-flight")
}

func TestCiliumHop_FailedUpgradeNamesItsOutput(t *testing.T) {
	h := newCiliumHopHarness(t, healthyCilium("1.18.16"))
	h.helm.EXPECT().IsInstalled(gomock.Any(), gomock.Any()).Return(false, nil).AnyTimes()
	h.helm.EXPECT().InstallChart(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&release.Release{}, nil)
	h.runErr = assert.AnError

	reports := runSteps(t, hopSteps("1.18.16", "1.19.10"))

	last := reports[len(reports)-1]
	assert.Equal(t, "upgrade-cilium-cni", last.Id)
	assert.Equal(t, automa.StatusFailed, last.Status)
	assert.ErrorContains(t, last.Error, "'cilium upgrade' to 1.19.10 failed")
	hints, _ := errx.Hints(last.Error)
	assert.Contains(t, strings.Join(hints, "\n"), hopOutputPath(ciliumUpgradeOutput))
}

func TestCiliumHop_UpgradeThatDidNotStartIsNotAFailedUpgrade(t *testing.T) {
	h := newCiliumHopHarness(t, healthyCilium("1.18.16"))
	h.helm.EXPECT().IsInstalled(gomock.Any(), gomock.Any()).Return(false, nil).AnyTimes()
	h.helm.EXPECT().InstallChart(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&release.Release{}, nil)
	h.startErr = errorx.ExternalError.New("could not create the directory for the output")

	reports := runSteps(t, hopSteps("1.18.16", "1.19.10"))

	last := reports[len(reports)-1]
	assert.Equal(t, "upgrade-cilium-cni", last.Id)
	assert.Equal(t, automa.StatusFailed, last.Status)
	assert.NotContains(t, last.Error.Error(), "'cilium upgrade' to 1.19.10 failed")
	hints, _ := errx.Hints(last.Error)
	assert.Contains(t, strings.Join(hints, "\n"), "The command did not run")
}

func TestCiliumHop_HealthGateTimesOut(t *testing.T) {
	stuck := healthyCilium("1.18.16")
	h := newCiliumHopHarness(t, healthyCilium("1.18.16"), healthyCilium("1.18.16"), healthyCilium("1.18.16"), stuck)
	h.helm.EXPECT().IsInstalled(gomock.Any(), gomock.Any()).Return(false, nil).AnyTimes()
	h.helm.EXPECT().InstallChart(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(&release.Release{}, nil)
	orig := ciliumHealthTimeout
	ciliumHealthTimeout = 10 * time.Millisecond
	t.Cleanup(func() { ciliumHealthTimeout = orig })

	reports := runSteps(t, hopSteps("1.18.16", "1.19.10"))

	last := reports[len(reports)-1]
	assert.Equal(t, "wait-cilium-healthy", last.Id)
	assert.Equal(t, automa.StatusFailed, last.Status)
	assert.Contains(t, last.Error.Error(), `the agent runs "1.18.16", not 1.19.10`)
}

// The CLI is checked against the hop's version, not its record, which the
// workflow updates only at its end.
func TestCiliumHop_CLINotAtTheHopsVersionStopsTheUpgrade(t *testing.T) {
	h := newCiliumHopHarness(t,
		healthyCilium("1.18.16"), // check-cilium-healthy: not done
		healthyCilium("1.18.16"), // check-cilium-healthy: healthy at from
		healthyCilium("1.18.16"), // prepare: not done
	)
	h.cliAt = []string{"0.18.7"}
	gomock.InOrder(
		h.helm.EXPECT().IsInstalled(ciliumPreflightRelease, "kube-system").Return(false, nil),
		h.helm.EXPECT().InstallChart(gomock.Any(), ciliumPreflightRelease, gomock.Any(), "1.19.10", "kube-system", gomock.Any()).
			Return(&release.Release{}, nil),
		h.helm.EXPECT().IsInstalled(ciliumPreflightRelease, "kube-system").Return(false, nil),
	)

	reports := runSteps(t, hopSteps("1.18.16", "1.19.10"))

	last := reports[len(reports)-1]
	assert.Equal(t, "upgrade-cilium-cni", last.Id)
	assert.Equal(t, automa.StatusFailed, last.Status)
	assert.Contains(t, last.Error.Error(), `the installed cilium CLI is not the catalog's "0.20.1"`)
	reason, _ := errx.ReasonOf(last.Error)
	assert.Equal(t, reasons.IntegrityCheckFailed, reason)
	assert.Empty(t, h.scripts, "cilium upgrade must not run")
}

func TestUpgradeHostBinary(t *testing.T) {
	run := func(t *testing.T, archived bool, found [][]string, expect func(*software.MockSoftware)) (*automa.Report, []software.InstallerOption) {
		t.Helper()
		orig := identifyInstalledVersions
		t.Cleanup(func() { identifyInstalledVersions = orig })
		identifyInstalledVersions = func(string) ([]string, error) {
			next := found[0]
			if len(found) > 1 {
				found = found[1:]
			}
			return next, nil
		}
		mock := software.NewMockSoftware(gomock.NewController(t))
		if expect != nil {
			expect(mock)
		}
		var opts []software.InstallerOption
		stp, err := UpgradeHostBinary("cilium", "0.20.1", archived, func(o ...software.InstallerOption) (software.Software, error) {
			opts = o
			return mock, nil
		}).Build()
		require.NoError(t, err)
		return stp.Execute(context.Background()), opts
	}

	t.Run("already at the version", func(t *testing.T) {
		rpt, _ := run(t, true, [][]string{{"0.20.1"}}, nil)
		assert.Equal(t, automa.StatusSkipped, rpt.Status)
	})
	t.Run("unpacks an archived artifact before install", func(t *testing.T) {
		rpt, opts := run(t, true, [][]string{{"0.18.7"}, {"0.20.1"}}, func(m *software.MockSoftware) {
			gomock.InOrder(m.EXPECT().Download(), m.EXPECT().Extract(), m.EXPECT().Install(), m.EXPECT().Configure(), m.EXPECT().Cleanup())
		})
		require.NoError(t, rpt.Error)
		assert.Equal(t, automa.StatusSuccess, rpt.Status)
		assert.Len(t, opts, 1, "the installer is pinned to the version")
	})
	t.Run("installs a plain binary without unpacking", func(t *testing.T) {
		rpt, _ := run(t, false, [][]string{{"0.18.7"}, {"0.20.1"}}, func(m *software.MockSoftware) {
			gomock.InOrder(m.EXPECT().Download(), m.EXPECT().Install(), m.EXPECT().Configure(), m.EXPECT().Cleanup())
		})
		require.NoError(t, rpt.Error)
		assert.Equal(t, automa.StatusSuccess, rpt.Status)
	})
	t.Run("extract fails", func(t *testing.T) {
		rpt, _ := run(t, true, [][]string{{"0.18.7"}}, func(m *software.MockSoftware) {
			m.EXPECT().Download()
			m.EXPECT().Extract().Return(assert.AnError)
		})
		assert.Equal(t, automa.StatusFailed, rpt.Status)
	})
	t.Run("binaries still differ after install", func(t *testing.T) {
		rpt, _ := run(t, true, [][]string{{"0.18.7"}, {"0.18.7"}}, func(m *software.MockSoftware) {
			m.EXPECT().Download()
			m.EXPECT().Extract()
			m.EXPECT().Install()
			m.EXPECT().Configure()
			m.EXPECT().Cleanup()
		})
		assert.Equal(t, automa.StatusFailed, rpt.Status)
		assert.Contains(t, rpt.Error.Error(), "do not match 0.20.1 after the upgrade")
	})
	t.Run("download fails", func(t *testing.T) {
		rpt, _ := run(t, true, [][]string{{"0.18.7"}}, func(m *software.MockSoftware) {
			m.EXPECT().Download().Return(assert.AnError)
		})
		assert.Equal(t, automa.StatusFailed, rpt.Status)
	})
}

// A command left by a stopped run keeps running in its own session; the hop
// waits for it instead of starting a second change on top of it.
func TestCiliumHop_RefusesWhileAnUpgradeCommandRuns(t *testing.T) {
	h := newCiliumHopHarness(t, healthyCilium("1.18.16"))
	fakeProc(t, map[int][]string{4242: {"/opt/solo/weaver/sandbox/bin/cilium", "upgrade", "--version", "1.19.10"}})

	reports := runSteps(t, hopSteps("1.18.16", "1.19.10"))

	require.Len(t, reports, 1)
	assert.Equal(t, automa.StatusFailed, reports[0].Status)
	assert.ErrorContains(t, reports[0].Error, "'cilium upgrade' is still running as pid 4242")
	assert.Empty(t, h.charts)
	assert.Empty(t, h.scripts)
}
