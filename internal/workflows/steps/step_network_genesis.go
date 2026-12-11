// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	operatorv1alpha1 "github.com/hashgraph/solo-operator/api/v1alpha1"
	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	CheckGossipFqdnAllowedStepId    = "check-gossip-fqdn-allowed"
	EnsureNetworkGenesisStepId      = "ensure-network-genesis"
	WaitNetworkGenesisStepId        = "wait-network-genesis"
	WaitConsensusNetworkReadyStepId = "wait-consensus-network-ready"
	NetworkGenesisName              = "network-genesis"
	NetworkGenesisConfigMapName     = "genesis-config"
	networkGenesisPollInterval      = 5 * time.Second
	networkGenesisDefaultOpIDFmt    = "genesis-%s"
	gossipFqdnRestrictedKey         = "nodes.gossipFqdnRestricted"
)

// CheckGossipFqdnAllowed fails discovery genesis early unless every node's
// application.properties sets nodes.gossipFqdnRestricted=false. Discovery writes
// cluster-DNS gossip endpoints, and the network rejects them at genesis otherwise.
func CheckGossipFqdnAllowed(namespace string, provider CapsuleKubeProvider) automa.Builder {
	return automa.NewStepBuilder().WithId(CheckGossipFqdnAllowedStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			kc, err := provider(ctx)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "cannot connect to Kubernetes cluster"),
					reasons.PreconditionNotMet,
					"Verify your kubeconfig and that 'kubectl get nodes' works")))
			}

			list, err := kc.List(ctx, kube.KindConsensusCapsule, namespace, kube.WaitOptions{})
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.ExternalError.Wrap(err, "failed to list ConsensusCapsules in namespace %s", namespace),
					reasons.PreconditionNotMet,
					fmt.Sprintf("Check cluster access: kubectl -n %s get consensuscapsules", namespace))))
			}

			apiVersion := kube.SoloOperatorGroup + "/" + kube.SoloOperatorVersion
			var restricted, refs []string
			for i := range list.Items {
				item := &list.Items[i]
				// The operator uses spec.internalAddress as the gossip host when set; an IP needs no FQDN.
				if addr, _, _ := unstructured.NestedString(item.Object, "spec", "internalAddress"); net.ParseIP(addr) != nil {
					continue
				}
				ref := applicationPropertiesRef(item)
				content, err := kc.GetResourceNestedString(ctx, apiVersion, "ApplicationProperties", namespace, ref, "spec", "content")
				if err != nil {
					return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
						errorx.ExternalError.Wrap(err, "failed to read ApplicationProperties %s", ref),
						reasons.PreconditionNotMet,
						fmt.Sprintf("Check cluster access: kubectl -n %s get applicationproperties %s", namespace, ref))))
				}
				value, found := propertyValue(content, gossipFqdnRestrictedKey)
				if !found || !strings.EqualFold(value, "false") {
					if !found {
						value = "unset, network default true"
					}
					restricted = append(restricted, fmt.Sprintf("%s (%s)", item.GetName(), value))
					refs = append(refs, ref)
				}
			}

			if len(restricted) > 0 {
				sort.Strings(restricted)
				sort.Strings(refs)
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.New("discovery genesis writes cluster-DNS gossip endpoints, but %s is not false for: %s",
						gossipFqdnRestrictedKey, strings.Join(restricted, ", ")),
					reasons.PreconditionNotMet,
					fmt.Sprintf("Add %s=false to data/config/application.properties in the deployment package, then re-run 'consensus node install' for each node", gossipFqdnRestrictedKey),
					"Or run genesis with --genesis-file: a pre-built genesis whose gossip endpoints are IPs and whose keys match the installed nodes",
					fmt.Sprintf("Inspect the deployed value: kubectl -n %s get applicationproperties %s -o jsonpath='{.spec.content}'", namespace, refs[0]))))
			}
			return automa.StepSuccessReport(stp.Id())
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, "Checking that the nodes allow cluster-DNS gossip endpoints")
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Nodes do not allow cluster-DNS gossip endpoints")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Nodes allow cluster-DNS gossip endpoints")
		})
}

// applicationPropertiesRef returns the capsule's ApplicationProperties CR name,
// falling back to the name derived from spec.nodeId.
func applicationPropertiesRef(capsule *unstructured.Unstructured) string {
	if ref, _, _ := unstructured.NestedString(capsule.Object, "spec", "applicationPropertiesRef"); ref != "" {
		return ref
	}
	nodeID, _, _ := unstructured.NestedInt64(capsule.Object, "spec", "nodeId")
	return models.ConsensusConfigCRName(models.ConsensusNodeScope(nodeID), models.ConfigKeyAppProperties)
}

// propertyValue returns the last value of key in Java properties content.
// Separators are '=', ':' or whitespace; '#' and '!' lines are comments.
func propertyValue(content, key string) (string, bool) {
	value, found := "", false
	for line := range strings.SplitSeq(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == '!' {
			continue
		}
		i := strings.IndexAny(line, "=: \t")
		if i < 0 || line[:i] != key {
			continue
		}
		rest := strings.TrimLeft(line[i:], " \t")
		if rest != "" && (rest[0] == '=' || rest[0] == ':') {
			rest = rest[1:]
		}
		value, found = strings.TrimSpace(rest), true
	}
	return value, found
}

// EnsureNetworkGenesis creates the orbit's NetworkGenesis CR so the operator
// generates genesis-network.json. When genesisNetworkJSON is non-empty (a
// pre-built genesis from the deployment package) it is written verbatim,
// skipping the operator's roster discovery; when empty the operator discovers
// the roster from the ConsensusCapsules in the namespace.
func EnsureNetworkGenesis(namespace, orbit, genesisNetworkJSON string, provider CapsuleKubeProvider) automa.Builder {
	return automa.NewStepBuilder().WithId(EnsureNetworkGenesisStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			kc, err := provider(ctx)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "cannot connect to Kubernetes cluster"),
					reasons.PreconditionNotMet,
					"Verify your kubeconfig and that 'kubectl get nodes' works")))
			}

			alreadyExists, _ := kc.ResourceExists(ctx,
				kube.SoloOperatorAPIVersion,
				string(kube.KindNetworkGenesis), namespace, NetworkGenesisName)

			ng := &operatorv1alpha1.NetworkGenesis{
				TypeMeta: metav1.TypeMeta{
					APIVersion: kube.SoloOperatorAPIVersion,
					Kind:       string(kube.KindNetworkGenesis),
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      NetworkGenesisName,
					Namespace: namespace,
				},
				Spec: operatorv1alpha1.NetworkGenesisSpec{
					Orbit:              orbit,
					OperationID:        fmt.Sprintf(networkGenesisDefaultOpIDFmt, orbit),
					GenesisNetworkJSON: genesisNetworkJSON,
				},
			}

			if err := kc.ApplyTyped(ctx, ng); err != nil {
				// A 403 admission-policy / RBAC denial already carries the operator's
				// most actionable line verbatim (see kube.ApplyTyped, which classifies
				// it as RejectedOperation). Surface it at the top level with a targeted
				// hint instead of re-burying it under a generic "failed to apply" wrapper.
				if errorx.IsOfType(err, errorx.RejectedOperation) {
					return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
						err,
						reasons.PreconditionNotMet,
						fmt.Sprintf("The cluster's admission policy rejected the request; confirm --namespace %q is the intended orbit and matches spec.orbit", namespace),
						fmt.Sprintf("Inspect the operator's admission policy: kubectl get validatingadmissionpolicybindings; check the solo-operator logs in namespace %s", namespace))))
				}
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "failed to apply NetworkGenesis for orbit %s", orbit),
					reasons.PreconditionNotMet,
					"Verify cluster connectivity and that your kubeconfig has RBAC to create solo-operator NetworkGenesis CRs")))
			}

			source := "cluster discovery"
			if genesisNetworkJSON != "" {
				source = "deployment package (pre-built genesis-network.json)"
			}
			if alreadyExists {
				logx.As().Info().Str("orbit", orbit).Msg("NetworkGenesis already exists, no changes")
			} else {
				logx.As().Info().Str("orbit", orbit).Str("source", source).Msg("NetworkGenesis created")
			}
			return automa.StepSuccessReport(stp.Id(), automa.WithMetadata(map[string]string{
				InstalledByThisStep: "true",
			}))
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, fmt.Sprintf("Creating NetworkGenesis for orbit %s", orbit))
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Failed to create NetworkGenesis")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "NetworkGenesis created")
		})
}

// WaitConsensusNetworkReady polls every ConsensusCapsule in the namespace until
// each node meant to run reaches Active; nodes held stopped are reported, not awaited.
// It fails fast if any capsule reports Failed and times out otherwise. Live per-node
// phases are surfaced via StepDetail so the operator can watch the network converge
// (and see a stuck node, e.g. an ImagePullBackOff, as a timeout rather than a silent
// hang). Install does not wait for readiness, so this is the only readiness wait; it
// needs no node IDs — it discovers the capsules from the cluster. A capsule whose
// current spec the operator has not read shows as "not reconciled yet" and is not ready.
func WaitConsensusNetworkReady(namespace string, provider CapsuleKubeProvider, timeout time.Duration) automa.Builder {
	return automa.NewStepBuilder().WithId(WaitConsensusNetworkReadyStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			kc, err := provider(ctx)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "cannot connect to Kubernetes cluster"),
					reasons.PreconditionNotMet,
					"Verify your kubeconfig and that 'kubectl get nodes' works")))
			}

			deadline := time.Now().Add(timeout)
			ticker := time.NewTicker(networkGenesisPollInterval)
			defer ticker.Stop()
			// Capsules not reconciled at the last check; they add the operator-log hint on timeout.
			var unreconciled []string

			checkOnce := func() (done bool, rpt *automa.Report) {
				list, err := kc.List(ctx, kube.KindConsensusCapsule, namespace, kube.WaitOptions{})
				if err != nil {
					notify.As().StepDetail(ctx, stp, "waiting for consensus capsules…")
					return false, nil
				}
				if list == nil || len(list.Items) == 0 {
					notify.As().StepDetail(ctx, stp, "no ConsensusCapsules found in namespace yet…")
					return false, nil
				}

				// Pull the pods once so a not-yet-ready node's detail can show WHY
				// (Pulling / ImagePullBackOff / PodInitializing / crash), instead of a
				// bare phase. Best-effort: a list error just omits the annotation.
				podList, _ := kc.List(ctx, kube.KindPod, namespace, kube.WaitOptions{})

				// Nodes held stopped (Manual without a start, or `consensus node stop`)
				// are reported, not awaited; see consensusStopIntended.
				// A node is ready only at phase Active (pod Ready + platform ACTIVE);
				// Running is transient (pod up, e.g. the uc sidecar started) and would
				// be a false positive while the main container is still pulling.
				expected := 0
				ready := 0
				held := 0
				var failed []string
				details := make([]string, 0, len(list.Items))
				unreconciled = unreconciled[:0]
				for i := range list.Items {
					item := &list.Items[i]
					name := item.GetName()
					if !capsuleReconciled(item) {
						expected++
						unreconciled = append(unreconciled, name)
						details = append(details, fmt.Sprintf("%s=%s", name, capsuleNotReconciledLabel))
						continue
					}
					phase, _, _ := unstructured.NestedString(item.Object, "status", "phase")
					if phase == "" {
						phase = string(operatorv1alpha1.PhasePending)
					}
					policy, _, _ := unstructured.NestedString(item.Object, "spec", "startPolicy")
					desired, _, _ := unstructured.NestedString(item.Object, "spec", "desiredRunState")

					if consensusStopIntended(policy, desired) {
						held++
						details = append(details, fmt.Sprintf("%s=%s(held stopped)", name, phase))
						continue
					}

					expected++
					detail := fmt.Sprintf("%s=%s", name, phase)
					switch operatorv1alpha1.Phase(phase) {
					case operatorv1alpha1.PhaseActive:
						ready++
					case operatorv1alpha1.PhaseFailed:
						failed = append(failed, name)
					default:
						if issues := podContainerIssues(podList, name); issues != "" {
							detail += " [" + issues + "]"
						}
					}
					details = append(details, detail)
				}
				sort.Strings(details)
				notify.As().StepDetail(ctx, stp, fmt.Sprintf("nodes ready %d/%d (held stopped %d) — %s", ready, expected, held, strings.Join(details, " ")))

				if len(failed) > 0 {
					sort.Strings(failed)
					return true, automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
						errorx.IllegalState.New("consensus capsule(s) %s reached phase Failed", strings.Join(failed, ", ")),
						reasons.PreconditionNotMet,
						fmt.Sprintf("Inspect the failed node(s): kubectl -n %s describe consensuscapsule %s", namespace, failed[0]),
						"Check the solo-operator logs and the consensus node pod logs in that namespace")))
				}
				// Ready when every node meant to run is up. All held stopped
				// (expected==0) settles at once: there is nothing to wait for.
				if ready == expected {
					return true, automa.StepSuccessReport(stp.Id(), automa.WithMetadata(map[string]string{
						"nodesReady":       fmt.Sprintf("%d", ready),
						"heldStoppedNodes": fmt.Sprintf("%d", held),
					}))
				}
				return false, nil
			}

			if done, rpt := checkOnce(); done {
				return rpt
			}
			for {
				select {
				case <-ctx.Done():
					return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
						errorx.IllegalState.Wrap(ctx.Err(), "cancelled while waiting for consensus nodes to become ready"),
						reasons.PreconditionNotMet,
						fmt.Sprintf("Check node status: kubectl -n %s get consensuscapsules", namespace))))
				case <-ticker.C:
					if done, rpt := checkOnce(); done {
						return rpt
					}
					if time.Now().After(deadline) {
						return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
							errorx.IllegalState.New("timed out after %s waiting for all consensus nodes to become Active", timeout),
							reasons.PreconditionNotMet,
							networkReadyTimeoutHints(namespace, unreconciled)...)))
					}
				}
			}
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, fmt.Sprintf("Waiting for consensus nodes to become Active (timeout %s)", timeout))
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Consensus nodes did not all become ready")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, networkReadyMessage(rpt))
		})
}

// networkReadyTimeoutHints puts the operator-log hint first when a capsule is not
// reconciled: then the operator, not the pod, is the cause.
func networkReadyTimeoutHints(namespace string, unreconciled []string) []string {
	hints := make([]string, 0, 5)
	if len(unreconciled) > 0 {
		names := append([]string(nil), unreconciled...)
		sort.Strings(names)
		hints = append(hints, fmt.Sprintf("The solo-operator has not reconciled %s; read the operator log: kubectl -n %s logs deploy/%s",
			strings.Join(names, ", "), operatorNamespace, operatorDeploymentName))
	}
	return append(hints,
		fmt.Sprintf("Check node status: kubectl -n %s get consensuscapsules", namespace),
		fmt.Sprintf("Inspect a stuck node's pod: kubectl -n %s get pods; kubectl -n %s describe pod <pod>", namespace, namespace),
		"A node stuck pulling images needs a registry pull secret; increase --ready-timeout if it just needs more time (image pull, event replay)",
		"Nodes held stopped (Manual start policy, or 'consensus node stop') are not awaited; start one with 'consensus node start'")
}

// networkReadyMessage names the held-stopped nodes, so an all-stopped network
// does not read as "all Active".
func networkReadyMessage(rpt *automa.Report) string {
	if rpt == nil {
		return "All consensus nodes are Active"
	}
	held := rpt.Metadata["heldStoppedNodes"]
	if held == "" || held == "0" {
		return "All consensus nodes are Active"
	}
	return fmt.Sprintf("Consensus nodes Active: %s (held stopped: %s, not awaited)", rpt.Metadata["nodesReady"], held)
}

// podContainerIssues returns a compact summary of the not-healthy container states
// for the pod(s) belonging to capsuleName (matched by name prefix, e.g. pod
// "<capsule>-0" for capsule "<capsule>"). It reports init and main containers that
// are waiting (Pulling, ImagePullBackOff, PodInitializing, …) or terminated with a
// non-Completed reason, so a stuck node explains itself. Healthy/ready containers
// are omitted. Returns "" when nothing noteworthy (or no pod) is found.
func podContainerIssues(podList *unstructured.UnstructuredList, capsuleName string) string {
	if podList == nil {
		return ""
	}
	var parts []string
	for i := range podList.Items {
		pod := &podList.Items[i]
		if !strings.HasPrefix(pod.GetName(), capsuleName) {
			continue
		}
		parts = append(parts, containerIssues(pod, "initContainerStatuses")...)
		parts = append(parts, containerIssues(pod, "containerStatuses")...)
	}
	return strings.Join(parts, " ")
}

// containerIssues extracts "<container>:<reason>" for each container in the pod's
// status.<field> that is waiting or terminated abnormally.
func containerIssues(pod *unstructured.Unstructured, field string) []string {
	statuses, found, _ := unstructured.NestedSlice(pod.Object, "status", field)
	if !found {
		return nil
	}
	var out []string
	for _, s := range statuses {
		m, ok := s.(map[string]any)
		if !ok {
			continue
		}
		cname, _, _ := unstructured.NestedString(m, "name")
		if reason, ok, _ := unstructured.NestedString(m, "state", "waiting", "reason"); ok && reason != "" {
			out = append(out, fmt.Sprintf("%s:%s", cname, reason))
			continue
		}
		if reason, ok, _ := unstructured.NestedString(m, "state", "terminated", "reason"); ok && reason != "" && reason != "Completed" {
			out = append(out, fmt.Sprintf("%s:%s", cname, reason))
		}
	}
	return out
}

// WaitNetworkGenesisReady polls until the operator has produced the genesis
// ConfigMap (genesis-config) for the orbit — the signal that genesis-network.json
// is generated and the consensus nodes' genesis-init containers can proceed.
func WaitNetworkGenesisReady(namespace string, provider CapsuleKubeProvider, timeout time.Duration) automa.Builder {
	return automa.NewStepBuilder().WithId(WaitNetworkGenesisStepId).
		WithExecute(func(ctx context.Context, stp automa.Step) *automa.Report {
			kc, err := provider(ctx)
			if err != nil {
				return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
					errorx.IllegalState.Wrap(err, "cannot connect to Kubernetes cluster"),
					reasons.PreconditionNotMet,
					"Verify your kubeconfig and that 'kubectl get nodes' works")))
			}

			deadline := time.Now().Add(timeout)
			ticker := time.NewTicker(networkGenesisPollInterval)
			defer ticker.Stop()

			check := func() (bool, error) {
				return kc.ResourceExists(ctx, "v1", "ConfigMap", namespace, NetworkGenesisConfigMapName)
			}

			if ok, _ := check(); ok {
				return automa.StepSuccessReport(stp.Id())
			}
			for {
				select {
				case <-ctx.Done():
					return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
						errorx.IllegalState.Wrap(ctx.Err(), "cancelled while waiting for genesis ConfigMap %q", NetworkGenesisConfigMapName),
						reasons.PreconditionNotMet,
						fmt.Sprintf("Check the NetworkGenesis status: kubectl -n %s get networkgenesis %s -o yaml", namespace, NetworkGenesisName))))
				case <-ticker.C:
					if ok, _ := check(); ok {
						return automa.StepSuccessReport(stp.Id())
					}
					notify.As().StepDetail(ctx, stp, "waiting for the operator to generate genesis-network.json…")
					if time.Now().After(deadline) {
						return automa.StepFailureReport(stp.Id(), automa.WithError(errx.Decorate(
							errorx.IllegalState.New("timed out after %s waiting for genesis ConfigMap %q", timeout, NetworkGenesisConfigMapName),
							reasons.PreconditionNotMet,
							fmt.Sprintf("Check the NetworkGenesis status: kubectl -n %s get networkgenesis %s -o yaml", namespace, NetworkGenesisName),
							"Confirm at least one ConsensusCapsule exists in the namespace (or a genesis was provided) and the solo-operator is running")))
					}
				}
			}
		}).
		WithPrepare(func(ctx context.Context, stp automa.Step) (context.Context, error) {
			notify.As().StepStart(ctx, stp, fmt.Sprintf("Waiting for network genesis (timeout %s)", timeout))
			return ctx, nil
		}).
		WithOnFailure(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepFailure(ctx, stp, rpt, "Network genesis not generated")
		}).
		WithOnCompletion(func(ctx context.Context, stp automa.Step, rpt *automa.Report) {
			notify.As().StepCompletion(ctx, stp, rpt, "Network genesis generated")
		})
}
