// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"os"
	"path"
	"strings"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	"github.com/joomcode/errorx"
	"helm.sh/helm/v3/pkg/cli/values"

	"github.com/hashgraph/solo-weaver/internal/alloy"
	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/internal/network"
	"github.com/hashgraph/solo-weaver/internal/state"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/pkg/config"
	"github.com/hashgraph/solo-weaver/pkg/helm"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
)

const (
	SetupAlloyStepId                = "setup-alloy"
	PreflightAlloyPhaseId           = "preflight-alloy"
	PreCheckAlloyStepId             = "precheck-alloy"
	CheckAlloyReleasesStepId        = "check-alloy-releases"
	InstallAlloyStepId              = "install-alloy"
	InstallNodeExporterStepId       = "install-node-exporter"
	DeployAlloyConfigStepId         = "deploy-alloy-config"
	DeployBlockNodeMonitoringStepId = "deploy-block-node-monitoring"
	CreateAlloyNamespaceStepId      = "create-alloy-namespace"
	IsAlloyReadyStepId              = "is-alloy-ready"
	IsNodeExporterReadyStepId       = "is-node-exporter-ready"
)

// SetupAlloyStack returns a workflow builder that sets up the complete Alloy observability stack.
// This includes Prometheus Operator CRDs and Grafana Alloy.
// K8s secrets containing passwords for remote endpoints must be pre-created before running this.
// Secrets can be created manually, via ESO/Vault, Terraform, or any other mechanism.
//
// It is a bare container that composes three top-level phases, each of which emits
// phase-level TUI progress (see PreflightAlloy, SetupPrometheusOperatorCRDs, SetupAlloy).
// Mirrors InstallClusterWorkflow in internal/workflows/cluster.go.
func SetupAlloyStack() *automa.WorkflowBuilder {
	return automa.NewWorkflowBuilder().WithId("setup-alloy-stack").Steps(
		PreflightAlloy(),              // Phase 1: verify prerequisites (cluster reachable, K8s secrets, remotes)
		SetupPrometheusOperatorCRDs(), // Phase 2: install CRDs for ServiceMonitor/PodMonitor
		SetupAlloy(),                  // Phase 3: install Alloy with Node Exporter
	)
}

// TeardownAlloyStack returns a workflow builder that tears down the complete Alloy observability stack.
// This removes Grafana Alloy, Node Exporter, and Prometheus Operator CRDs.
func TeardownAlloyStack() *automa.WorkflowBuilder {
	return automa.NewWorkflowBuilder().WithId("teardown-alloy-stack").Steps(
		uninstallAlloy(),
		uninstallNodeExporter(),
		TeardownPrometheusOperatorCRDs(),
	).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Tearing down Alloy observability stack")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to teardown Alloy observability stack")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Alloy observability stack torn down successfully")
		})
}

// PreflightAlloy returns the preflight phase for the Alloy install workflow.
// It wraps the preCheckAlloy prerequisite check as a top-level, phase-level builder so
// the TUI renders it as a named phase boundary (mirrors SetupBlockNode's phase pattern).
func PreflightAlloy() *automa.WorkflowBuilder {
	return automa.NewWorkflowBuilder().WithId(PreflightAlloyPhaseId).Steps(
		preCheckAlloy(),
		checkAlloyReleases(newHelmManager),
		checkNodeExporterPort(newFirewallReader, alloyOnHostNetwork),
	).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().PhaseStart(ctx, stp, "Preflight Checks")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().PhaseFailure(ctx, stp, rpt, "Preflight Checks")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().PhaseCompletion(ctx, stp, rpt, "Preflight Checks")
		})
}

// preCheckAlloy verifies that all prerequisites are in place before installing Alloy.
// This includes verifying that the Kubernetes cluster is reachable, that required K8s
// secrets exist, and that remote endpoints are reachable.
func preCheckAlloy() automa.Builder {
	spec := chartSpec("alloy")
	return automa.NewStepBuilder().WithId(PreCheckAlloyStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			cfg := config.Get().Alloy
			l := logx.As()

			meta := map[string]string{}

			// Pure config validation, so it runs ahead of any cluster access.
			cb, err := alloy.NewConfigBuilder(cfg, config.Get().Profile)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			// Fail fast if the Kubernetes cluster is not reachable. Alloy is a
			// deploy-into-existing-cluster command (like teleport cluster) — it does not
			// bootstrap the cluster. Without this gate a missing/unreachable cluster only
			// surfaces later as a cryptic Helm "Kubernetes cluster unreachable" error.
			if _, reachable := kube.ProbeCluster(); !reachable {
				return automa.StepFailureReport(stp.Id(), automa.WithError(
					errorx.IllegalState.New("Kubernetes cluster is not reachable").
						WithProperty(models.ErrPropertyResolution, []string{
							"Install/verify the cluster before installing Alloy:",
							"  solo-provisioner kube cluster install",
							"Confirm the API server is reachable:",
							"  kubectl cluster-info",
						})))
			}

			// Check if any remotes are configured
			hasRemotes := len(cfg.PrometheusRemotes) > 0 || len(cfg.LokiRemotes) > 0 ||
				cfg.PrometheusURL != "" || cfg.LokiURL != ""

			if hasRemotes {
				k, err := kube.NewClient()
				if err != nil {
					return automa.StepFailureReport(stp.Id(), automa.WithError(
						errorx.ExternalError.Wrap(err, "failed to create kubernetes client")))
				}

				// Verify that required K8s secrets exist with expected keys
				requiredSecrets := cb.RequiredSecrets()
				for secretName, expectedKeys := range requiredSecrets {
					actualKeys, err := k.GetSecretKeys(ctx, spec.Namespace, secretName)
					if err != nil {
						return automa.StepFailureReport(stp.Id(), automa.WithError(
							errorx.ExternalError.Wrap(err, "failed to read K8s Secret %q in namespace %q", secretName, spec.Namespace)))
					}
					if actualKeys == nil {
						return automa.StepFailureReport(stp.Id(), automa.WithError(
							errorx.IllegalState.New("K8s Secret %q not found in namespace %q; expected keys: %v. "+
								"Create the secret before installing Alloy, e.g.: "+
								"kubectl create secret generic %s --namespace=%s --from-literal=<KEY>=<password>",
								secretName, spec.Namespace, expectedKeys, secretName, spec.Namespace)))
					}

					// Check that all expected keys are present in the secret
					actualKeySet := make(map[string]struct{}, len(actualKeys))
					for _, k := range actualKeys {
						actualKeySet[k] = struct{}{}
					}
					var missingKeys []string
					for _, key := range expectedKeys {
						if _, ok := actualKeySet[key]; !ok {
							missingKeys = append(missingKeys, key)
						}
					}
					if len(missingKeys) > 0 {
						return automa.StepFailureReport(stp.Id(), automa.WithError(
							errorx.IllegalState.New("K8s Secret %q in namespace %q is missing required keys: %v; found keys: %v",
								secretName, spec.Namespace, missingKeys, actualKeys)))
					}

					l.Info().Str("name", secretName).Str("namespace", spec.Namespace).Strs("expectedKeys", expectedKeys).Msg("Required K8s Secret found")
				}

				// Check Prometheus remote endpoints reachability
				for _, remote := range cfg.PrometheusRemotes {
					if err := network.CheckEndpointReachable(ctx, remote.URL, 10*time.Second); err != nil {
						return automa.StepFailureReport(stp.Id(), automa.WithError(
							errorx.ExternalError.Wrap(err, "Prometheus remote %q at %s is not reachable", remote.Name, remote.URL)))
					}
					l.Info().Str("name", remote.Name).Str("url", remote.URL).Msg("Prometheus remote is reachable")
				}
				// Legacy single Prometheus remote
				if cfg.PrometheusURL != "" {
					if err := network.CheckEndpointReachable(ctx, cfg.PrometheusURL, 10*time.Second); err != nil {
						return automa.StepFailureReport(stp.Id(), automa.WithError(
							errorx.ExternalError.Wrap(err, "Prometheus remote at %s is not reachable", cfg.PrometheusURL)))
					}
					l.Info().Str("url", cfg.PrometheusURL).Msg("Prometheus remote is reachable")
				}

				// Check Loki remote endpoints reachability
				for _, remote := range cfg.LokiRemotes {
					if err := network.CheckEndpointReachable(ctx, remote.URL, 10*time.Second); err != nil {
						return automa.StepFailureReport(stp.Id(), automa.WithError(
							errorx.ExternalError.Wrap(err, "Loki remote %q at %s is not reachable", remote.Name, remote.URL)))
					}
					l.Info().Str("name", remote.Name).Str("url", remote.URL).Msg("Loki remote is reachable")
				}
				// Legacy single Loki remote
				if cfg.LokiURL != "" {
					if err := network.CheckEndpointReachable(ctx, cfg.LokiURL, 10*time.Second); err != nil {
						return automa.StepFailureReport(stp.Id(), automa.WithError(
							errorx.ExternalError.Wrap(err, "Loki remote at %s is not reachable", cfg.LokiURL)))
					}
					l.Info().Str("url", cfg.LokiURL).Msg("Loki remote is reachable")
				}
			} else {
				l.Info().Msg("No remotes configured; skipping secret and endpoint checks")
			}

			// Log summary of what will be installed
			l.Info().
				Int("prometheusRemotes", len(cfg.PrometheusRemotes)).
				Int("lokiRemotes", len(cfg.LokiRemotes)).
				Bool("monitorBlockNode", cfg.MonitorBlockNode).
				Msg("Alloy prerequisites verified")

			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Checking Alloy prerequisites")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Alloy prerequisites check failed")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Alloy prerequisites verified")
		})
}

// checkAlloyReleases reads the Alloy, Prometheus Operator CRD and node-exporter
// releases before anything is changed. An Alloy release must run a chart
// version this build supports; the other two must be deployed or absent. Any
// other state stops the run here rather than after the ConfigMap is replaced.
func checkAlloyReleases(newManager func() (helm.Manager, error)) automa.Builder {
	return automa.NewStepBuilder().WithId(CheckAlloyReleasesStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			hm, err := newManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			spec, existing, err := resolveDeployedChart(hm, "alloy")
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}
			if _, err := alloy.ChartJSONValues(spec.Version); err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(err, reasons.Internal)))
			}
			for _, name := range []string{"prometheus-operator-crds", "node-exporter"} {
				if _, err := deployedRelease(hm, chartSpec(name)); err != nil {
					return automa.StepFailureReport(stp.Id(), automa.WithError(err))
				}
			}

			meta := map[string]string{"alloyChartVersion": spec.Version}
			if existing {
				meta["alloyInstalled"] = "true"
			}
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Checking existing Alloy releases")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Existing Alloy releases cannot be changed safely")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Existing Alloy releases checked")
		})
}

// manifestApplier is the part of the kube client the Alloy manifest steps use.
type manifestApplier interface {
	ResourceExists(ctx context.Context, apiVersion, kind, namespace, name string) (bool, error)
	ApplyManifest(ctx context.Context, manifestPath string) error
	DeleteManifest(ctx context.Context, manifestPath string) error
}

func newManifestApplier() (manifestApplier, error) {
	k, err := kube.NewClient()
	if err != nil {
		return nil, err
	}
	return k, nil
}

// applyManifestOwned applies a manifest for one object and reports whether the
// object was created by this call rather than updated.
func applyManifestOwned(ctx context.Context, k manifestApplier, manifestPath, apiVersion, kind, namespace, name string) (bool, error) {
	existed, err := k.ResourceExists(ctx, apiVersion, kind, namespace, name)
	if err != nil {
		return false, err
	}
	if err := k.ApplyManifest(ctx, manifestPath); err != nil {
		return false, err
	}
	return !existed, nil
}

// SetupAlloy returns a workflow builder that sets up Grafana Alloy for observability.
func SetupAlloy() *automa.WorkflowBuilder {
	return automa.NewWorkflowBuilder().WithId(SetupAlloyStepId).Steps(
		createAlloyNamespace(),
		installNodeExporter(newHelmManager),
		isNodeExporterPodsReady(),
		deployAlloyConfig(newManifestApplier),
		installAlloy(newHelmManager),
		deployBlockNodeMonitoring(newManifestApplier),
		isAlloyPodsReady(),
	).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().PhaseStart(ctx, stp, "Alloy Deployment")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().PhaseFailure(ctx, stp, rpt, "Alloy Deployment")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().PhaseCompletion(ctx, stp, rpt, "Alloy Deployment")
		})
}

func installNodeExporter(newManager func() (helm.Manager, error)) automa.Builder {
	spec := chartSpec("node-exporter")
	return automa.NewStepBuilder().WithId(InstallNodeExporterStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			l := logx.As()
			hm, err := newManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			meta := map[string]string{}
			// Whatever chart a deployed release runs is left alone: clusters
			// built by earlier releases still run the Bitnami chart.
			rel, err := deployedRelease(hm, spec)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			if rel != nil {
				meta[AlreadyInstalled] = "true"
				l.Info().Msg("Node Exporter is already installed, skipping installation")
				return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
			}

			localChart, err := hm.PullAndVerify(ctx, chartDownloadsDir(), spec.Chart, spec.Version, spec.Algorithm, spec.Checksum)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			_, err = hm.InstallChart(
				ctx,
				spec.Release,
				localChart,
				"",
				spec.Namespace,
				helm.InstallChartOptions{
					ValueOpts:       alloy.NodeExporterHelmValues(),
					CreateNamespace: true,
					Atomic:          true,
					Wait:            true,
					Timeout:         helm.DefaultTimeout,
				},
			)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			meta[InstalledByThisStep] = "true"
			stp.State().Local().Set(InstalledByThisStep, true)

			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
		}).
		WithRollback(func(ctx context.Context, stp automa.Step) *automa.Report {
			if v, _ := stp.State().Local().Bool(InstalledByThisStep); v == false {
				return automa.StepSkippedReport(stp.Id())
			}

			hm, err := newManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			err = hm.UninstallChart(spec.Release, spec.Namespace)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Installing Node Exporter")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to install Node Exporter")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Node Exporter installed successfully")
		})
}

func isNodeExporterPodsReady() automa.Builder {
	spec := chartSpec("node-exporter")
	return automa.NewStepBuilder().WithId(IsNodeExporterReadyStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			k, err := kube.NewClient()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			meta := map[string]string{}
			// wait for node-exporter pods to be ready
			err = k.WaitForResources(ctx, kube.KindPod, spec.Namespace, kube.IsPodReady, 5*time.Minute, kube.WaitOptions{NamePrefix: alloy.NodeExporterAppName})
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			meta[IsReady] = "true"
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Verifying Node Exporter readiness")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Node Exporter is not ready")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Node Exporter is ready")
		})
}

func createAlloyNamespace() automa.Builder {
	return automa.NewStepBuilder().WithId(CreateAlloyNamespaceStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			k, err := kube.NewClient()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			// Create namespace manifest using template
			namespaceManifestPath := path.Join(models.Paths().TempDir, "alloy-namespace.yaml")
			namespaceManifest, err := alloy.NamespaceManifest()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			err = os.WriteFile(namespaceManifestPath, []byte(namespaceManifest), models.DefaultFilePerm)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			err = k.ApplyManifest(ctx, namespaceManifestPath)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			meta := map[string]string{}
			meta[InstalledByThisStep] = "true"
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Creating Alloy namespace")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to create Alloy namespace")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Alloy namespace created successfully")
		})
}

func installAlloy(newManager func() (helm.Manager, error)) automa.Builder {
	defaults := chartSpec("alloy")
	return automa.NewStepBuilder().WithId(InstallAlloyStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			cfg := config.Get().Alloy

			l := logx.As()
			hm, err := newManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			meta := map[string]string{}

			// An existing release is reconfigured at the chart version it runs,
			// never moved to the catalog default.
			spec, existing, err := resolveDeployedChart(hm, "alloy")
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}
			chartValues, err := alloy.ChartJSONValues(spec.Version)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(err, reasons.Internal)))
			}

			if existing {
				l.Info().Str("chartVersion", spec.Version).Msg("Grafana Alloy is already installed, reconfiguring it at its chart version")
			} else {
				l.Info().Str("chartVersion", spec.Version).Msg("Installing Grafana Alloy")
			}

			_, err = hm.AddRepo(spec.RepoAlias, spec.Repo, helm.RepoAddOptions{})
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			localChart, err := hm.PullAndVerify(ctx, chartDownloadsDir(), spec.Chart, spec.Version, spec.Algorithm, spec.Checksum)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			// Build config to check if host network is needed
			cb, err := alloy.NewConfigBuilder(cfg, config.Get().Profile)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}
			useHostNetwork := cb.ShouldUseHostNetwork()

			// Prepare helm values
			helmValues := alloy.BaseHelmValues()

			// Add environment variables for all configured remotes
			envVars := alloy.BuildHelmEnvVars(cfg)
			helmValues = append(helmValues, envVars...)

			// Enable hostNetwork if needed for localhost access
			if useHostNetwork {
				helmValues = append(helmValues, alloy.HostNetworkHelmValues()...)
				l.Info().Msg("Enabling hostNetwork for Alloy to access localhost services")
			}

			_, err = hm.DeployChart(
				ctx,
				spec.Release,
				localChart,
				"",
				spec.Namespace,
				helm.DeployChartOptions{
					ValueOpts: &values.Options{
						Values:     helmValues,
						JSONValues: chartValues,
					},
					CreateNamespace: true,
					Atomic:          true,
					Wait:            true,
					Timeout:         helm.DefaultTimeout,
				},
			)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			meta["chartVersion"] = spec.Version
			// Rollback may only uninstall a release this run created.
			if existing {
				meta["upgraded"] = "true"
			} else {
				meta[InstalledByThisStep] = "true"
				stp.State().Local().Set(InstalledByThisStep, true)
			}

			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
		}).
		WithRollback(func(ctx context.Context, stp automa.Step) *automa.Report {
			if v, _ := stp.State().Local().Bool(InstalledByThisStep); v == false {
				return automa.StepSkippedReport(stp.Id())
			}

			hm, err := newManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			err = hm.UninstallChart(defaults.Release, defaults.Namespace)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Installing Grafana Alloy")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to install Grafana Alloy")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Grafana Alloy installed successfully")
		})
}

func deployAlloyConfig(newClient func() (manifestApplier, error)) automa.Builder {
	return automa.NewStepBuilder().WithId(DeployAlloyConfigStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			cfg := config.Get().Alloy
			meta := map[string]string{}

			l := logx.As()
			k, err := newClient()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			// Build config using the alloy package
			cb, err := alloy.NewConfigBuilder(cfg, config.Get().Profile)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			// Render Alloy configuration modules
			modules, err := alloy.RenderModularConfigs(cb)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}
			moduleNames := alloy.GetModuleNames(modules)

			// Log which modules are being installed
			l.Info().
				Strs("modules", moduleNames).
				Str("clusterName", cb.ClusterName()).
				Bool("monitorBlockNode", cb.MonitorBlockNode()).
				Msg("Alloy configuration modules")

			// Create ConfigMap manifest with multiple .alloy files
			configMapManifest, err := alloy.ConfigMapManifest(modules)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			// Write manifest to temp file for kubectl apply
			configMapManifestPath := path.Join(models.Paths().TempDir, "alloy-configmap.yaml")
			err = os.WriteFile(configMapManifestPath, []byte(configMapManifest), models.DefaultFilePerm)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			created, err := applyManifestOwned(ctx, k, configMapManifestPath, "v1", "ConfigMap", chartSpec("alloy").Namespace, alloy.ConfigMapName)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			meta["modules"] = strings.Join(moduleNames, ",")
			// Rollback deletes the ConfigMap only if this run created it. An
			// existing one keeps the new content: its old content is not saved.
			if created {
				meta[InstalledByThisStep] = "true"
				stp.State().Local().Set(InstalledByThisStep, true)
				stp.State().Local().Set("configMapManifestPath", configMapManifestPath)
			} else {
				meta["updated"] = "true"
			}

			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
		}).
		WithRollback(func(ctx context.Context, stp automa.Step) *automa.Report {
			if v, _ := stp.State().Local().Bool(InstalledByThisStep); v == false {
				return automa.StepSkippedReport(stp.Id())
			}

			k, err := newClient()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			var configMapManifestPath string
			if v, ok := stp.State().Local().String("configMapManifestPath"); ok {
				configMapManifestPath = v
			}

			if configMapManifestPath != "" {
				err = k.DeleteManifest(ctx, configMapManifestPath)
				if err != nil {
					return automa.StepFailureReport(stp.Id(), automa.WithError(err))
				}
			}

			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Deploying Alloy configuration")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to deploy Alloy configuration")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Alloy configuration deployed successfully")
		})
}

// deployBlockNodeMonitoring deploys the ServiceMonitor resource for block-node metrics discovery.
// This step assumes the ServiceMonitor CRD has already been installed (for example via the
// Prometheus Operator CRDs workflow). Block-node log collection uses file-based discovery
// (loki.source.file) instead of the PodLogs CRD, so no PodLogs resource is needed.
func deployBlockNodeMonitoring(newClient func() (manifestApplier, error)) automa.Builder {
	return automa.NewStepBuilder().WithId(DeployBlockNodeMonitoringStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			cfg := config.Get().Alloy
			l := logx.As()
			meta := map[string]string{}

			cb, err := alloy.NewConfigBuilder(cfg, config.Get().Profile)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			if !cb.MonitorBlockNode() {
				l.Info().Msg("Block node monitoring not enabled; skipping ServiceMonitor deployment")
				return automa.StepSkippedReport(stp.Id())
			}

			k, err := newClient()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			// Discover block node namespace from Helm
			blockNodeNamespace, err := state.GetBlockNodeNamespace()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errorx.ExternalError.Wrap(err, "failed to discover block node namespace")))
			}
			if blockNodeNamespace == "" {
				l.Warn().Msg("Block node monitoring enabled but block node not found; skipping ServiceMonitor deployment")
				return automa.StepSkippedReport(stp.Id())
			}

			// Deploy ServiceMonitor for metrics discovery
			serviceMonitorManifest, err := alloy.BlockNodeServiceMonitorManifest(blockNodeNamespace)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}
			serviceMonitorPath := path.Join(models.Paths().TempDir, "block-node-servicemonitor.yaml")
			err = os.WriteFile(serviceMonitorPath, []byte(serviceMonitorManifest), models.DefaultFilePerm)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			created, err := applyManifestOwned(ctx, k, serviceMonitorPath, "monitoring.coreos.com/v1", "ServiceMonitor", blockNodeNamespace, alloy.BlockNodeServiceMonitorName)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			l.Info().Str("namespace", blockNodeNamespace).Msg("Block Node ServiceMonitor deployed for metrics discovery")

			// Rollback deletes the ServiceMonitor only if this run created it.
			if created {
				meta[InstalledByThisStep] = "true"
				stp.State().Local().Set(InstalledByThisStep, true)
				stp.State().Local().Set("serviceMonitorPath", serviceMonitorPath)
			} else {
				meta["updated"] = "true"
			}
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
		}).
		WithRollback(func(ctx context.Context, stp automa.Step) *automa.Report {
			if v, _ := stp.State().Local().Bool(InstalledByThisStep); v == false {
				return automa.StepSkippedReport(stp.Id())
			}

			k, err := newClient()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			// Clean up ServiceMonitor if it was deployed
			var serviceMonitorPath string
			if v, ok := stp.State().Local().String("serviceMonitorPath"); ok {
				serviceMonitorPath = v
			}

			if serviceMonitorPath != "" {
				_ = k.DeleteManifest(ctx, serviceMonitorPath) // Ignore error - may not exist
			}

			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Deploying Block Node monitoring resources")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to deploy Block Node monitoring resources")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Block Node monitoring resources deployed successfully")
		})
}

func isAlloyPodsReady() automa.Builder {
	spec := chartSpec("alloy")
	return automa.NewStepBuilder().WithId(IsAlloyReadyStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {

			k, err := kube.NewClient()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			meta := map[string]string{}
			// wait for alloy pods to be ready
			err = k.WaitForResources(ctx, kube.KindPod, spec.Namespace, kube.IsPodReady, 5*time.Minute, kube.WaitOptions{NamePrefix: "grafana-alloy"})
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			meta[IsReady] = "true"
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Verifying Alloy readiness")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Alloy is not ready")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Alloy is ready")
		})
}

// uninstallAlloy removes the Grafana Alloy installation
func uninstallAlloy() automa.Builder {
	spec := chartSpec("alloy")
	return automa.NewStepBuilder().WithId("uninstall-alloy").
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			l := logx.As()
			hm, err := newHelmManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			meta := map[string]string{}
			isInstalled, err := hm.IsInstalled(spec.Release, spec.Namespace)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			if !isInstalled {
				l.Info().Msg("Grafana Alloy is not installed, skipping uninstallation")
				return automa.StepSkippedReport(stp.Id())
			}

			err = hm.UninstallChart(spec.Release, spec.Namespace)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			meta["uninstalled"] = "true"
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Uninstalling Grafana Alloy")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to uninstall Grafana Alloy")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Grafana Alloy uninstalled successfully")
		})
}

// uninstallNodeExporter removes the Node Exporter installation
func uninstallNodeExporter() automa.Builder {
	spec := chartSpec("node-exporter")
	return automa.NewStepBuilder().WithId("uninstall-node-exporter").
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			l := logx.As()
			hm, err := newHelmManager()
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			meta := map[string]string{}
			isInstalled, err := hm.IsInstalled(spec.Release, spec.Namespace)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			if !isInstalled {
				l.Info().Msg("Node Exporter is not installed, skipping uninstallation")
				return automa.StepSkippedReport(stp.Id())
			}

			err = hm.UninstallChart(spec.Release, spec.Namespace)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(err))
			}

			meta["uninstalled"] = "true"
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(meta))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Uninstalling Node Exporter")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to uninstall Node Exporter")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Node Exporter uninstalled successfully")
		})
}
