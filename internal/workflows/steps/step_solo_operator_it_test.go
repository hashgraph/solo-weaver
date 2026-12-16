// SPDX-License-Identifier: Apache-2.0

// Integration tests for the pinned solo-operator against a live cluster.
//
// Build Tag: require_cluster
// Naming Convention: All tests are prefixed with TestWithCluster_
//
// These tests run in Phase 3 of the Taskfile `test:integration:verbose` task,
// after the cluster has been created in Phase 2. See internal/workflows/cluster_it_test.go
// for the full execution flow documentation.
//
// To run standalone: go test -v -tags='require_cluster' -run '^TestWithCluster_SoloOperator' ./internal/workflows/steps/...

//go:build require_cluster

package steps

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/automa-saga/automa"
	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	// The Orbit admission policy requires the Orbit name to equal the namespace.
	reconcileTestNamespace = "weaver-it-reconcile"
	operatorServiceAccount = "system:serviceaccount:" + operatorNamespace + ":solo-operator"
	capsuleReconcileWait   = 3 * time.Minute
)

// operatorDelegatedRules are the rules the operator puts in each node's UC Role.
// Copied from the solo-operator chart _rbac_rules.tpl; a failure names the missing rule.
var operatorDelegatedRules = []struct {
	resources []string
	verbs     []string
}{
	{
		resources: []string{
			"apipermissionproperties", "applicationoverrideproperties", "applicationproperties",
			"blocknodesconfigs", "bootstrapproperties", "feeschedules", "log4j2configs",
			"nodepropertiesconfigs", "nodesettings", "simplefeesschedules", "throttlesconfigs",
		},
		verbs: []string{"create"},
	},
	{
		resources: []string{
			"networkupgradeexecutes", "networkupgradefreezeaborts",
			"networkupgradefreezes", "networkupgradeprepares",
		},
		verbs: []string{"create", "patch"},
	},
}

func TestWithCluster_SoloOperator_Integration(t *testing.T) {
	ctx := context.Background()
	installPinnedOperator(t, ctx)

	kc, err := kube.NewClient()
	require.NoError(t, err)

	t.Run("health check finds the operator CRDs", func(t *testing.T) {
		provider := func(context.Context) (*kube.Client, error) { return kc, nil }
		runStepOK(t, ctx, CheckClusterCRDs(CheckClusterCRDsStepId, soloOperatorCRDs, defaultClusterResourceCheckTimeout, provider))
	})

	t.Run("service account can grant the node role", func(t *testing.T) {
		var missing []string
		for _, rule := range operatorDelegatedRules {
			for _, res := range rule.resources {
				for _, verb := range rule.verbs {
					allowed, err := operatorCan(ctx, kc, verb, res, reconcileTestNamespace)
					require.NoError(t, err)
					if !allowed {
						missing = append(missing, verb+" "+res)
					}
				}
			}
		}
		require.Empty(t, missing, "%s lacks these rules, so the operator cannot create the node Role", operatorServiceAccount)
	})

	t.Run("operator reconciles a consensus capsule", func(t *testing.T) {
		in := reconcileTestInputs()
		provider := func(context.Context) (CapsuleKubeClient, error) { return kc, nil }

		require.NoError(t, kc.ApplyTyped(ctx, &corev1.Namespace{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
			ObjectMeta: metav1.ObjectMeta{Name: in.Namespace},
		}))
		t.Cleanup(func() { cleanupReconcileTest(t, kc, in) })

		for _, b := range []automa.Builder{
			EnsureOrbit(in, provider),
			EnsureConfigCRs(in, false, provider),
			CreateConsensusCapsule(in, provider, nil),
		} {
			runStepOK(t, ctx, b)
		}

		name := models.ConsensusCapsuleName(in.OrbitName, in.NodeId)
		var gen, observed int64
		var status map[string]interface{}
		for deadline := time.Now().Add(capsuleReconcileWait); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
			obj, found, err := kc.GetResource(ctx, kube.SoloOperatorAPIVersion, string(kube.KindConsensusCapsule), in.Namespace, name)
			if err != nil || !found {
				continue
			}
			gen = obj.GetGeneration()
			observed, _, _ = unstructured.NestedInt64(obj.Object, "status", "observedGeneration")
			status, _, _ = unstructured.NestedMap(obj.Object, "status")
			if gen > 0 && observed >= gen {
				return
			}
		}
		t.Fatalf("operator did not reconcile capsule %s/%s in %s (generation %d, observedGeneration %d, status %v); check: kubectl -n %s logs deploy/%s",
			in.Namespace, name, capsuleReconcileWait, gen, observed, status, operatorNamespace, operatorDeploymentName)
	})
}

// installPinnedOperator installs the pinned operator and removes it at the end
// only when this test installed it.
func installPinnedOperator(t *testing.T, ctx context.Context) {
	t.Helper()
	rpt := runStepOK(t, ctx, InstallSoloOperator("", true))
	if rpt.Metadata[InstalledByThisStep] != "true" {
		return
	}
	t.Cleanup(func() {
		runStepOK(t, context.Background(), UninstallSoloOperator())
	})
}

func runStepOK(t *testing.T, ctx context.Context, b automa.Builder) *automa.Report {
	t.Helper()
	stp, err := b.Build()
	require.NoError(t, err)
	rpt := stp.Execute(ctx)
	require.NotNil(t, rpt)
	require.NoError(t, rpt.Error, "step %s failed", stp.Id())
	require.Equal(t, automa.StatusSuccess, rpt.Status, "step %s", stp.Id())
	return rpt
}

// operatorCan asks the API server whether the operator service account may do verb on resource.
func operatorCan(ctx context.Context, kc *kube.Client, verb, resource, namespace string) (bool, error) {
	sar := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "authorization.k8s.io/v1",
		"kind":       "SubjectAccessReview",
		"spec": map[string]interface{}{
			"user": operatorServiceAccount,
			"resourceAttributes": map[string]interface{}{
				"group":     kube.SoloOperatorGroup,
				"resource":  resource,
				"verb":      verb,
				"namespace": namespace,
			},
		},
	}}
	gvr := schema.GroupVersionResource{Group: "authorization.k8s.io", Version: "v1", Resource: "subjectaccessreviews"}
	out, err := kc.Dyn.Resource(gvr).Create(ctx, sar, metav1.CreateOptions{})
	if err != nil {
		return false, fmt.Errorf("subject access review %s %s: %w", verb, resource, err)
	}
	allowed, _, _ := unstructured.NestedBool(out.Object, "status", "allowed")
	return allowed, nil
}

// reconcileTestInputs is a minimal node: emptyDir volumes, no key secrets, and
// placeholder configs that pass the operator content checks (XML, JSON or properties).
// The pod need not start; the test only waits for the reconcile.
func reconcileTestInputs() models.ConsensusNodeInputs {
	const props = "# solo-weaver reconcile test\n"
	const jsonDoc = "{}"
	return models.ConsensusNodeInputs{
		Namespace:                   reconcileTestNamespace,
		OrbitName:                   reconcileTestNamespace,
		NodeId:                      0,
		AccountId:                   "0.0.3",
		Weight:                      models.ConsensusDefaultWeight,
		LedgerId:                    "0x03",
		ChainId:                     "298",
		ConsensusImageRepo:          "gcr.io/hedera-registry/consensus-node",
		ConsensusImageTag:           "v0.74.2",
		ImagePinned:                 true,
		ConfigLog4j2:                "<Configuration/>",
		ConfigSettings:              props,
		ConfigAppProperties:         props,
		ConfigAppOverrideProperties: props,
		ConfigApiPermission:         props,
		ConfigBootstrap:             props,
		ConfigNodeProperties:        props,
		ConfigFeeSchedules:          jsonDoc,
		ConfigSimpleFeesSchedules:   jsonDoc,
		ConfigThrottles:             jsonDoc,
		ConfigBlockNodes:            jsonDoc,
	}
}

// cleanupReconcileTest deletes the Orbit (the operator then deletes the capsule
// and config CRs it owns) and the namespace. It waits for both to go while the
// operator still runs, so no finalizer is left behind.
func cleanupReconcileTest(t *testing.T, kc *kube.Client, in models.ConsensusNodeInputs) {
	ctx := context.Background()
	name := models.ConsensusCapsuleName(in.OrbitName, in.NodeId)
	_, _ = kc.DeleteResource(ctx, kube.SoloOperatorAPIVersion, string(kube.KindConsensusCapsule), in.Namespace, name)
	_, _ = kc.DeleteResource(ctx, kube.SoloOperatorAPIVersion, string(kube.KindOrbit), "", in.OrbitName)
	waitGone(t, kc, kube.SoloOperatorAPIVersion, string(kube.KindOrbit), "", in.OrbitName)
	_, _ = kc.DeleteResource(ctx, "v1", "Namespace", "", in.Namespace)
	waitGone(t, kc, "v1", "Namespace", "", in.Namespace)
}

func waitGone(t *testing.T, kc *kube.Client, apiVersion, kind, namespace, name string) {
	t.Helper()
	ctx := context.Background()
	for deadline := time.Now().Add(3 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
		exists, err := kc.ResourceExists(ctx, apiVersion, kind, namespace, name)
		if err == nil && !exists {
			return
		}
	}
	t.Errorf("%s %s still present after cleanup", kind, name)
}
