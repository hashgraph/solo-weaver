// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	operatorv1alpha1 "github.com/hashgraph/solo-operator/api/v1alpha1"
	"github.com/hashgraph/solo-weaver/internal/featuregate"
	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/release"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	apitypes "k8s.io/apimachinery/pkg/types"
)

func bnCapsuleInputs() models.BlockNodeInputs {
	return models.BlockNodeInputs{
		OperatorManaged: true,
		Namespace:       "block-node",
		Release:         "block-node",
		Chart:           "oci://ghcr.io/hiero-ledger/hiero-block-node",
		ChartName:       "block-node-server",
		ChartVersion:    "0.44.2",
	}
}

func runPrecheckBlockNode(t *testing.T, fake *fakeCapsuleClient, force bool) *automa.Report {
	t.Helper()
	step, err := PrecheckBlockNode(bnCapsuleInputs(), force, fake.provider()).Build()
	require.NoError(t, err)
	return step.Execute(context.Background())
}

func staticValues(yamlDoc string) func(context.Context) ([]byte, error) {
	return func(context.Context) ([]byte, error) { return []byte(yamlDoc), nil }
}

func runCreateBlockNodeCapsule(t *testing.T, fake *fakeCapsuleClient, reuse bool, legacy func() (*release.Release, error), restore *blockNodeCapsuleRestore) *automa.Report {
	t.Helper()
	return runCreateBlockNodeCapsuleWith(t, fake, reuse, legacy, restore, nil)
}

func runCreateBlockNodeCapsuleWith(t *testing.T, fake *fakeCapsuleClient, reuse bool, legacy func() (*release.Release, error), restore *blockNodeCapsuleRestore, mig *blockNodeMigration) *automa.Report {
	t.Helper()
	step, err := CreateBlockNodeCapsule(bnCapsuleInputs(), staticValues("replicaCount: 1\n"), reuse, legacy, restore, mig, fake.provider()).Build()
	require.NoError(t, err)
	return step.Execute(context.Background())
}

// orphanRecorder records how many capsules were applied at each orphan-delete.
type orphanRecorder struct {
	fake        *fakeCapsuleClient
	appliedSeen []int
	err         error
}

func (o *orphanRecorder) orphan(context.Context) error {
	o.appliedSeen = append(o.appliedSeen, len(o.fake.appliedObjs))
	return o.err
}

func legacyRelease(version string, config map[string]any) func() (*release.Release, error) {
	return func() (*release.Release, error) {
		return &release.Release{Name: "block-node", Chart: &chart.Chart{Metadata: &chart.Metadata{Version: version}}, Config: config}, nil
	}
}

func mustNotReadLegacy(t *testing.T, why string) func() (*release.Release, error) {
	return func() (*release.Release, error) {
		t.Fatal(why)
		return nil, nil
	}
}

func appliedCapsule(t *testing.T, fake *fakeCapsuleClient) *operatorv1alpha1.HelmCapsule {
	t.Helper()
	require.Len(t, fake.appliedObjs, 1)
	capsule, ok := fake.appliedObjs[0].(*operatorv1alpha1.HelmCapsule)
	require.True(t, ok)
	return capsule
}

func appliedCapsuleValues(t *testing.T, fake *fakeCapsuleClient) string {
	t.Helper()
	capsule := appliedCapsule(t, fake)
	require.NotNil(t, capsule.Spec.Values)
	return string(capsule.Spec.Values.Raw)
}

// --- PrecheckBlockNode (new CR-model install guard) ---

// No CR → install may proceed.
func TestPrecheckBlockNode_Absent(t *testing.T) {
	fake := &fakeCapsuleClient{existing: map[string]string{}}
	rpt := runPrecheckBlockNode(t, fake, false)
	assert.Equal(t, automa.StatusSuccess, rpt.Status)
}

// CR exists, no --force → refuse.
func TestPrecheckBlockNode_CapsuleExistsNoForce(t *testing.T) {
	fake := &fakeCapsuleClient{existing: map[string]string{"block-node": "deployed"}}
	rpt := runPrecheckBlockNode(t, fake, false)
	assert.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Contains(t, rpt.Error.Error(), "already installed")
	assert.Contains(t, rpt.Error.Error(), "--force")
}

// CR exists, --force → re-apply path proceeds.
func TestPrecheckBlockNode_CapsuleExistsWithForce(t *testing.T) {
	fake := &fakeCapsuleClient{existing: map[string]string{"block-node": "deployed"}}
	rpt := runPrecheckBlockNode(t, fake, true)
	assert.Equal(t, automa.StatusSuccess, rpt.Status)
}

func TestCreateBlockNodeCapsule_AdoptsLegacyReleaseValues(t *testing.T) {
	fake := &fakeCapsuleClient{existing: map[string]string{}}
	restore := &blockNodeCapsuleRestore{}

	rpt := runCreateBlockNodeCapsule(t, fake, true, legacyRelease("0.40.0", map[string]any{"replicaCount": 0, "operatorExtra": "kept"}), restore)

	require.Equal(t, automa.StatusSuccess, rpt.Status, "%v", rpt.Error)
	assert.JSONEq(t, `{"replicaCount":1}`, appliedCapsuleValues(t, fake), "Helm merges the release values; weaver applies only its render")
	assert.Equal(t, operatorv1alpha1.HelmValuesModeResetThenReuse, appliedCapsule(t, fake).Spec.ValuesMode,
		"Reuse would take the old chart's defaults and drop keys a newer chart adds")
	require.True(t, restore.captured)
	require.NotNil(t, restore.spec)
	assert.Equal(t, "0.40.0", restore.spec.Chart.Version, "restore must target the legacy chart version")
	assert.JSONEq(t, `{"replicaCount":0,"operatorExtra":"kept"}`, string(restore.spec.Values.Raw))
}

func TestCreateBlockNodeCapsule_ExistingCapsuleIsRestoreTarget(t *testing.T) {
	fake := &fakeCapsuleClient{objects: map[string]map[string]interface{}{
		"block-node": {"spec": map[string]interface{}{"values": map[string]interface{}{"fromCapsule": "yes"}}},
	}}

	restore := &blockNodeCapsuleRestore{}

	rpt := runCreateBlockNodeCapsule(t, fake, true, mustNotReadLegacy(t, "legacy release must not be read when the HelmCapsule exists"), restore)

	require.Equal(t, automa.StatusSuccess, rpt.Status, "%v", rpt.Error)
	assert.JSONEq(t, `{"replicaCount":1}`, appliedCapsuleValues(t, fake))
	require.NotNil(t, restore.spec)
	assert.JSONEq(t, `{"fromCapsule":"yes"}`, string(restore.spec.Values.Raw))
}

func TestCreateBlockNodeCapsule_RecordsAttemptBeforeApply(t *testing.T) {
	fake := &fakeCapsuleClient{objects: map[string]map[string]interface{}{
		"block-node": bnCapsuleObj(string(operatorv1alpha1.PhaseFailed), "False", 3, 3, failedAttempt),
	}}
	restore := &blockNodeCapsuleRestore{}

	rpt := runCreateBlockNodeCapsule(t, fake, true, mustNotReadLegacy(t, "legacy release must not be read when the HelmCapsule exists"), restore)

	require.Equal(t, automa.StatusSuccess, rpt.Status, "%v", rpt.Error)
	assert.Equal(t, capsuleAttempt{
		token:          appliedCapsule(t, fake).Annotations[operatorv1alpha1.HelmCapsuleRetryAnnotation],
		failedHash:     "h/t1",
		failedAttempts: 1,
		ready:          "RetriesExhausted giving up after 1 failed attempt(s); see status.lastFailure",
	}, restore.before)
}

func TestCreateBlockNodeCapsule_ReadsTheCapsuleOnceBeforeOrphaning(t *testing.T) {
	fake := &fakeCapsuleClient{objects: map[string]map[string]interface{}{
		"block-node": bnCapsuleObj(string(operatorv1alpha1.PhaseSucceeded), "True", 2, 2, attemptState{}),
	}}
	s := &scriptedCapsule{fakeCapsuleClient: fake, gets: []scriptedGet{{obj: fake.objects["block-node"]}}}
	rec := &orphanRecorder{fake: fake}
	step, err := CreateBlockNodeCapsule(bnCapsuleInputs(), staticValues("replicaCount: 1\n"), true, mustNotReadLegacy(t, "the capsule exists"), &blockNodeCapsuleRestore{}, &blockNodeMigration{applied: true, orphanStatefulSet: rec.orphan}, s.provider()).Build()
	require.NoError(t, err)

	rpt := step.Execute(context.Background())

	require.Equal(t, automa.StatusSuccess, rpt.Status, "%v", rpt.Error)
	assert.Equal(t, 1, s.calls, "the restore target and the attempt baseline come from one read, taken before the StatefulSet is orphaned")
}

func TestCreateBlockNodeCapsule_NoReuseResetsValues(t *testing.T) {
	fake := &fakeCapsuleClient{existing: map[string]string{}}
	restore := &blockNodeCapsuleRestore{}

	rpt := runCreateBlockNodeCapsule(t, fake, false, legacyRelease("0.40.0", map[string]any{"operatorExtra": "kept"}), restore)

	require.Equal(t, automa.StatusSuccess, rpt.Status, "%v", rpt.Error)
	assert.JSONEq(t, `{"replicaCount":1}`, appliedCapsuleValues(t, fake))
	assert.Equal(t, operatorv1alpha1.HelmValuesModeReset, appliedCapsule(t, fake).Spec.ValuesMode)
	require.NotNil(t, restore.spec, "restore still needs the legacy spec under --no-reuse-values")
	assert.JSONEq(t, `{"operatorExtra":"kept"}`, string(restore.spec.Values.Raw))
}

func TestCreateBlockNodeCapsule_BreakingMigrationOrphansStatefulSetAndResets(t *testing.T) {
	fake := &fakeCapsuleClient{existing: map[string]string{}}
	restore := &blockNodeCapsuleRestore{}
	rec := &orphanRecorder{fake: fake}

	rpt := runCreateBlockNodeCapsuleWith(t, fake, true, legacyRelease("0.26.2", nil), restore, &blockNodeMigration{applied: true, orphanStatefulSet: rec.orphan})

	require.Equal(t, automa.StatusSuccess, rpt.Status, "%v", rpt.Error)
	assert.Equal(t, []int{0}, rec.appliedSeen, "the StatefulSet is orphan-deleted once, before the capsule is applied")
	assert.Equal(t, operatorv1alpha1.HelmValuesModeReset, appliedCapsule(t, fake).Spec.ValuesMode, "a breaking version starts from a clean render")
	assert.NotNil(t, restore.orphanStatefulSet, "a restore must orphan-delete the StatefulSet again")
}

func TestCreateBlockNodeCapsule_RejectedCapsuleKeepsStatefulSet(t *testing.T) {
	fake := &fakeCapsuleClient{existing: map[string]string{}, dryRunErr: errorx.IllegalArgument.New("admission denied")}
	rec := &orphanRecorder{fake: fake}

	rpt := runCreateBlockNodeCapsuleWith(t, fake, true, legacyRelease("0.26.2", nil), &blockNodeCapsuleRestore{}, &blockNodeMigration{applied: true, orphanStatefulSet: rec.orphan})

	assert.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Equal(t, []string{"block-node"}, fake.dryRuns)
	assert.Empty(t, rec.appliedSeen, "a capsule the server rejects must not cost the StatefulSet")
	assert.Empty(t, fake.applied)
}

func TestCreateBlockNodeCapsule_ApplyFailureAfterOrphanSaysToRerun(t *testing.T) {
	fake := &fakeCapsuleClient{existing: map[string]string{}, applyErrs: []error{errorx.ExternalError.New("connection refused")}}
	rec := &orphanRecorder{fake: fake}

	rpt := runCreateBlockNodeCapsuleWith(t, fake, true, legacyRelease("0.26.2", nil), &blockNodeCapsuleRestore{}, &blockNodeMigration{applied: true, orphanStatefulSet: rec.orphan})

	assert.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Equal(t, []int{0}, rec.appliedSeen)
	hints, _ := errx.Hints(rpt.Error)
	assert.Contains(t, strings.Join(hints, "\n"), "re-run this command to recreate it")
}

func TestCreateBlockNodeCapsule_NoMigrationKeepsStatefulSet(t *testing.T) {
	fake := &fakeCapsuleClient{existing: map[string]string{}}
	restore := &blockNodeCapsuleRestore{}
	rec := &orphanRecorder{fake: fake}

	rpt := runCreateBlockNodeCapsuleWith(t, fake, true, legacyRelease("0.40.0", nil), restore, &blockNodeMigration{orphanStatefulSet: rec.orphan})

	require.Equal(t, automa.StatusSuccess, rpt.Status, "%v", rpt.Error)
	assert.Empty(t, rec.appliedSeen)
	assert.Equal(t, operatorv1alpha1.HelmValuesModeResetThenReuse, appliedCapsule(t, fake).Spec.ValuesMode)
	assert.Nil(t, restore.orphanStatefulSet)
}

func TestCreateBlockNodeCapsule_OrphanFailureAppliesNothing(t *testing.T) {
	fake := &fakeCapsuleClient{existing: map[string]string{}}
	rec := &orphanRecorder{fake: fake, err: errorx.ExternalError.New("delete refused")}

	rpt := runCreateBlockNodeCapsuleWith(t, fake, true, legacyRelease("0.26.2", nil), &blockNodeCapsuleRestore{}, &blockNodeMigration{applied: true, orphanStatefulSet: rec.orphan})

	assert.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Empty(t, fake.applied)
}

func TestCreateBlockNodeCapsule_SingleAttemptWithFreshRetryToken(t *testing.T) {
	apply := func() *operatorv1alpha1.HelmCapsule {
		fake := &fakeCapsuleClient{existing: map[string]string{}}
		rpt := runCreateBlockNodeCapsule(t, fake, true, func() (*release.Release, error) { return nil, nil }, &blockNodeCapsuleRestore{})
		require.Equal(t, automa.StatusSuccess, rpt.Status, "%v", rpt.Error)
		return appliedCapsule(t, fake)
	}
	first, second := apply(), apply()

	assert.Equal(t, 1, first.Spec.MaxAttempts)
	assert.True(t, first.Spec.Atomic)
	token := first.Annotations[operatorv1alpha1.HelmCapsuleRetryAnnotation]
	require.NotEmpty(t, token)
	assert.NotEqual(t, token, second.Annotations[operatorv1alpha1.HelmCapsuleRetryAnnotation], "each apply must be a new attempt")
}

func TestCreateBlockNodeCapsule_NothingDeployedRestoresToNil(t *testing.T) {
	fake := &fakeCapsuleClient{existing: map[string]string{}}
	restore := &blockNodeCapsuleRestore{}
	none := func() (*release.Release, error) { return nil, nil }

	rpt := runCreateBlockNodeCapsule(t, fake, true, none, restore)

	require.Equal(t, automa.StatusSuccess, rpt.Status, "%v", rpt.Error)
	assert.True(t, restore.captured)
	assert.Nil(t, restore.spec)
}

func TestCreateBlockNodeCapsule_LegacyReadErrorFails(t *testing.T) {
	fake := &fakeCapsuleClient{existing: map[string]string{}}
	restore := &blockNodeCapsuleRestore{}
	legacy := func() (*release.Release, error) { return nil, errorx.IllegalState.New("helm boom") }

	rpt := runCreateBlockNodeCapsule(t, fake, true, legacy, restore)

	assert.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Empty(t, fake.applied)
	assert.False(t, restore.captured)
}

func runWaitReady(t *testing.T, fake *fakeCapsuleClient) *automa.Report {
	t.Helper()
	return runWaitReadyWith(t, fake.provider(), nil)
}

func runWaitReadyWith(t *testing.T, provider CapsuleKubeProvider, restore *blockNodeCapsuleRestore) *automa.Report {
	t.Helper()
	return runWaitReadyFor(t, provider, restore, 5*time.Millisecond)
}

func runWaitReadyFor(t *testing.T, provider CapsuleKubeProvider, restore *blockNodeCapsuleRestore, timeout time.Duration) *automa.Report {
	t.Helper()
	prevPoll, prevGrace := blockNodeCapsuleReadyPollInterval, capsuleWaitGrace
	blockNodeCapsuleReadyPollInterval, capsuleWaitGrace = time.Millisecond, 0
	t.Cleanup(func() { blockNodeCapsuleReadyPollInterval, capsuleWaitGrace = prevPoll, prevGrace })
	ins := bnCapsuleInputs()
	ins.Timeout = timeout
	step, err := WaitForBlockNodeCapsuleReady(ins, restore, provider).Build()
	require.NoError(t, err)
	return step.Execute(context.Background())
}

// startedFrom is the restore state of an apply with token over live.
func startedFrom(live map[string]interface{}, token string) *blockNodeCapsuleRestore {
	applied := &operatorv1alpha1.HelmCapsule{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{operatorv1alpha1.HelmCapsuleRetryAnnotation: token}}}
	return &blockNodeCapsuleRestore{before: capsuleAttemptOf(live, applied)}
}

func withReady(obj map[string]interface{}, reason, message string) map[string]interface{} {
	status := obj["status"].(map[string]interface{})
	status["conditions"] = []interface{}{map[string]interface{}{"type": "Ready", "status": "False", "reason": reason, "message": message}}
	return obj
}

func runWaitHints(t *testing.T, rpt *automa.Report) string {
	t.Helper()
	hints, _ := errx.Hints(rpt.Error)
	return strings.Join(hints, "\n")
}

func capsuleStatus(phase, ready string, generation, observed int64) *fakeCapsuleClient {
	return &fakeCapsuleClient{objects: map[string]map[string]interface{}{"block-node": bnCapsuleObj(phase, ready, generation, observed, attemptState{})}}
}

// attemptState is the operator's per-attempt failure bookkeeping on a capsule.
type attemptState struct {
	failedHash     string
	failedAttempts int64
	lastFailure    string
}

func bnCapsuleObj(phase, ready string, generation, observed int64, a attemptState) map[string]interface{} {
	status := map[string]interface{}{
		"phase":              phase,
		"observedGeneration": observed,
		"conditions": []interface{}{map[string]interface{}{
			"type": "Ready", "status": ready, "reason": "RetriesExhausted", "message": "giving up after 1 failed attempt(s); see status.lastFailure",
		}},
	}
	if a.failedHash != "" {
		status["failedHash"] = a.failedHash
		status["failedAttempts"] = a.failedAttempts
	}
	if a.lastFailure != "" {
		status["lastFailure"] = a.lastFailure
	}
	return map[string]interface{}{"metadata": map[string]interface{}{"generation": generation}, "status": status}
}

// scriptedCapsule answers successive capsule GETs from gets; the last entry repeats.
type scriptedCapsule struct {
	*fakeCapsuleClient
	gets  []scriptedGet
	calls int
}

type scriptedGet struct {
	obj map[string]interface{}
	err error
}

func (s *scriptedCapsule) GetResourceNestedMap(ctx context.Context, apiVersion, kind, namespace, name string, fields ...string) (map[string]interface{}, bool, error) {
	if len(fields) > 0 {
		return s.fakeCapsuleClient.GetResourceNestedMap(ctx, apiVersion, kind, namespace, name, fields...)
	}
	g := s.gets[min(s.calls, len(s.gets)-1)]
	s.calls++
	return g.obj, g.obj != nil, g.err
}

func (s *scriptedCapsule) provider() CapsuleKubeProvider {
	return func(context.Context) (CapsuleKubeClient, error) { return s, nil }
}

const helmTemplateError = "template: block-node-server/templates/statefulset.yaml:215:37: nil pointer evaluating interface {}.port"

var failedAttempt = attemptState{failedHash: "h/t1", failedAttempts: 1, lastFailure: "an older failure"}

func TestWaitForBlockNodeCapsuleReady_FailedShowsLastFailure(t *testing.T) {
	fake := &fakeCapsuleClient{objects: map[string]map[string]interface{}{
		"block-node": bnCapsuleObj(string(operatorv1alpha1.PhaseFailed), "False", 2, 2, attemptState{failedHash: "h/t", failedAttempts: 1, lastFailure: helmTemplateError}),
	}}

	rpt := runWaitReadyWith(t, fake.provider(), startedFrom(nil, "t"))

	assert.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Contains(t, rpt.Error.Error(), helmTemplateError)
	assert.NotContains(t, rpt.Error.Error(), "see status.lastFailure", "the restore clears status.lastFailure, so the error must carry it")
}

func TestWaitForBlockNodeCapsuleReady_OlderAttemptFailureIsNotOurs(t *testing.T) {
	stale := bnCapsuleObj(string(operatorv1alpha1.PhaseFailed), "False", 2, 2, failedAttempt)
	s := &scriptedCapsule{fakeCapsuleClient: &fakeCapsuleClient{}, gets: []scriptedGet{
		{obj: bnCapsuleObj(string(operatorv1alpha1.PhaseFailed), "False", 3, 3, attemptState{failedHash: "h/t1", failedAttempts: 2, lastFailure: "the in-flight older attempt"})},
		{obj: bnCapsuleObj(string(operatorv1alpha1.PhaseFailed), "False", 3, 3, attemptState{failedHash: "h2/t2", failedAttempts: 1, lastFailure: helmTemplateError})},
	}}

	rpt := runWaitReadyFor(t, s.provider(), startedFrom(stale, "t2"), time.Minute)

	assert.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Equal(t, 2, s.calls, "a failure under another retry token must not end the wait")
	assert.Contains(t, rpt.Error.Error(), helmTemplateError)
	assert.NotContains(t, rpt.Error.Error(), "the in-flight older attempt")
}

func TestWaitForBlockNodeCapsuleReady_FailureBeforeHelmEndsTheWait(t *testing.T) {
	stale := withReady(bnCapsuleObj(string(operatorv1alpha1.PhaseFailed), "False", 2, 2, failedAttempt), "HelmFailed", "an older failure")
	s := &scriptedCapsule{fakeCapsuleClient: &fakeCapsuleClient{}, gets: []scriptedGet{
		{obj: stale},
		{obj: withReady(bnCapsuleObj(string(operatorv1alpha1.PhaseFailed), "False", 2, 2, failedAttempt), "ValuesBuildFailed", "building release values: configmap not found")},
	}}

	rpt := runWaitReadyFor(t, s.provider(), startedFrom(stale, "t2"), time.Minute)

	assert.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Equal(t, 2, s.calls, "a new Ready condition without a Helm run fails at once")
	assert.Contains(t, rpt.Error.Error(), "ValuesBuildFailed building release values: configmap not found")
	assert.NotContains(t, rpt.Error.Error(), "an older failure")
}

func TestWaitForBlockNodeCapsuleReady_TimeoutNamesTheReadyCondition(t *testing.T) {
	fake := &fakeCapsuleClient{objects: map[string]map[string]interface{}{
		"block-node": withReady(bnCapsuleObj(string(operatorv1alpha1.PhaseFailed), "False", 2, 2, failedAttempt), "ValuesBuildFailed", "configmap not found"),
	}}

	rpt := runWaitReadyWith(t, fake.provider(), startedFrom(fake.objects["block-node"], "t2"))

	assert.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Contains(t, rpt.Error.Error(), "timed out")
	assert.Contains(t, rpt.Error.Error(), "ready condition: ValuesBuildFailed configmap not found", "an unchanged pre-Helm failure still reaches the timeout text")
}

func TestWaitForBlockNodeCapsuleReady_IdenticalReapplyWaitsForNewAttempt(t *testing.T) {
	stale := bnCapsuleObj(string(operatorv1alpha1.PhaseFailed), "False", 2, 2, failedAttempt)
	s := &scriptedCapsule{fakeCapsuleClient: &fakeCapsuleClient{}, gets: []scriptedGet{
		{obj: stale}, {obj: stale},
		{obj: bnCapsuleObj(string(operatorv1alpha1.PhaseFailed), "False", 2, 2, attemptState{failedHash: "h/t2", failedAttempts: 1, lastFailure: helmTemplateError})},
	}}

	rpt := runWaitReadyFor(t, s.provider(), startedFrom(stale, "t2"), time.Minute)

	assert.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Equal(t, 3, s.calls, "the stale Failed phase must not end the wait")
	assert.Contains(t, rpt.Error.Error(), helmTemplateError)
	assert.NotContains(t, rpt.Error.Error(), "an older failure")
}

func TestWaitForBlockNodeCapsuleReady_IdenticalReapplySucceeds(t *testing.T) {
	stale := bnCapsuleObj(string(operatorv1alpha1.PhaseFailed), "False", 2, 2, failedAttempt)
	s := &scriptedCapsule{fakeCapsuleClient: &fakeCapsuleClient{}, gets: []scriptedGet{
		{obj: stale},
		{obj: bnCapsuleObj(string(operatorv1alpha1.PhaseSucceeded), "True", 2, 2, failedAttempt)},
	}}

	rpt := runWaitReadyFor(t, s.provider(), startedFrom(stale, "t2"), time.Minute)

	assert.Equal(t, automa.StatusSuccess, rpt.Status, "%v", rpt.Error)
}

func TestWaitForBlockNodeCapsuleReady_IdenticalReapplyOnHealthyIsReady(t *testing.T) {
	healthy := bnCapsuleObj(string(operatorv1alpha1.PhaseSucceeded), "True", 2, 2, attemptState{})
	s := &scriptedCapsule{fakeCapsuleClient: &fakeCapsuleClient{}, gets: []scriptedGet{{obj: healthy}}}

	rpt := runWaitReadyFor(t, s.provider(), startedFrom(healthy, "t2"), time.Minute)

	assert.Equal(t, automa.StatusSuccess, rpt.Status, "%v", rpt.Error)
	assert.Equal(t, 1, s.calls)
}

func TestWaitForBlockNodeCapsuleReady_ReadErrorIsReturned(t *testing.T) {
	forbidden := errorx.InternalError.Wrap(kerrors.NewForbidden(schema.GroupResource{Group: kube.SoloOperatorGroup, Resource: "helmcapsules"}, "block-node", nil), "failed to get")
	s := &scriptedCapsule{fakeCapsuleClient: &fakeCapsuleClient{}, gets: []scriptedGet{{err: forbidden}}}

	rpt := runWaitReadyFor(t, s.provider(), nil, time.Minute)

	assert.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Equal(t, 1, s.calls, "a non-transient read error ends the wait at once")
	assert.True(t, errorx.IsOfType(rpt.Error, errorx.ExternalError), "%v", rpt.Error)
	assert.Contains(t, rpt.Error.Error(), "forbidden")
}

func TestWaitForBlockNodeCapsuleReady_TransientReadErrorIsRetried(t *testing.T) {
	unavailable := errorx.InternalError.Wrap(kerrors.NewServiceUnavailable("apiserver restarting"), "failed to get")
	s := &scriptedCapsule{fakeCapsuleClient: &fakeCapsuleClient{}, gets: []scriptedGet{
		{err: unavailable},
		{obj: bnCapsuleObj(string(operatorv1alpha1.PhaseSucceeded), "True", 2, 2, attemptState{})},
	}}

	rpt := runWaitReadyFor(t, s.provider(), nil, time.Minute)

	assert.Equal(t, automa.StatusSuccess, rpt.Status, "%v", rpt.Error)
}

func TestWaitForBlockNodeCapsuleReady_TransientReadErrorUntilTimeout(t *testing.T) {
	unavailable := errorx.InternalError.Wrap(kerrors.NewServiceUnavailable("apiserver restarting"), "failed to get")
	s := &scriptedCapsule{fakeCapsuleClient: &fakeCapsuleClient{}, gets: []scriptedGet{{err: unavailable}}}

	rpt := runWaitReadyWith(t, s.provider(), nil)

	assert.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Contains(t, rpt.Error.Error(), "last read error")
	assert.Contains(t, rpt.Error.Error(), "apiserver restarting")
}

func TestWaitForBlockNodeCapsuleReady_DeletedCapsuleFails(t *testing.T) {
	s := &scriptedCapsule{fakeCapsuleClient: &fakeCapsuleClient{}, gets: []scriptedGet{{}}}

	rpt := runWaitReadyFor(t, s.provider(), nil, time.Minute)

	assert.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Contains(t, rpt.Error.Error(), "was deleted while waiting")
}

func TestWaitForBlockNodeCapsuleReady_TimeoutNamesThePodProblem(t *testing.T) {
	fake := capsuleStatus(string(operatorv1alpha1.PhaseRunning), "False", 2, 2)
	pod := unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"name": "block-node-block-node-server-0"},
		"status": map[string]interface{}{"conditions": []interface{}{map[string]interface{}{
			"type": "PodScheduled", "status": "False", "reason": "Unschedulable",
			"message": `0/1 nodes are available: persistentvolumeclaim "application-state-storage-pvc" not found.`,
		}}},
	}}
	fake.listResult = &unstructured.UnstructuredList{Items: []unstructured.Unstructured{pod}}

	rpt := runWaitReady(t, fake)

	assert.Equal(t, automa.StatusFailed, rpt.Status)
	hints := runWaitHints(t, rpt)
	assert.Contains(t, hints, "pod/block-node-block-node-server-0")
	assert.Contains(t, hints, `unscheduled: Unschedulable: 0/1 nodes are available: persistentvolumeclaim "application-state-storage-pvc" not found.`)
}

func TestWaitForBlockNodeCapsuleReady_TimeoutNamesTheContainerProblem(t *testing.T) {
	fake := capsuleStatus(string(operatorv1alpha1.PhaseRunning), "False", 2, 2)
	pod := unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"name": "block-node-block-node-server-0"},
		"status": map[string]interface{}{"containerStatuses": []interface{}{map[string]interface{}{
			"name":  "block-node-server",
			"state": map[string]interface{}{"waiting": map[string]interface{}{"reason": "ImagePullBackOff", "message": "Back-off pulling image"}},
		}}},
	}}
	fake.listResult = &unstructured.UnstructuredList{Items: []unstructured.Unstructured{pod}}

	rpt := runWaitReady(t, fake)

	hints := runWaitHints(t, rpt)
	assert.Contains(t, hints, "container/block-node-server  ready=false  waiting=ImagePullBackOff")
	assert.Contains(t, hints, "Back-off pulling image")
}

func TestWaitForBlockNodeCapsuleReady_SucceededCurrentGeneration(t *testing.T) {
	rpt := runWaitReady(t, capsuleStatus(string(operatorv1alpha1.PhaseSucceeded), "True", 2, 2))
	assert.Equal(t, automa.StatusSuccess, rpt.Status)
}

func TestWaitForBlockNodeCapsuleReady_FailedCurrentGeneration(t *testing.T) {
	rpt := runWaitReady(t, capsuleStatus(string(operatorv1alpha1.PhaseFailed), "False", 2, 2))
	assert.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Contains(t, rpt.Error.Error(), "phase=Failed")
	assert.Contains(t, rpt.Error.Error(), "RetriesExhausted giving up", "the operator's failure reason must reach the operator")
}

func TestWaitForBlockNodeCapsuleReady_RunningIsNotReady(t *testing.T) {
	rpt := runWaitReady(t, capsuleStatus(string(operatorv1alpha1.PhaseRunning), "False", 2, 2))
	assert.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Contains(t, rpt.Error.Error(), "timed out")
}

func TestWaitForBlockNodeCapsuleReady_StaleSucceededIsNotReady(t *testing.T) {
	rpt := runWaitReady(t, capsuleStatus(string(operatorv1alpha1.PhaseSucceeded), "True", 3, 2))
	assert.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Contains(t, rpt.Error.Error(), "timed out")
}

// readyOnApply turns the capsule Ready once a spec is applied, as the operator would.
type readyOnApply struct{ *fakeCapsuleClient }

func (r readyOnApply) ApplyTyped(ctx context.Context, obj runtime.Object, opts ...kube.ApplyOption) error {
	r.objects["block-node"] = capsuleStatus(string(operatorv1alpha1.PhaseSucceeded), "True", 3, 3).objects["block-node"]
	return r.fakeCapsuleClient.ApplyTyped(ctx, obj, opts...)
}

func TestWaitForBlockNodeCapsuleReady_FailureRestoresPreviousSpec(t *testing.T) {
	fake := &fakeCapsuleClient{objects: map[string]map[string]interface{}{
		"block-node": bnCapsuleObj(string(operatorv1alpha1.PhaseFailed), "False", 2, 2, attemptState{failedHash: "h/t", failedAttempts: 1, lastFailure: helmTemplateError}),
	}}
	previous := &operatorv1alpha1.HelmCapsuleSpec{Chart: operatorv1alpha1.HelmChartSpec{Chart: "block-node-server", Version: "0.40.0"}, ValuesMode: operatorv1alpha1.HelmValuesModeReuse}
	restore := startedFrom(nil, "t")
	restore.captured, restore.spec = true, previous
	provider := func(context.Context) (CapsuleKubeClient, error) { return readyOnApply{fake}, nil }

	rpt := runWaitReadyWith(t, provider, restore)

	assert.Equal(t, automa.StatusFailed, rpt.Status, "a restored spec does not make the upgrade succeed")
	require.Len(t, fake.appliedObjs, 1)
	capsule, ok := fake.appliedObjs[0].(*operatorv1alpha1.HelmCapsule)
	require.True(t, ok)
	want := *previous
	want.ValuesMode = operatorv1alpha1.HelmValuesModeReset
	assert.Equal(t, want, capsule.Spec, "restore resets values: Reuse would merge the failed release's values back in")
	assert.Contains(t, rpt.Error.Error(), helmTemplateError, "the cause read before the restore survives it")
}

func TestWaitForBlockNodeCapsuleReady_FailureOrphansStatefulSetBeforeRestore(t *testing.T) {
	fake := capsuleStatus(string(operatorv1alpha1.PhaseFailed), "False", 2, 2)
	rec := &orphanRecorder{fake: fake, err: errorx.ExternalError.New("delete refused")}
	previous := &operatorv1alpha1.HelmCapsuleSpec{Chart: operatorv1alpha1.HelmChartSpec{Chart: "block-node-server", Version: "0.26.2"}}
	restore := &blockNodeCapsuleRestore{captured: true, spec: previous, orphanStatefulSet: rec.orphan}
	provider := func(context.Context) (CapsuleKubeClient, error) { return readyOnApply{fake}, nil }

	rpt := runWaitReadyWith(t, provider, restore)

	assert.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Equal(t, []int{0}, rec.appliedSeen, "the StatefulSet is orphan-deleted before the previous spec is applied")
	assert.Len(t, fake.appliedObjs, 1, "a failed orphan-delete does not block the restore")
}

func runOrphanedRestore(t *testing.T, statefulSetBack bool) (*fakeCapsuleClient, *automa.Report, *bool) {
	t.Helper()
	fake := capsuleStatus(string(operatorv1alpha1.PhaseFailed), "False", 2, 2)
	fake.existing = map[string]string{}
	if statefulSetBack {
		fake.existing["block-node-block-node-server"] = ""
	}
	cleaned := false
	previous := &operatorv1alpha1.HelmCapsuleSpec{
		Chart:  operatorv1alpha1.HelmChartSpec{Chart: "block-node-server", Version: "0.26.2"},
		Values: &apiextv1.JSON{Raw: []byte(`{"replicaCount":1}`)},
	}
	restore := &blockNodeCapsuleRestore{
		captured: true, spec: previous,
		orphanStatefulSet: func(context.Context) error { return nil },
		cleanupStorage:    func(context.Context) { cleaned = true },
	}
	provider := func(context.Context) (CapsuleKubeClient, error) { return readyOnApply{fake}, nil }
	return fake, runWaitReadyWith(t, provider, restore), &cleaned
}

func TestWaitForBlockNodeCapsuleReady_OrphanedRestoreForcesAHelmRun(t *testing.T) {
	fake, rpt, cleaned := runOrphanedRestore(t, true)

	assert.Equal(t, automa.StatusFailed, rpt.Status)
	require.Len(t, fake.appliedObjs, 1)
	values := map[string]any{}
	require.NoError(t, json.Unmarshal(fake.appliedObjs[0].(*operatorv1alpha1.HelmCapsule).Spec.Values.Raw, &values))
	assert.NotEmpty(t, values[restoreNonceKey], "an unchanged values hash would make the operator skip Helm and leave no StatefulSet")
	assert.EqualValues(t, 1, values["replicaCount"])
	assert.True(t, *cleaned, "the migration PV/PVCs go once the previous chart is back")
	hints, _ := errx.Hints(rpt.Error)
	assert.Contains(t, strings.Join(hints, "\n"), "previous block node spec was restored")
}

func TestWaitForBlockNodeCapsuleReady_OrphanedRestoreWithoutStatefulSetFails(t *testing.T) {
	_, rpt, cleaned := runOrphanedRestore(t, false)

	assert.Equal(t, automa.StatusFailed, rpt.Status)
	assert.False(t, *cleaned, "storage stays while the restore is incomplete")
	hints, _ := errx.Hints(rpt.Error)
	assert.Contains(t, strings.Join(hints, "\n"), "Restoring the previous block node spec also failed")
}

func TestWaitForBlockNodeCapsuleReady_TimeoutWhileRunningSkipsTheRestore(t *testing.T) {
	fake := capsuleStatus(string(operatorv1alpha1.PhaseRunning), "False", 2, 2)
	fake.existing = map[string]string{"block-node": ""}
	previous := &operatorv1alpha1.HelmCapsuleSpec{Chart: operatorv1alpha1.HelmChartSpec{Chart: "block-node-server", Version: "0.40.0"}}

	rpt := runWaitReadyWith(t, fake.provider(), &blockNodeCapsuleRestore{captured: true, spec: previous})

	assert.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Empty(t, fake.applied, "the operator may still be rolling back, so the previous spec is not applied over it")
	assert.Empty(t, fake.deleted)
	assert.Contains(t, runWaitHints(t, rpt), "still applying the change")
}

func TestWaitForBlockNodeCapsuleReady_FailureWithoutPreviousDeletesCapsule(t *testing.T) {
	fake := capsuleStatus(string(operatorv1alpha1.PhaseFailed), "False", 1, 1)
	fake.existing = map[string]string{"block-node": ""}
	restore := &blockNodeCapsuleRestore{captured: true}

	rpt := runWaitReadyWith(t, fake.provider(), restore)

	assert.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Equal(t, []string{"block-node"}, fake.deleted)
	assert.Empty(t, fake.applied)
}

func TestWaitForBlockNodeCapsuleReady_FailureNotCapturedLeavesCapsule(t *testing.T) {
	fake := capsuleStatus(string(operatorv1alpha1.PhaseFailed), "False", 2, 2)
	fake.existing = map[string]string{"block-node": ""}

	rpt := runWaitReadyWith(t, fake.provider(), &blockNodeCapsuleRestore{})

	assert.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Empty(t, fake.deleted)
	assert.Empty(t, fake.applied)
}

func TestEnsureBlockNodeOrbit_LeavesNetworkIdentityToConsensus(t *testing.T) {
	fake := &fakeCapsuleClient{existing: map[string]string{}}
	ins := bnCapsuleInputs()

	step, err := EnsureBlockNodeOrbit(ins, fake.provider()).Build()
	require.NoError(t, err)
	rpt := step.Execute(context.Background())

	require.Equal(t, automa.StatusSuccess, rpt.Status, "%v", rpt.Error)
	require.Len(t, fake.appliedObjs, 1)
	orbit, ok := fake.appliedObjs[0].(*operatorv1alpha1.Orbit)
	require.True(t, ok)
	assert.Nil(t, orbit.Spec.Network, "a block-node Orbit must not claim a ledger id a consensus node would conflict with")
	assert.Nil(t, orbit.Spec.Consensus)
}

// Adopting a legacy release needs the Orbit in place before the capsule is applied.
func TestUpgradeBlockNode_EnsuresOrbitBeforeCapsule(t *testing.T) {
	stp, err := UpgradeBlockNode(bnCapsuleInputs()).Build()
	require.NoError(t, err)
	wf, ok := stp.(automa.Workflow)
	require.True(t, ok, "expected a Workflow, got %T", stp)

	ids := make([]string, 0, len(wf.Steps()))
	for _, s := range wf.Steps() {
		ids = append(ids, s.Id())
	}
	assert.Equal(t, []string{
		"ensure-hedera-owner",
		EnsureStorageMigrationsStepId,
		RecordBlockNodeServiceShapeStepId,
		EnsureBlockNodeOrbitStepId,
		CreateBlockNodeCapsuleStepId,
		WaitForBlockNodeCapsuleReadyStepId,
		ScaleUpBlockNodeStepId,
		WaitForBlockNodeStepId,
		HealCiliumServiceShapeStepId,
		VerifyBlockNodeReachableStepId,
	}, ids)
}

// splitBlockNodeChart derives the HelmCapsule repo + chart name from inputs.
func TestSplitBlockNodeChart(t *testing.T) {
	// Full OCI ref, no explicit ChartName: last segment is the chart name.
	repo, chart := splitBlockNodeChart(models.BlockNodeInputs{
		Chart: "oci://ghcr.io/hiero-ledger/hiero-block-node/block-node-server",
	})
	assert.Equal(t, "oci://ghcr.io/hiero-ledger/hiero-block-node", repo)
	assert.Equal(t, "block-node-server", chart)

	// Explicit ChartName is authoritative; Chart is the bare repo.
	repo, chart = splitBlockNodeChart(models.BlockNodeInputs{
		Chart:     "oci://ghcr.io/hiero-ledger/hiero-block-node",
		ChartName: "block-node-server",
	})
	assert.Equal(t, "oci://ghcr.io/hiero-ledger/hiero-block-node", repo)
	assert.Equal(t, "block-node-server", chart)
}

// buildBlockNodeHelmCapsule sets the required HelmCapsule fields from inputs.
func TestBuildBlockNodeHelmCapsule(t *testing.T) {
	capsule, err := buildBlockNodeHelmCapsule(bnCapsuleInputs(), []byte("service:\n  type: LoadBalancer\n"), operatorv1alpha1.HelmValuesModeReuse)
	require.NoError(t, err)

	assert.Equal(t, kube.SoloOperatorAPIVersion, capsule.APIVersion)
	assert.Equal(t, string(kube.KindHelmCapsule), capsule.Kind)
	assert.Equal(t, "block-node", capsule.Name)
	assert.Equal(t, "block-node", capsule.Namespace)
	require.NotNil(t, capsule.Spec.Component)
	assert.Equal(t, "block-node", string(*capsule.Spec.Component))
	require.NotNil(t, capsule.Spec.OrbitRef)
	assert.Equal(t, "block-node", capsule.Spec.OrbitRef.Name)
	assert.Equal(t, "oci://ghcr.io/hiero-ledger/hiero-block-node", capsule.Spec.Chart.Repo)
	assert.Equal(t, "block-node-server", capsule.Spec.Chart.Chart)
	assert.Equal(t, "0.44.2", capsule.Spec.Chart.Version)
	require.NotNil(t, capsule.Spec.Values)
	assert.JSONEq(t, `{"service":{"type":"LoadBalancer"}}`, string(capsule.Spec.Values.Raw))
}

func runNotOperatorManagedGuard(t *testing.T) *automa.Report {
	t.Helper()
	fake := &fakeCapsuleClient{existing: map[string]string{"helmcapsules." + kube.SoloOperatorGroup: "", "block-node": "deployed"}}
	step, err := PrecheckBlockNodeNotOperatorManaged(bnCapsuleInputs(), fake.provider()).Build()
	require.NoError(t, err)
	return step.Execute(context.Background())
}

func TestPrecheckBlockNodeNotOperatorManaged_HintsTheOptIn(t *testing.T) {
	rpt := runNotOperatorManagedGuard(t)

	require.Equal(t, automa.StatusFailed, rpt.Status)
	hints, ok := errx.Hints(rpt.Error)
	require.True(t, ok)
	assert.Contains(t, hints[0], "--experimental (or "+featuregate.OverrideEnvVar(featuregate.BlockNodeOperatorManaged)+"=1)")
}

func TestPrecheckBlockNodeNotOperatorManaged_HintsUnsettingTheKillSwitch(t *testing.T) {
	env := featuregate.OverrideEnvVar(featuregate.BlockNodeOperatorManaged)
	t.Setenv(env, "0")

	rpt := runNotOperatorManagedGuard(t)

	require.Equal(t, automa.StatusFailed, rpt.Status)
	hints, ok := errx.Hints(rpt.Error)
	require.True(t, ok)
	assert.Contains(t, hints[0], "Unset "+env)
	assert.NotContains(t, hints[0], env+"=1")
}

// podSequence answers successive pod Lists from lists; the last entry repeats.
type podSequence struct {
	*fakeCapsuleClient
	lists [][]string
	err   error
	calls int
}

func (p *podSequence) List(ctx context.Context, kind kube.ResourceKind, ns string, opts kube.WaitOptions) (*unstructured.UnstructuredList, error) {
	if kind != kube.KindPod {
		return p.fakeCapsuleClient.List(ctx, kind, ns, opts)
	}
	if p.err != nil {
		return nil, p.err
	}
	uids := p.lists[min(p.calls, len(p.lists)-1)]
	p.calls++
	list := &unstructured.UnstructuredList{}
	for _, uid := range uids {
		pod := unstructured.Unstructured{Object: map[string]interface{}{}}
		pod.SetName("block-node-block-node-server-0")
		pod.SetUID(apitypes.UID(uid))
		list.Items = append(list.Items, pod)
	}
	return list, nil
}

func runPodRestartGuard(t *testing.T, kc CapsuleKubeClient, restartErr error) (*automa.Report, int) {
	t.Helper()
	provider := func(context.Context) (CapsuleKubeClient, error) { return kc, nil }
	pods := &blockNodePods{}
	restarts := 0
	record, err := recordBlockNodePods(bnCapsuleInputs(), provider, pods).Build()
	require.NoError(t, err)
	require.Equal(t, automa.StatusSuccess, record.Execute(context.Background()).Status)
	restart, err := restartBlockNodeIfNotRolled(bnCapsuleInputs(), provider, pods, func(context.Context) error {
		restarts++
		return restartErr
	}).Build()
	require.NoError(t, err)
	return restart.Execute(context.Background()), restarts
}

func TestBlockNodePodRestartGuard(t *testing.T) {
	for _, tc := range []struct {
		name     string
		lists    [][]string
		listErr  error
		restarts int
	}{
		{name: "same pod is restarted", lists: [][]string{{"a"}, {"a"}}, restarts: 1},
		{name: "rolled pod is left alone", lists: [][]string{{"a"}, {"b"}}, restarts: 0},
		{name: "pod that was down and came up is left alone", lists: [][]string{{}, {"b"}}, restarts: 0},
		{name: "old pod still listed is restarted", lists: [][]string{{"a"}, {"a", "b"}}, restarts: 1},
		{name: "no pod after the apply is restarted", lists: [][]string{{"a"}, {}}, restarts: 1},
		{name: "unreadable pods are restarted", listErr: kerrors.NewServiceUnavailable("down"), restarts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kc := &podSequence{fakeCapsuleClient: &fakeCapsuleClient{}, lists: tc.lists, err: tc.listErr}

			rpt, restarts := runPodRestartGuard(t, kc, nil)

			require.Equal(t, automa.StatusSuccess, rpt.Status, "%v", rpt.Error)
			assert.Equal(t, tc.restarts, restarts)
		})
	}
}

func TestBlockNodePodRestartGuard_RestartFailureHintsTheScaleUp(t *testing.T) {
	kc := &podSequence{fakeCapsuleClient: &fakeCapsuleClient{}, lists: [][]string{{"a"}}}

	rpt, _ := runPodRestartGuard(t, kc, errorx.IllegalState.New("pods did not terminate in time"))

	require.Equal(t, automa.StatusFailed, rpt.Status)
	assert.Contains(t, rpt.Error.Error(), "pods did not terminate in time")
	hints, ok := errx.Hints(rpt.Error)
	require.True(t, ok)
	assert.Contains(t, hints[1], "scale statefulset block-node-block-node-server --replicas=1")
}

// serviceTypes answers successive Service Lists with one block node Service of each type in turn.
type serviceTypes struct {
	*fakeCapsuleClient
	types []string
	calls int
}

func (s *serviceTypes) List(ctx context.Context, kind kube.ResourceKind, ns string, opts kube.WaitOptions) (*unstructured.UnstructuredList, error) {
	if kind != kube.KindService {
		return s.fakeCapsuleClient.List(ctx, kind, ns, opts)
	}
	t := s.types[min(s.calls, len(s.types)-1)]
	s.calls++
	svc := unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{"type": t}}}
	svc.SetName("block-node-block-node-server")
	return &unstructured.UnstructuredList{Items: []unstructured.Unstructured{svc}}, nil
}

func runServiceShapeGuard(t *testing.T, kc *serviceTypes) *automa.Report {
	t.Helper()
	provider := func(context.Context) (CapsuleKubeClient, error) { return kc, nil }
	record, heal := BlockNodeServiceShapeGuard(bnCapsuleInputs(), provider)
	r, err := record.Build()
	require.NoError(t, err)
	require.Equal(t, automa.StatusSuccess, r.Execute(context.Background()).Status)
	h, err := heal.Build()
	require.NoError(t, err)
	return h.Execute(context.Background())
}

func TestBlockNodeServiceShapeGuard_RestartsCiliumThroughTheProvider(t *testing.T) {
	kc := &serviceTypes{fakeCapsuleClient: &fakeCapsuleClient{}, types: []string{"ClusterIP", "LoadBalancer"}}

	rpt := runServiceShapeGuard(t, kc)

	require.Equal(t, automa.StatusSuccess, rpt.Status, "%v", rpt.Error)
	assert.Equal(t, []string{"kube-system/cilium"}, kc.restarted)
}

func TestBlockNodeServiceShapeGuard_UnchangedShapeLeavesCilium(t *testing.T) {
	kc := &serviceTypes{fakeCapsuleClient: &fakeCapsuleClient{}, types: []string{"LoadBalancer"}}

	rpt := runServiceShapeGuard(t, kc)

	require.Equal(t, automa.StatusSuccess, rpt.Status, "%v", rpt.Error)
	assert.Empty(t, kc.restarted)
}

func TestBlockNodeServiceShapeGuard_RestartFailureHintsTheManualRestart(t *testing.T) {
	kc := &serviceTypes{fakeCapsuleClient: &fakeCapsuleClient{restartErr: errorx.ExternalError.New("forbidden")}, types: []string{"ClusterIP", "LoadBalancer"}}

	rpt := runServiceShapeGuard(t, kc)

	require.Equal(t, automa.StatusFailed, rpt.Status)
	hints, ok := errx.Hints(rpt.Error)
	require.True(t, ok)
	assert.Contains(t, hints[0], "kubectl rollout restart ds/cilium -n kube-system")
}

func TestBlockNodeOperatorManagedNotice(t *testing.T) {
	managed := &fakeCapsuleClient{existing: map[string]string{"block-node": "deployed"}}
	unmanaged := &fakeCapsuleClient{existing: map[string]string{}}
	unreachable := func(context.Context) (CapsuleKubeClient, error) { return nil, errorx.ExternalError.New("no cluster") }

	notice := BlockNodeOperatorManagedNotice(context.Background(), "block-node-ns", "", managed.provider())
	assert.Contains(t, notice, "HelmCapsule block-node-ns/block-node")
	assert.Contains(t, notice, "--experimental")

	assert.Empty(t, BlockNodeOperatorManagedNotice(context.Background(), "block-node-ns", "block-node", unmanaged.provider()))
	assert.Empty(t, BlockNodeOperatorManagedNotice(context.Background(), "", "block-node", managed.provider()), "nothing deployed")
	assert.Empty(t, BlockNodeOperatorManagedNotice(context.Background(), "block-node-ns", "block-node", unreachable))
}
