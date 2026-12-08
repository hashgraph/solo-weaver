// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/automa/automa_steps"
	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	"github.com/joomcode/errorx"

	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/internal/state"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/hashgraph/solo-weaver/pkg/software"
)

// runBashScript, configureKubeconfig, restoreMissingKubeconfigs,
// readRecordedVersion, criReachable and runningControlPlane are package vars so
// tests can stub kubeadm, the admin kubeconfig copies, kubeadm's recorded
// version, CRI-O and the host's processes.
var (
	runBashScript       = automa_steps.RunBashScript
	readRecordedVersion = state.ReadSoftwareVersionFromDisk
	runningControlPlane = func() ([]string, error) { return controlPlaneProcesses("/proc") }
	criReachable        = func(socket string) error {
		conn, err := net.DialTimeout("unix", socket, 2*time.Second)
		if err != nil {
			return err
		}
		return conn.Close()
	}
	configureKubeconfig = func() error {
		kubeConfigManager, err := kube.NewKubeConfigManager()
		if err != nil {
			return errorx.InternalError.Wrap(err, "failed to create kubeconfig manager")
		}
		return kubeConfigManager.Configure()
	}
	restoreMissingKubeconfigs = func() error {
		kubeConfigManager, err := kube.NewKubeConfigManager()
		if err != nil {
			return errorx.InternalError.Wrap(err, "failed to create kubeconfig manager")
		}
		return kubeConfigManager.ConfigureMissing()
	}
)

func SetupKubeadm(mr software.MachineRuntime) *automa.WorkflowBuilder {
	return automa.NewWorkflowBuilder().WithId("setup-kubeadm").
		Steps(
			installKubeadm(software.NewKubeadmInstaller, mr),
			configureKubeadm(software.NewKubeadmInstaller, mr),
		).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Setting up kubeadm")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to setup kubeadm")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "kubeadm setup successfully")
		})
}

func installKubeadm(provider func(opts ...software.InstallerOption) (software.Software, error), mr software.MachineRuntime) automa.Builder {
	return automa.NewStepBuilder().WithId("install-kubeadm").
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepDetail(ctx, stp, "installing kubeadm...")
			return ctx, nil
		}).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			installer, err := provider(software.WithMachineRuntime(mr))
			if err != nil {
				return automa.FailureReport(stp,
					automa.WithError(err))
			}

			logx.As().Info().Str("step_id", stp.Id()).Str("software", installer.GetSoftwareName()).Str("version", installer.Version()).Msgf("%s version: %s", installer.GetSoftwareName(), installer.Version())

			// Prepare metadata for reporting
			meta := map[string]string{}

			installed, err := installer.IsInstalled()
			if err != nil {
				return automa.FailureReport(stp, automa.WithError(err), automa.WithMetadata(meta))
			}
			if installed {
				meta[AlreadyInstalled] = "true"
				return automa.SkippedReport(stp, automa.WithDetail("kubeadm is already installed"), automa.WithMetadata(meta))
			}

			err = installer.Download()
			if err != nil {
				return automa.FailureReport(stp, automa.WithError(err), automa.WithMetadata(meta))
			}
			meta[DownloadedByThisStep] = "true"

			err = installer.Install()
			if err != nil {
				return automa.FailureReport(stp, automa.WithError(err), automa.WithMetadata(meta))
			}
			meta[InstalledByThisStep] = "true"
			stp.State().Local().Set(InstalledByThisStep, true)

			err = installer.Cleanup()
			if err != nil {
				return automa.FailureReport(stp, automa.WithError(err), automa.WithMetadata(meta))
			}
			meta[CleanedUpByThisStep] = "true"

			return automa.SuccessReport(stp, automa.WithMetadata(meta))
		}).
		WithRollback(func(ctx context.Context, stp automa.Step) *automa.Report {
			var installedByThisStep bool
			if v, ok := stp.State().Local().Bool(InstalledByThisStep); ok {
				installedByThisStep = v
			}

			if !installedByThisStep {
				return automa.SkippedReport(stp, automa.WithDetail("kubeadm was not installed by this step, skipping rollback"))
			}

			installer, err := provider(software.WithMachineRuntime(mr))
			if err != nil {
				return automa.FailureReport(stp,
					automa.WithError(err))
			}

			err = installer.Uninstall()
			if err != nil {
				return automa.FailureReport(stp,
					automa.WithError(err))
			}

			return automa.SuccessReport(stp)
		})
}

func configureKubeadm(provider func(opts ...software.InstallerOption) (software.Software, error), mr software.MachineRuntime) automa.Builder {
	return automa.NewStepBuilder().WithId("configure-kubeadm").
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepDetail(ctx, stp, "configuring kubeadm...")
			return ctx, nil
		}).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			installer, err := provider(software.WithMachineRuntime(mr))
			if err != nil {
				return automa.FailureReport(stp,
					automa.WithError(err))
			}

			// Prepare metadata for reporting
			meta := map[string]string{}

			configured, err := installer.IsConfigured()
			if err != nil {
				return automa.FailureReport(stp, automa.WithError(err), automa.WithMetadata(meta))
			}
			if configured {
				meta[AlreadyConfigured] = "true"
				return automa.SkippedReport(stp, automa.WithDetail("kubeadm is already configured"), automa.WithMetadata(meta))
			}

			err = installer.Configure()
			if err != nil {
				return automa.FailureReport(stp, automa.WithError(err), automa.WithMetadata(meta))
			}

			meta[ConfiguredByThisStep] = "true"
			stp.State().Local().Set(ConfiguredByThisStep, true)

			return automa.SuccessReport(stp, automa.WithMetadata(meta))
		}).
		WithRollback(func(ctx context.Context, stp automa.Step) *automa.Report {
			var configuredByThisStep bool
			if v, ok := stp.State().Local().Bool(ConfiguredByThisStep); ok {
				configuredByThisStep = v
			}

			if !configuredByThisStep {
				return automa.SkippedReport(stp, automa.WithDetail("kubeadm was not configured by this step, skipping rollback"))
			}

			installer, err := provider(software.WithMachineRuntime(mr))
			if err != nil {
				return automa.FailureReport(stp,
					automa.WithError(err))
			}

			err = installer.RemoveConfiguration()
			if err != nil {
				return automa.FailureReport(stp,
					automa.WithError(err))
			}

			return automa.SuccessReport(stp)
		})
}

// InitializeCluster checks cluster status and performs initialization only if needed
func InitializeCluster() *automa.StepBuilder {
	return automa.NewStepBuilder().WithId("init-cluster").
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Initializing Kubernetes cluster")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to initialize Kubernetes cluster")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Kubernetes cluster initialized successfully")
		}).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			// A cluster whose API server answers through the admin kubeconfig is
			// already initialized; it is outside this step's rollback scope.
			if err := probeAPIServer(adminKubeconfigPath); err == nil {
				// Later steps read the per-user copies of admin.conf. Only missing ones are
				// restored, so an operator's edited copy is not overwritten on every run.
				if err := restoreMissingKubeconfigs(); err != nil {
					return automa.FailureReport(stp, automa.WithError(kubeconfigCopyError(err)))
				}
				return automa.SkippedReport(stp,
					automa.WithDetail("Kubernetes cluster is already initialized"))
			}

			// A control plane that is on disk but not answering is not this run's
			// either: never initialize over it, so there is nothing to reset later.
			cp, err := detectControlPlane(kubernetesConfigDirs())
			if err != nil {
				return automa.FailureReport(stp, automa.WithError(errx.Decorate(err,
					reasons.PreconditionNotMet,
					"Check that /etc/kubernetes is readable, then re-run this command")))
			}
			if len(cp.evidence) > 0 {
				return automa.FailureReport(stp, automa.WithError(errx.Decorate(
					errorx.IllegalState.New("an existing Kubernetes control plane was found (%s), but its API server is not reachable; not initializing over it", strings.Join(cp.evidence, ", ")),
					reasons.PreconditionNotMet,
					"Check the control plane with 'sudo kubectl --kubeconfig /etc/kubernetes/admin.conf get --raw /readyz' and 'sudo systemctl status kubelet crio'",
					"If the cluster is no longer needed, run 'solo-provisioner kube cluster uninstall' and remove what is left under /etc/kubernetes before installing")))
			}

			// Verify the kubeadm binary before executing it.
			if err := verifyExecutables("kubeadm"); err != nil {
				return automa.FailureReport(stp, automa.WithError(err))
			}

			// Step 1: Pull kubeadm images
			logx.As().Info().Msg("Pulling kubeadm images, this may take a while...")
			pullImageCmd := []string{
				fmt.Sprintf("sudo %s/kubeadm config images pull --config %s/etc/weaver/kubeadm-init.yaml", models.Paths().SandboxBinDir, models.Paths().SandboxDir),
			}

			_, err = runBashScript(pullImageCmd, "")
			if err != nil {
				return automa.FailureReport(stp, automa.WithError(errx.Decorate(
					errorx.ExternalError.Wrap(err, "failed to pull kubeadm images"),
					ReasonHostCommandFailed,
					fmt.Sprintf("Re-run '%s' by hand to see which image failed", pullImageCmd[0]),
					"Check that the host can reach the image registry")))
			}
			logx.As().Info().Msg("Kubeadm images pulled successfully.")

			// Step 2: Initialize cluster with kubeadm
			initCmd := []string{
				fmt.Sprintf("sudo %s/kubeadm init --upload-certs --config %s/etc/weaver/kubeadm-init.yaml --v=3", models.Paths().SandboxBinDir, models.Paths().SandboxDir),
			}

			// kubeadm init fails preflight without writing anything, so a preflight
			// failure must not put the host in the rollback scope: kubeadm reset would
			// then wipe leftovers (/var/lib/etcd, a running kubelet) this run did not make.
			preflightCmd := fmt.Sprintf("sudo %s/kubeadm init phase preflight --config %s/etc/weaver/kubeadm-init.yaml", models.Paths().SandboxBinDir, models.Paths().SandboxDir)
			if _, err := runBashScript([]string{preflightCmd}, ""); err != nil {
				return automa.FailureReport(stp, automa.WithError(errx.Decorate(
					errorx.ExternalError.Wrap(err, "kubeadm preflight checks failed, so the cluster was not initialized"),
					reasons.PreconditionNotMet,
					fmt.Sprintf("Re-run '%s' by hand: its [ERROR ...] lines name the port, directory or service in the way", preflightCmd),
					"If they are leftovers of an earlier cluster, run 'solo-provisioner kube cluster uninstall' before installing")))
			}

			// Whatever kubeadm init writes from here is this run's to undo, since an
			// init that fails after preflight does not clean up after itself.
			stp.State().Local().Set(InitializedByThisStep, true)
			_, err = runBashScript(initCmd, "")
			if err != nil {
				return automa.FailureReport(stp, automa.WithError(errx.Decorate(
					errorx.ExternalError.Wrap(err, "failed to initialize cluster with kubeadm"),
					ReasonHostCommandFailed,
					"Check 'sudo journalctl -u kubelet' and 'sudo crictl ps -a' for why the control plane did not start")))
			}
			// The cluster exists from here. If the kubeconfig copy below fails, the
			// version is still recorded under --continue-on-error.
			stp.State().Global().Set(KubeadmInitSucceeded, true)

			// Step 3: Configure kubeconfig
			if err := configureKubeconfig(); err != nil {
				return automa.FailureReport(stp, automa.WithError(kubeconfigCopyError(err)))
			}

			return automa.SuccessReport(stp, automa.WithDetail("Cluster initialized successfully"))
		}).
		WithRollback(func(ctx context.Context, stp automa.Step) *automa.Report {
			if initialized, _ := stp.State().Local().Bool(InitializedByThisStep); !initialized {
				return automa.SkippedReport(stp,
					automa.WithDetail("Kubernetes cluster was not initialized by this step, skipping rollback"))
			}

			// Verify the kubeadm binary before executing it on rollback.
			if err := verifyExecutables("kubeadm"); err != nil {
				return automa.FailureReport(stp, automa.WithError(err))
			}

			resetCmd := kubeadmResetCommand()

			_, err := runBashScript([]string{resetCmd}, "")
			if err != nil {
				return automa.FailureReport(stp, automa.WithError(errx.Decorate(
					errorx.ExternalError.Wrap(err, "kubeadm reset failed, so the cluster this run initialized is still on the host"),
					ReasonHostCommandFailed,
					fmt.Sprintf("Run '%s' by hand and check its output", resetCmd))))
			}

			return automa.SuccessReport(stp)
		})
}

func kubeconfigCopyError(err error) error {
	return errx.Decorate(
		errorx.ExternalError.Wrap(err, "failed to copy /etc/kubernetes/admin.conf to the user kubeconfigs"),
		reasons.PermissionDenied,
		"Check that /etc/kubernetes/admin.conf exists and that /root/.kube and the weaver user's ~/.kube are writable")
}

// ResetCluster runs kubeadm reset to tear down the Kubernetes cluster. It
// skips the reset when kubeadm is absent and no control plane is left on the
// host, and refuses when kubeadm fails verification, or when kubeadm is missing
// or CRI-O is down while a control plane is still on the host: its files, or
// its processes still running. It fails when the reset fails or leaves a
// control-plane process running.
func ResetCluster() *automa.StepBuilder {
	return automa.NewStepBuilder().WithId("reset-cluster").
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Resetting Kubernetes cluster")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to reset Kubernetes cluster")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			if rpt.Status == automa.StatusSkipped {
				notify.As().StepCompletion(ctx, stp, rpt,
					"Kubernetes reset skipped: kubeadm is absent and no control plane was found")
				return
			}
			notify.As().StepCompletion(ctx, stp, rpt, "Kubernetes cluster reset successfully")
		}).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			// Only this run's reset counts for AfterClusterReset.
			stp.State().Global().Set(clusterResetCompleted, false)
			plan, err := planClusterReset()
			if err != nil {
				return automa.FailureReport(stp, automa.WithError(err))
			}
			switch plan {
			case resetRun:
			case resetSkip:
				logx.As().Info().
					Str("kubeadm", path.Join(models.Paths().SandboxBinDir, "kubeadm")).
					Strs("checked", kubernetesConfigDirs()).
					Str("processes_checked", controlPlaneProcessPattern()).
					Msg("kubeadm binary not found and no Kubernetes control plane on this host, files or running processes, skipping kubeadm reset")
				stp.State().Global().Set(clusterResetCompleted, true)
				return automa.SkippedReport(stp,
					automa.WithDetail("kubeadm is absent and no control plane was found; nothing to reset"))
			default:
				return automa.FailureReport(stp, automa.WithError(errx.Decorate(
					errorx.InternalError.New("unknown kubeadm reset plan %d", plan), reasons.Internal)))
			}

			if err := runKubeadmReset(); err != nil {
				return automa.FailureReport(stp, automa.WithError(err))
			}
			if err := checkControlPlaneStopped(); err != nil {
				return automa.FailureReport(stp, automa.WithError(err))
			}

			stp.State().Global().Set(clusterResetCompleted, true)
			return automa.SuccessReport(stp)
		})
}

// clusterResetCompleted is set by ResetCluster: false when it starts, true once
// this run reset the cluster or found nothing to reset.
const clusterResetCompleted = "cluster-reset-completed"

// AfterClusterReset runs teardown only after ResetCluster completed in this
// run. The gate ignores the execution mode, so a reset that failed or was
// refused stops the teardown under --continue-on-error too. ResetCluster must
// be a sibling step in the same workflow, or the gate never opens.
func AfterClusterReset(teardown ...automa.Builder) *automa.WorkflowBuilder {
	return automa.NewWorkflowBuilder().WithId("teardown-after-reset").
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			done, ran := stp.State().Global().Bool(clusterResetCompleted)
			switch {
			case !ran:
				// No reset-cluster ran before the gate: a wiring bug.
				return ctx, errx.Decorate(
					errorx.IllegalState.New("no reset-cluster ran before the teardown, so it was not started"),
					reasons.Internal)
			case !done:
				return ctx, errx.Decorate(
					errorx.IllegalState.New("reset-cluster did not complete, so the teardown was not started"),
					reasons.PreconditionNotMet,
					"Fix the reset-cluster failure reported above, then re-run 'solo-provisioner kube cluster uninstall'")
			}
			return ctx, nil
		}).
		Steps(teardown...)
}

// runKubeadmReset keeps kubeadm's output in the logs dir, since a failed
// command's output is not returned. A reset that fails on an unmount has
// already wiped etcd's data while the control plane may still run, so the
// teardown must not go on.
func runKubeadmReset() error {
	logsDir := models.Paths().LogsDir
	logPath := kubeadmResetLogPath()
	script := fmt.Sprintf("mkdir -p %s && %s > %s 2>&1", logsDir, kubeadmResetCommand(), logPath)
	if _, err := runBashScript([]string{script}, ""); err != nil {
		return errx.Decorate(
			errorx.ExternalError.Wrap(err, "kubeadm reset failed, so the rest of the uninstall was not run; the control plane on this host may be partly removed"),
			ReasonHostCommandFailed,
			fmt.Sprintf("Read kubeadm's output in %s: it says what failed", logPath),
			"If it failed to unmount a path under /var/lib/kubelet, stop what holds it ('sudo fuser -vm <path>') or reboot the host, "+
				"then re-run 'solo-provisioner kube cluster uninstall'",
			"Fix what it reports, then re-run 'solo-provisioner kube cluster uninstall'")
	}
	return nil
}

func kubeadmResetLogPath() string {
	return path.Join(models.Paths().LogsDir, "kubeadm-reset.log")
}

// checkControlPlaneStopped fails a reset that exited 0 but left the control
// plane running: through a CRI-O that does not know its containers (restarted
// after a teardown wiped its state, or hung), kubeadm reset stops nothing.
func checkControlPlaneStopped() error {
	start := time.Now()
	procs, scans, err := controlPlaneAfterReset()
	if err != nil {
		return errx.Decorate(
			errorx.Decorate(err, "kubeadm reset finished but could not check for running Kubernetes control-plane processes, "+
				"so the rest of the uninstall was not run"),
			reasons.PreconditionNotMet,
			"Check that /proc is readable, then re-run this command")
	}
	if len(procs) > 0 {
		logx.As().Warn().Strs("processes", procs).Int("scans", scans).Dur("waited", time.Since(start)).
			Msg("Kubernetes control-plane processes still running after kubeadm reset")
		return errx.Decorate(
			errorx.IllegalState.New("kubeadm reset finished but the control plane is still running (%s), "+
				"so the rest of the uninstall was not run", strings.Join(procs, ", ")),
			reasons.PreconditionNotMet,
			fmt.Sprintf("Read kubeadm's output in %s: it shows whether it failed to remove containers", kubeadmResetLogPath()),
			rebootForControlPlaneProcessesHint,
			notThisClusterHint)
	}
	logx.As().Info().Str("processes_checked", controlPlaneProcessPattern()).Int("scans", scans).Dur("waited", time.Since(start)).
		Msg("No Kubernetes control-plane process left running after kubeadm reset")
	return nil
}

// controlPlaneAfterReset scans until no control-plane process is left or
// postResetWait has passed, and returns the last scan and how many it took.
func controlPlaneAfterReset() (procs []string, scans int, err error) {
	deadline := time.Now().Add(postResetWait)
	for {
		scans++
		procs, err = runningControlPlane()
		if err != nil || len(procs) == 0 || !time.Now().Before(deadline) {
			return procs, scans, err
		}
		time.Sleep(postResetPoll)
	}
}

// kubeadmResetCommand resets the control plane on this host through CRI-O.
func kubeadmResetCommand() string {
	return fmt.Sprintf("sudo %s/kubeadm reset --force --cri-socket unix://%s", models.Paths().SandboxBinDir, software.SandboxCrioSocketPath())
}

// resetPlan is what ResetCluster does with this host. The zero value is no
// plan, so a dropped error can never read as "run kubeadm".
type resetPlan int

const (
	resetRun  resetPlan = iota + 1 // kubeadm verified: run kubeadm reset
	resetSkip                      // kubeadm absent and no control plane on host: nothing to reset
)

// planClusterReset decides whether ResetCluster may run kubeadm reset, may
// skip it, or must refuse. Any refusal is returned as a decorated error.
func planClusterReset() (resetPlan, error) {
	err := verifyExecutables("kubeadm")
	if err == nil {
		if err := checkCRIForReset(); err != nil {
			return 0, err
		}
		return resetRun, nil
	}
	kubeadmPath := path.Join(models.Paths().SandboxBinDir, "kubeadm")
	if errorx.IsOfType(err, software.ChecksumError) {
		return 0, errx.Decorate(
			errorx.Decorate(err, "kubeadm failed verification, so the Kubernetes reset was not run"),
			reasons.PreconditionNotMet,
			kubeadmReplaceHints(kubeadmPath, recordedKubeadmVersion(), controlPlaneVersion())...)
	}
	if !errorx.IsOfType(err, software.FileNotFoundError) {
		// Unreadable binary, recorded version or catalog: not a mismatch.
		return 0, errx.Decorate(
			errorx.Decorate(err, "kubeadm could not be verified, so the Kubernetes reset was not run"),
			reasons.PreconditionNotMet,
			fmt.Sprintf("Check that %s and %s are readable, then re-run 'solo-provisioner kube cluster uninstall'",
				kubeadmPath, state.ComponentFilePath(models.Paths().StateDir, state.ComponentSystem)))
	}

	// Without kubeadm the reset cannot run, which is fine only when there is
	// no cluster left to reset.
	cp, procs, checkErr := findControlPlane()
	if checkErr != nil {
		return 0, checkErr
	}
	if len(cp.evidence) == 0 && len(procs) == 0 {
		return resetSkip, nil
	}
	var hints []string
	switch {
	case len(cp.evidence) == 0:
		// Left by a teardown that skipped the reset: nothing for kubeadm to read.
		hints = []string{rebootForControlPlaneProcessesHint, notThisClusterHint}
	case len(procs) > 0:
		hints = kubeadmRestoreHints(kubeadmPath, recordedKubeadmVersion(), cp.version)
	default:
		hints = append(kubeadmRestoreHints(kubeadmPath, recordedKubeadmVersion(), cp.version),
			fmt.Sprintf("If the cluster is already gone ('sudo kubectl --kubeconfig /etc/kubernetes/admin.conf get --raw /readyz' fails "+
				"and 'sudo pgrep -x \"%s\"' prints nothing), remove %s, then re-run 'solo-provisioner kube cluster uninstall'",
				controlPlaneProcessPattern(), strings.Join(cp.evidence, ", ")))
	}
	return 0, errx.Decorate(
		errorx.Decorate(err, "kubeadm is missing and a Kubernetes control plane is still on this host (%s), so the Kubernetes reset was not run",
			strings.Join(append(slices.Clone(cp.evidence), procs...), ", ")),
		reasons.PreconditionNotMet,
		hints...)
}

// findControlPlane returns the control plane's files and its running
// processes, or the decorated error of the check that could not be made.
func findControlPlane() (existingControlPlane, []string, error) {
	cp, err := detectControlPlane(kubernetesConfigDirs())
	if err != nil {
		return cp, nil, controlPlaneCheckError(err)
	}
	procs, err := runningControlPlane()
	if err != nil {
		return cp, nil, errx.Decorate(
			errorx.Decorate(err, "could not check for running Kubernetes control-plane processes, so the Kubernetes reset was not run"),
			reasons.PreconditionNotMet,
			"Check that /proc is readable, then re-run this command")
	}
	return cp, procs, nil
}

// checkCRIForReset refuses a reset that would leave the control plane running:
// with CRI-O down, kubeadm reset cannot stop the containers yet exits 0.
func checkCRIForReset() error {
	socket := software.SandboxCrioSocketPath()
	dialErr := criReachable(socket)
	if dialErr == nil {
		return nil
	}
	cp, procs, err := findControlPlane()
	if err != nil {
		return errorx.Decorate(err, "CRI-O is not reachable at %s", socket)
	}
	if len(cp.evidence) == 0 && len(procs) == 0 {
		return nil
	}
	hints := []string{
		"Start CRI-O with 'sudo systemctl start crio', then re-run 'solo-provisioner kube cluster uninstall'",
		"If it does not start, check 'sudo systemctl status crio' and 'sudo journalctl -u crio'",
		fmt.Sprintf("If CRI-O cannot be started, reboot the host to stop the containers it left, remove %s, "+
			"then re-run 'solo-provisioner kube cluster uninstall'", strings.Join(cp.evidence, ", ")),
	}
	if len(cp.evidence) == 0 {
		// Left by a teardown that skipped the reset, which also removed CRI-O's
		// state: a restarted CRI-O no longer knows these containers.
		hints = []string{rebootForControlPlaneProcessesHint, notThisClusterHint}
	}
	return errx.Decorate(
		errorx.IllegalState.Wrap(dialErr, "CRI-O is not reachable at %s and a Kubernetes control plane is still on this host (%s), so the Kubernetes reset was not run",
			socket, strings.Join(append(slices.Clone(cp.evidence), procs...), ", ")),
		reasons.PreconditionNotMet,
		hints...)
}

// postResetPoll and postResetWait bound the re-scan after a reset: a killed
// process may still be listed until it is reaped.
var (
	postResetPoll = 200 * time.Millisecond
	postResetWait = 5 * time.Second
)

const (
	rebootForControlPlaneProcessesHint = "Reboot the host to stop the control-plane processes left running, " +
		"then re-run 'solo-provisioner kube cluster uninstall'"
	// The scan matches names only, so another Kubernetes or etcd on the host
	// counts too, and a reboot may restart it.
	notThisClusterHint = "If these processes are not this cluster's (another Kubernetes or etcd on this host: " +
		"check them with 'ps -o pid,ppid,args -p <pid>'), stop them, then re-run 'solo-provisioner kube cluster uninstall'"
)

// controlPlaneProcessNames are the control plane's names in /proc/<pid>/comm,
// which the kernel cuts to 15 characters, and their full names.
var controlPlaneProcessNames = []struct{ comm, name string }{
	{"kube-apiserver", "kube-apiserver"},
	{"etcd", "etcd"},
	{"kube-controller", "kube-controller-manager"},
	{"kube-scheduler", "kube-scheduler"},
}

// controlPlaneProcessPattern matches the control plane's comm names, for pgrep -x.
func controlPlaneProcessPattern() string {
	comms := make([]string, 0, len(controlPlaneProcessNames))
	for _, p := range controlPlaneProcessNames {
		comms = append(comms, p.comm)
	}
	return strings.Join(comms, "|")
}

// controlPlaneProcessName is the full name of a control-plane comm, or "".
func controlPlaneProcessName(comm string) string {
	for _, p := range controlPlaneProcessNames {
		if p.comm == comm {
			return p.name
		}
	}
	return ""
}

// controlPlaneProcesses lists the control-plane processes under procDir as
// "<name> (pid <pid>)", as 'pgrep -x' would. Containers outlive a stopped CRI-O
// and removed files, so this finds a control plane the files no longer show.
// Processes that exit mid-scan are skipped.
func controlPlaneProcesses(procDir string) ([]string, error) {
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return nil, errorx.ExternalError.Wrap(err, "failed to list the processes in %s", procDir)
	}
	var found []string
	for _, e := range entries {
		pid := e.Name()
		if _, err := strconv.Atoi(pid); err != nil {
			continue
		}
		comm, running, err := readProcFile(procDir, pid, "comm")
		if err != nil {
			return nil, err
		}
		name := controlPlaneProcessName(strings.TrimSpace(comm))
		if !running || name == "" {
			continue
		}
		found = append(found, fmt.Sprintf("%s (pid %s)", name, pid))
	}
	return found, nil
}

// readProcFile reads one file of a process; running is false when the
// process has exited.
func readProcFile(procDir, pid, name string) (content string, running bool, err error) {
	p := path.Join(procDir, pid, name)
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return "", false, nil
	}
	if err != nil {
		return "", false, errorx.ExternalError.Wrap(err, "failed to read %s", p)
	}
	return string(b), true, nil
}

func controlPlaneCheckError(err error) error {
	return errx.Decorate(
		errorx.Decorate(err, "could not check for a Kubernetes control plane, so the Kubernetes reset was not run"),
		reasons.PreconditionNotMet,
		"Check that /etc/kubernetes is readable, then re-run this command")
}

// CheckClusterResettable returns nil when ResetCluster would run or skip the
// reset, and the error the step would refuse with otherwise. It adds no log
// lines of its own; the kubeadm verification may log.
func CheckClusterResettable() error {
	_, err := planClusterReset()
	return err
}

// recordedKubeadmVersion is kubeadm's recorded version, or "" when none is
// recorded.
func recordedKubeadmVersion() string {
	version, err := readRecordedVersion("kubeadm")
	if err != nil {
		return ""
	}
	return version
}

// controlPlaneVersion is the version of the control plane on this host, or ""
// when unknown. It only shapes hints, so a failed lookup is not an error.
func controlPlaneVersion() string {
	cp, _ := detectControlPlane(kubernetesConfigDirs())
	return cp.version
}

// kubeadmHintVersions picks what the hints name. Verification enforces the
// recorded version when the catalog lists it, and accepts any listed version
// otherwise, so target is the recorded version, else the control plane's.
// other is a version this catalog does not list, for which the operator
// needs another release.
func kubeadmHintVersions(recorded, manifest string) (target, other string) {
	switch {
	case kubeadmVersionInCatalog(recorded):
		return recorded, ""
	case kubeadmVersionInCatalog(manifest):
		return manifest, recorded
	default:
		return "", cmp.Or(recorded, manifest)
	}
}

// kubeadmReplaceHints are for a kubeadm that fails its checksum.
func kubeadmReplaceHints(kubeadmPath, recorded, manifest string) []string {
	hints := []string{fmt.Sprintf("Check '%s': it does not match a known kubeadm release, so it was not run", kubeadmPath)}
	if kubeadmVersionInCatalog(recorded) {
		hints[0] = fmt.Sprintf("Check '%s': it is not the recorded kubeadm %s, so it was not run", kubeadmPath, recorded)
	}
	target, other := kubeadmHintVersions(recorded, manifest)
	switch {
	case target != "":
		hints = append(hints, fmt.Sprintf("Replace it with the official kubeadm %s binary, then re-run 'solo-provisioner kube cluster uninstall'", target))
	case other == "":
		hints = append(hints, "Replace it with the official kubeadm binary for the installed Kubernetes version, then re-run 'solo-provisioner kube cluster uninstall'")
	}
	if other != "" {
		hints = append(hints, otherReleaseHint(other))
	}
	return hints
}

// kubeadmRestoreHints are for a missing kubeadm.
func kubeadmRestoreHints(kubeadmPath, recorded, manifest string) []string {
	var hints []string
	target, other := kubeadmHintVersions(recorded, manifest)
	switch {
	case target != "":
		hints = append(hints, fmt.Sprintf("Restore kubeadm %s with 'sudo curl -fL --create-dirs -o %s https://dl.k8s.io/release/v%s/bin/linux/%s/kubeadm && "+
			"sudo chmod 0755 %s', then re-run 'solo-provisioner kube cluster uninstall'",
			target, kubeadmPath, target, runtime.GOARCH, kubeadmPath))
	case other == "":
		hints = append(hints, fmt.Sprintf("Put the kubeadm of the solo-provisioner release that created this cluster back at %s, "+
			"then re-run 'solo-provisioner kube cluster uninstall'", kubeadmPath))
	}
	if other != "" {
		hints = append(hints, otherReleaseHint(other))
	}
	return hints
}

func otherReleaseHint(version string) string {
	return fmt.Sprintf("Re-run 'solo-provisioner kube cluster uninstall' with a solo-provisioner release whose catalog "+
		"lists kubeadm %s (the one that installed it, or a later one)", version)
}

func kubeadmVersionInCatalog(version string) bool {
	if version == "" {
		return false
	}
	ok, err := software.IsCatalogVersion("kubeadm", version)
	return err == nil && ok
}
