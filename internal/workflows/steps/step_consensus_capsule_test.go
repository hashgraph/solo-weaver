// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/automa-saga/automa"
	operatorv1alpha1 "github.com/hashgraph/solo-operator/api/v1alpha1"
	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// fakeCapsuleClient is an in-memory CapsuleKubeClient for testing the config-CR
// apply policy without a cluster. `existing` maps CR name -> deployed content;
// `applied` records the CR names passed to ApplyTyped, in order; `deleted`
// records the CR names DeleteResource removed, in order. `pvcs` answers a PVC
// List; `released` records the PVCs RemoveOwnerReference changed. `dryRuns`
// records dry-run applies, which are not in `applied`; `dryRunErr` fails them.
// `applyErrs` gives the result of each real apply in order, and its last entry
// repeats; `applyCalls` counts the real applies.
type fakeCapsuleClient struct {
	existing    map[string]string
	nested      map[string]map[string]interface{}
	objects     map[string]map[string]interface{}
	applied     []string
	appliedObjs []runtime.Object
	dryRuns     []string
	dryRunObjs  []runtime.Object
	dryRunErr   error
	applyErrs   []error
	applyCalls  int
	deleted     []string
	listResult  *unstructured.UnstructuredList
	pvcs        []unstructured.Unstructured
	released    []string
	// storageClasses answers a StorageClass List; scListCalls counts those calls.
	storageClasses []unstructured.Unstructured
	scListErr      error
	scListCalls    int
	helmCapsules   []unstructured.Unstructured
	// restarted records "<namespace>/<name>" per RolloutRestart; restartErr fails it.
	restarted  []string
	restartErr error
}

func (f *fakeCapsuleClient) RolloutRestart(_ context.Context, _ kube.ResourceKind, namespace, name string) error {
	f.restarted = append(f.restarted, namespace+"/"+name)
	return f.restartErr
}

func (f *fakeCapsuleClient) WaitForResource(context.Context, kube.ResourceKind, string, string, kube.CheckFunc, time.Duration) error {
	return nil
}

func (f *fakeCapsuleClient) ResourceExists(_ context.Context, _, _, _, name string) (bool, error) {
	_, ok := f.existing[name]
	return ok, nil
}

func (f *fakeCapsuleClient) GetResourceNestedString(_ context.Context, _, _, _, name string, _ ...string) (string, error) {
	return f.existing[name], nil
}

func (f *fakeCapsuleClient) GetResourceNestedMap(_ context.Context, _, _, _, name string, fields ...string) (map[string]interface{}, bool, error) {
	if len(fields) == 0 {
		o, ok := f.objects[name]
		return o, ok, nil
	}
	m, ok := f.nested[name]
	return m, ok, nil
}

func (f *fakeCapsuleClient) ApplyTyped(_ context.Context, obj runtime.Object, opts ...kube.ApplyOption) error {
	name := obj.(interface{ GetName() string }).GetName()
	var po metav1.PatchOptions
	for _, opt := range opts {
		opt(&po)
	}
	if len(po.DryRun) > 0 {
		f.dryRuns = append(f.dryRuns, name)
		f.dryRunObjs = append(f.dryRunObjs, obj)
		return f.dryRunErr
	}
	f.applyCalls++
	if len(f.applyErrs) > 0 {
		err := f.applyErrs[0]
		if len(f.applyErrs) > 1 {
			f.applyErrs = f.applyErrs[1:]
		}
		if err != nil {
			return err
		}
	}
	f.applied = append(f.applied, name)
	f.appliedObjs = append(f.appliedObjs, obj)
	return nil
}

func (f *fakeCapsuleClient) List(_ context.Context, kind kube.ResourceKind, _ string, _ kube.WaitOptions) (*unstructured.UnstructuredList, error) {
	if kind == kube.KindPVC {
		return &unstructured.UnstructuredList{Items: f.pvcs}, nil
	}
	if kind == kube.KindHelmCapsule {
		return &unstructured.UnstructuredList{Items: f.helmCapsules}, nil
	}
	if kind == kube.KindStorageClass {
		f.scListCalls++
		if f.scListErr != nil {
			return nil, f.scListErr
		}
		return &unstructured.UnstructuredList{Items: f.storageClasses}, nil
	}
	if f.listResult != nil {
		return f.listResult, nil
	}
	return &unstructured.UnstructuredList{}, nil
}

func (f *fakeCapsuleClient) DeleteResource(_ context.Context, _, _, _, name string) (bool, error) {
	if _, ok := f.existing[name]; !ok {
		return false, nil
	}
	delete(f.existing, name)
	f.deleted = append(f.deleted, name)
	return true, nil
}

func (f *fakeCapsuleClient) RemoveOwnerReference(_ context.Context, _ kube.ResourceKind, _, name, ownerKind, ownerName string) (bool, error) {
	for i := range f.pvcs {
		if f.pvcs[i].GetName() != name {
			continue
		}
		var kept []metav1.OwnerReference
		for _, r := range f.pvcs[i].GetOwnerReferences() {
			if r.Kind != ownerKind || r.Name != ownerName {
				kept = append(kept, r)
			}
		}
		f.pvcs[i].SetOwnerReferences(kept)
		f.released = append(f.released, name)
		return true, nil
	}
	return false, nil
}

func (f *fakeCapsuleClient) provider() CapsuleKubeProvider {
	return func(context.Context) (CapsuleKubeClient, error) { return f, nil }
}

// --- PrecheckConsensusNotInstalled tests ---

func TestPrecheckConsensusNotInstalled_Absent(t *testing.T) {
	fake := &fakeCapsuleClient{existing: map[string]string{}}
	in := models.ConsensusNodeInputs{Namespace: "ns", OrbitName: "orbit", NodeId: 0}

	step, err := PrecheckConsensusNotInstalled(in, false, fake.provider()).Build()
	require.NoError(t, err)
	rpt := step.Execute(context.Background())
	assert.Equal(t, automa.StatusSuccess, rpt.Status, "absent capsule must pass without --force")
}

func TestPrecheckConsensusNotInstalled_ExistsNoForce(t *testing.T) {
	capsuleName := models.ConsensusCapsuleName("orbit", 0)
	fake := &fakeCapsuleClient{existing: map[string]string{capsuleName: "deployed"}}
	in := models.ConsensusNodeInputs{Namespace: "ns", OrbitName: "orbit", NodeId: 0}

	step, err := PrecheckConsensusNotInstalled(in, false, fake.provider()).Build()
	require.NoError(t, err)
	rpt := step.Execute(context.Background())
	assert.Equal(t, automa.StatusFailed, rpt.Status, "existing capsule without --force must fail")
	assert.Contains(t, rpt.Error.Error(), "already installed")
	assert.Contains(t, rpt.Error.Error(), "--force")
}

func TestPrecheckConsensusNotInstalled_ExistsWithForce(t *testing.T) {
	capsuleName := models.ConsensusCapsuleName("orbit", 0)
	fake := &fakeCapsuleClient{existing: map[string]string{capsuleName: "deployed"}}
	in := models.ConsensusNodeInputs{Namespace: "ns", OrbitName: "orbit", NodeId: 0}

	step, err := PrecheckConsensusNotInstalled(in, true, fake.provider()).Build()
	require.NoError(t, err)
	rpt := step.Execute(context.Background())
	assert.Equal(t, automa.StatusSuccess, rpt.Status, "existing capsule with --force must pass")
}

// --- consensusInputsWithConfigs helper ---

// consensusInputsWithConfigs returns inputs whose 11 config bodies are all set
// to content and whose per-file source is all set to source.
func consensusInputsWithConfigs(content, source string) models.ConsensusNodeInputs {
	in := models.ConsensusNodeInputs{Namespace: "ns", OrbitName: "orbit", NodeId: 0}
	in.ConfigLog4j2 = content
	in.ConfigSettings = content
	in.ConfigAppProperties = content
	in.ConfigAppOverrideProperties = content
	in.ConfigApiPermission = content
	in.ConfigBootstrap = content
	in.ConfigNodeProperties = content
	in.ConfigFeeSchedules = content
	in.ConfigSimpleFeesSchedules = content
	in.ConfigThrottles = content
	in.ConfigBlockNodes = content
	in.ConfigSources = map[string]string{
		models.ConfigKeyLog4j2:              source,
		models.ConfigKeySettings:            source,
		models.ConfigKeyAppProperties:       source,
		models.ConfigKeyAppOverride:         source,
		models.ConfigKeyApiPermission:       source,
		models.ConfigKeyBootstrap:           source,
		models.ConfigKeyNodeProperties:      source,
		models.ConfigKeyFeeSchedules:        source,
		models.ConfigKeySimpleFeesSchedules: source,
		models.ConfigKeyThrottles:           source,
		models.ConfigKeyBlockNodes:          source,
	}
	return in
}

func runEnsureConfigCRs(t *testing.T, in models.ConsensusNodeInputs, force bool, fake *fakeCapsuleClient) *automa.Report {
	t.Helper()
	step, err := EnsureConfigCRs(in, force, fake.provider()).Build()
	require.NoError(t, err)
	return step.Execute(context.Background())
}

// Fresh install: no CRs exist, so all 11 are created.
func TestEnsureConfigCRs_FreshInstall_CreatesAll(t *testing.T) {
	fake := &fakeCapsuleClient{existing: map[string]string{}}
	in := consensusInputsWithConfigs("v1", models.ConfigSourceEmbedded)

	report := runEnsureConfigCRs(t, in, false, fake)

	require.Equal(t, automa.StatusSuccess, report.Status, report.Error)
	assert.Len(t, fake.applied, 11, "every config CR should be created on a fresh install")
}

// Idempotent re-run: CRs exist with identical content, so nothing is applied.
func TestEnsureConfigCRs_Unchanged_NoApply(t *testing.T) {
	fresh := &fakeCapsuleClient{existing: map[string]string{}}
	in := consensusInputsWithConfigs("v1", models.ConfigSourceEmbedded)
	runEnsureConfigCRs(t, in, false, fresh) // seed the "deployed" set

	deployed := &fakeCapsuleClient{existing: map[string]string{}}
	for _, name := range fresh.applied {
		deployed.existing[name] = "v1"
	}

	report := runEnsureConfigCRs(t, in, false, deployed)

	require.Equal(t, automa.StatusSuccess, report.Status, report.Error)
	assert.Empty(t, deployed.applied, "unchanged config must not be re-applied")
}

// Re-run without a package (embedded) whose content differs from the deployed
// value must be refused — the embedded default may not silently overwrite.
func TestEnsureConfigCRs_EmbeddedDrift_RefusedWithoutForce(t *testing.T) {
	fresh := &fakeCapsuleClient{existing: map[string]string{}}
	runEnsureConfigCRs(t, consensusInputsWithConfigs("from-package", models.ConfigSourcePackage), false, fresh)

	deployed := &fakeCapsuleClient{existing: map[string]string{}}
	for _, name := range fresh.applied {
		deployed.existing[name] = "from-package"
	}

	// Now re-run with embedded defaults (no package) that differ.
	in := consensusInputsWithConfigs("embedded-default", models.ConfigSourceEmbedded)
	report := runEnsureConfigCRs(t, in, false, deployed)

	require.Equal(t, automa.StatusFailed, report.Status)
	require.Error(t, report.Error)
	assert.Contains(t, report.Error.Error(), "refusing to overwrite deployed config")
	assert.Empty(t, deployed.applied, "no CR should be overwritten when the change is refused")
}

// Re-run with a deployment package whose content differs is authoritative and
// updates every changed CR.
func TestEnsureConfigCRs_PackageUpdate_Applies(t *testing.T) {
	fresh := &fakeCapsuleClient{existing: map[string]string{}}
	runEnsureConfigCRs(t, consensusInputsWithConfigs("old", models.ConfigSourceEmbedded), false, fresh)

	deployed := &fakeCapsuleClient{existing: map[string]string{}}
	for _, name := range fresh.applied {
		deployed.existing[name] = "old"
	}

	in := consensusInputsWithConfigs("from-package", models.ConfigSourcePackage)
	report := runEnsureConfigCRs(t, in, false, deployed)

	require.Equal(t, automa.StatusSuccess, report.Status, report.Error)
	assert.Len(t, deployed.applied, 11, "a package update must apply to every changed CR")
}

// With --force, an embedded default that differs resets the deployed CR.
func TestEnsureConfigCRs_EmbeddedDrift_ForceResets(t *testing.T) {
	fresh := &fakeCapsuleClient{existing: map[string]string{}}
	runEnsureConfigCRs(t, consensusInputsWithConfigs("from-package", models.ConfigSourcePackage), false, fresh)

	deployed := &fakeCapsuleClient{existing: map[string]string{}}
	for _, name := range fresh.applied {
		deployed.existing[name] = "from-package"
	}

	in := consensusInputsWithConfigs("embedded-default", models.ConfigSourceEmbedded)
	report := runEnsureConfigCRs(t, in, true, deployed)

	require.Equal(t, automa.StatusSuccess, report.Status, report.Error)
	assert.Len(t, deployed.applied, 11, "--force must reset every CR to embedded defaults")
}

// Empty resolved content is a hard failure regardless of policy.
func TestEnsureConfigCRs_EmptyContent_Fails(t *testing.T) {
	fake := &fakeCapsuleClient{existing: map[string]string{}}
	in := consensusInputsWithConfigs("v1", models.ConfigSourceEmbedded)
	in.ConfigThrottles = "" // one empty file

	report := runEnsureConfigCRs(t, in, false, fake)

	require.Equal(t, automa.StatusFailed, report.Status)
	require.Error(t, report.Error)
	assert.Contains(t, strings.ToLower(report.Error.Error()), "empty")
}

// findCapsule returns the ConsensusCapsule applied by the step, failing if none.
func findCapsule(t *testing.T, objs []runtime.Object) *operatorv1alpha1.ConsensusCapsule {
	t.Helper()
	for _, o := range objs {
		if c, ok := o.(*operatorv1alpha1.ConsensusCapsule); ok {
			return c
		}
	}
	t.Fatal("no ConsensusCapsule was applied")
	return nil
}

// TestCreateConsensusCapsule_MatchesOperatorContract pins the capsule spec to the
// solo-operator contract verified against docs/example: the mandatory UC sidecar
// is enabled, the image is split into repository/imageName/tag, and every config
// *Ref uses the canonical config-CR name. These are the exact fields whose drift
// left the capsule stuck (UCSidecarRequired / ConfigMap-not-found / ImageRequired).
func TestCreateConsensusCapsule_MatchesOperatorContract(t *testing.T) {
	fake := &fakeCapsuleClient{existing: map[string]string{}}
	in := models.ConsensusNodeInputs{
		Namespace:          "hiero-network-1",
		OrbitName:          "hiero-network-1",
		NodeId:             0,
		AccountId:          "0.0.3",
		Weight:             500,
		ConsensusImageRepo: "gcr.io/hedera-registry/consensus-node",
		ConsensusImageTag:  "0.74.2",
		GrpcTlsSecret:      "node0-grpc-tls-keys",
		SigningSecret:      "node0-gossip-keys",
	}

	step, err := CreateConsensusCapsule(in, fake.provider(), nil).Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())
	require.Equal(t, automa.StatusSuccess, report.Status, report.Error)

	capsule := findCapsule(t, fake.appliedObjs)

	// Mandatory UC sidecar (UCSidecarRequired otherwise).
	require.NotNil(t, capsule.Spec.PodProperties.Containers.UC)
	assert.True(t, capsule.Spec.PodProperties.Containers.UC.Enabled, "uc sidecar must be enabled")

	// Image must be split repository/imageName:tag (ImageRequired otherwise).
	sv := capsule.Spec.PodProperties.Containers.ConsensusNode.SoftwareVersion
	require.NotNil(t, sv)
	assert.Equal(t, "gcr.io/hedera-registry", sv.Repository)
	assert.Equal(t, "consensus-node", sv.ImageName)
	assert.Equal(t, "0.74.2", sv.ImageTag)

	// Explicit Java heap + resources must be set — without them the 0.74 node
	// stalls on startup. Unset inputs fall back to the ConsensusDefault* values.
	cn := capsule.Spec.PodProperties.Containers.ConsensusNode
	assert.Equal(t, models.ConsensusDefaultContainerName, cn.Name)
	assert.Equal(t, models.ConsensusDefaultJavaHeapMin, cn.JavaHeapMin)
	assert.Equal(t, models.ConsensusDefaultJavaHeapMax, cn.JavaHeapMax)
	assert.Equal(t, models.ConsensusDefaultJavaOpts, cn.JavaOpts)
	require.NotNil(t, cn.Resources)
	assert.Equal(t, models.ConsensusDefaultCPULimit, cn.Resources.Limits.Cpu().String())
	assert.Equal(t, models.ConsensusDefaultMemoryLimit, cn.Resources.Limits.Memory().String())
	assert.Equal(t, models.ConsensusDefaultCPURequest, cn.Resources.Requests.Cpu().String())
	assert.Equal(t, models.ConsensusDefaultMemoryRequest, cn.Resources.Requests.Memory().String())

	// Every config *Ref must use the canonical config-CR name (ConfigMap-not-found
	// otherwise). These literals are the names from solo-operator docs/example.
	scope := models.ConsensusNodeScope(in.NodeId)
	cases := []struct {
		field string
		key   string
		want  string
		got   string
	}{
		{"Log4j2ConfigRef", models.ConfigKeyLog4j2, "node0-log4j2", capsule.Spec.Log4j2ConfigRef},
		{"SettingsConfigRef", models.ConfigKeySettings, "node0-settings", capsule.Spec.SettingsConfigRef},
		{"ApplicationPropertiesRef", models.ConfigKeyAppProperties, "node0-application-properties", capsule.Spec.ApplicationPropertiesRef},
		{"ApplicationOverridePropertiesRef", models.ConfigKeyAppOverride, "node0-application-override-properties", capsule.Spec.ApplicationOverridePropertiesRef},
		{"ApiPermissionPropertiesRef", models.ConfigKeyApiPermission, "node0-api-permission-properties", capsule.Spec.ApiPermissionPropertiesRef},
		{"BootstrapPropertiesRef", models.ConfigKeyBootstrap, "node0-bootstrap-properties", capsule.Spec.BootstrapPropertiesRef},
		{"NodePropertiesRef", models.ConfigKeyNodeProperties, "node0-node-properties", capsule.Spec.NodePropertiesRef},
		{"FeeSchedulesRef", models.ConfigKeyFeeSchedules, "node0-fee-schedules", capsule.Spec.FeeSchedulesRef},
		{"SimpleFeesSchedulesRef", models.ConfigKeySimpleFeesSchedules, "node0-simple-fee-schedules", capsule.Spec.SimpleFeesSchedulesRef},
		{"ThrottlesConfigRef", models.ConfigKeyThrottles, "node0-throttles", capsule.Spec.ThrottlesConfigRef},
		{"BlockNodesConfigRef", models.ConfigKeyBlockNodes, "node0-block-nodes", capsule.Spec.BlockNodesConfigRef},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, c.got, "%s must equal the canonical example name", c.field)
		assert.Equal(t, models.ConsensusConfigCRName(scope, c.key), c.got,
			"%s must equal ConsensusConfigCRName so EnsureConfigCRs and the capsule ref never drift", c.field)
	}
}

func TestCreateConsensusCapsule_MultiRegistrySource(t *testing.T) {
	fake := &fakeCapsuleClient{existing: map[string]string{}}
	in := models.ConsensusNodeInputs{
		Namespace:          "hiero-network-1",
		OrbitName:          "hiero-network-1",
		NodeId:             0,
		AccountId:          "0.0.3",
		Weight:             500,
		ConsensusImageRepo: "gcr.io/hedera-registry/consensus-node",
		ConsensusImageTag:  "0.74.2",
		// Host-keyed selector: each registry resolves its own secret by host.
		ImagePullSecrets: models.PullSecretSelector{ByHost: map[string]string{
			"gcr.io":    "gcr-creds",
			"docker.io": "docker-creds",
		}},
		ConsensusImageSource: &models.ImageSource{
			Repositories: []models.ImageRepositoryRef{
				{Repository: "gcr.io/hedera-registry", ImageName: "consensus-node", ImageTag: "0.74.2"},
				{Repository: "docker.io/hashgraph", ImageName: "consensus-node", ImageTag: "0.74.2"},
			},
			LayerHashes: map[string][]string{
				"linux/amd64": {"sha256:aaa", "sha256:bbb"},
				"linux/arm64": {"sha256:ccc"},
			},
		},
	}

	step, err := CreateConsensusCapsule(in, fake.provider(), nil).Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())
	require.Equal(t, automa.StatusSuccess, report.Status, report.Error)

	capsule := findCapsule(t, fake.appliedObjs)
	cn := capsule.Spec.PodProperties.Containers.ConsensusNode

	// SoftwareVersion is dropped when a source is set — one of the two is enough
	// per the v0.8.0 contract (hashgraph/solo-operator#1372), and leaving a
	// synthesized registries[0] duplicate on the CR would be misleading.
	assert.Nil(t, cn.SoftwareVersion, "source replaces the single SoftwareVersion")

	src := cn.SoftwareVersionSource
	require.NotNil(t, src)
	require.Len(t, src.ImageRepositories, 2)
	assert.Equal(t, "gcr.io/hedera-registry", src.ImageRepositories[0].Repository)
	assert.Equal(t, "consensus-node", src.ImageRepositories[0].ImageName)
	assert.Equal(t, "0.74.2", src.ImageRepositories[0].ImageTag)
	assert.Equal(t, "docker.io/hashgraph", src.ImageRepositories[1].Repository)
	// Each candidate carries its own host-resolved pull secret, not a shared one.
	require.Len(t, src.ImageRepositories[0].ImagePullSecrets, 1)
	assert.Equal(t, "gcr-creds", src.ImageRepositories[0].ImagePullSecrets[0].Name)
	require.Len(t, src.ImageRepositories[1].ImagePullSecrets, 1)
	assert.Equal(t, "docker-creds", src.ImageRepositories[1].ImagePullSecrets[0].Name)

	// Verification entries are emitted one per platform, in sorted platform order.
	require.Len(t, src.ImageVerificationSpec, 2)
	assert.Equal(t, "linux", src.ImageVerificationSpec[0].OS)
	assert.Equal(t, "amd64", src.ImageVerificationSpec[0].Architecture)
	assert.Equal(t, []string{"sha256:aaa", "sha256:bbb"}, src.ImageVerificationSpec[0].LayerHashes)
	assert.Equal(t, "arm64", src.ImageVerificationSpec[1].Architecture)
	// Weaver defaults a multi-registry source to Sequential so the manifest's
	// primary (registries[0]) is tried first — deterministic failover.
	assert.Equal(t, "Sequential", src.SelectionStrategy)
}

func TestCreateConsensusCapsule_StartPolicy(t *testing.T) {
	for _, policy := range []string{"", models.StartPolicyAuto, models.StartPolicyManual} {
		t.Run("policy="+policy, func(t *testing.T) {
			fake := &fakeCapsuleClient{existing: map[string]string{}}
			in := models.ConsensusNodeInputs{
				Namespace:          "hiero-network-1",
				OrbitName:          "hiero-network-1",
				AccountId:          "0.0.3",
				Weight:             500,
				ConsensusImageRepo: "gcr.io/hedera-registry/consensus-node",
				ConsensusImageTag:  "0.74.2",
				StartPolicy:        policy,
			}

			step, err := CreateConsensusCapsule(in, fake.provider(), nil).Build()
			require.NoError(t, err)
			report := step.Execute(context.Background())
			require.Equal(t, automa.StatusSuccess, report.Status, report.Error)

			spec := findCapsule(t, fake.appliedObjs).Spec
			assert.Equal(t, policy, string(spec.StartPolicy))
			assert.Empty(t, spec.DesiredRunState, "install must not own desiredRunState")
		})
	}
}

func TestCreateConsensusCapsule_NoSource_SingleSoftwareVersion(t *testing.T) {
	fake := &fakeCapsuleClient{existing: map[string]string{}}
	in := models.ConsensusNodeInputs{
		Namespace:          "hiero-network-1",
		OrbitName:          "hiero-network-1",
		NodeId:             0,
		AccountId:          "0.0.3",
		Weight:             500,
		ConsensusImageRepo: "gcr.io/hedera-registry/consensus-node",
		ConsensusImageTag:  "0.74.2",
		// ConsensusImageSource intentionally nil.
	}

	step, err := CreateConsensusCapsule(in, fake.provider(), nil).Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())
	require.Equal(t, automa.StatusSuccess, report.Status, report.Error)

	cn := findCapsule(t, fake.appliedObjs).Spec.PodProperties.Containers.ConsensusNode
	require.NotNil(t, cn.SoftwareVersion)
	assert.Nil(t, cn.SoftwareVersionSource, "no manifest source ⇒ single SoftwareVersion only")
}

func TestCreateConsensusCapsule_PreservesExistingSourceWhenNoManifest(t *testing.T) {
	capsuleName := models.ConsensusCapsuleName("hiero-network-1", 0)
	existing := &operatorv1alpha1.SoftwareVersionSource{
		ImageRepositories: []operatorv1alpha1.ImageRepository{
			{Repository: "gcr.io/hedera-registry", ImageName: "consensus-node", ImageTag: "0.74.2"},
			{Repository: "docker.io/hashgraph", ImageName: "consensus-node", ImageTag: "0.74.2"},
		},
		ImageVerificationSpec: []operatorv1alpha1.ImageVerificationSpec{
			{OS: "linux", Architecture: "amd64", LayerHashes: []string{"sha256:aaa"}},
		},
	}
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(existing)
	require.NoError(t, err)

	fake := &fakeCapsuleClient{
		existing: map[string]string{},
		nested:   map[string]map[string]interface{}{capsuleName: m},
	}
	in := models.ConsensusNodeInputs{
		Namespace:          "hiero-network-1",
		OrbitName:          "hiero-network-1",
		NodeId:             0,
		AccountId:          "0.0.3",
		Weight:             500,
		ConsensusImageRepo: "gcr.io/hedera-registry/consensus-node",
		ConsensusImageTag:  "0.74.2",
		// No manifest source this run, and the image was not pinned by the user.
		ConsensusImageSource: nil,
		ImagePinned:          false,
	}

	step, err := CreateConsensusCapsule(in, fake.provider(), nil).Build()
	require.NoError(t, err)
	require.Equal(t, automa.StatusSuccess, step.Execute(context.Background()).Status)

	cn := findCapsule(t, fake.appliedObjs).Spec.PodProperties.Containers.ConsensusNode
	require.NotNil(t, cn.SoftwareVersionSource, "existing source must be preserved so SSA does not drop it")
	require.Len(t, cn.SoftwareVersionSource.ImageRepositories, 2)
	assert.Equal(t, "docker.io/hashgraph", cn.SoftwareVersionSource.ImageRepositories[1].Repository)
	// Preserve path also drops the synthesized SoftwareVersion, keeping the CR to
	// exactly one of the two fields.
	assert.Nil(t, cn.SoftwareVersion, "source replaces the single SoftwareVersion on the preserve path too")
}

func TestCreateConsensusCapsule_PinnedDropsExistingSource(t *testing.T) {
	capsuleName := models.ConsensusCapsuleName("hiero-network-1", 0)
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&operatorv1alpha1.SoftwareVersionSource{
		ImageRepositories:     []operatorv1alpha1.ImageRepository{{Repository: "r", ImageName: "n", ImageTag: "t"}},
		ImageVerificationSpec: []operatorv1alpha1.ImageVerificationSpec{{OS: "linux", Architecture: "amd64", LayerHashes: []string{"sha256:aaa"}}},
	})
	require.NoError(t, err)

	fake := &fakeCapsuleClient{
		existing: map[string]string{},
		nested:   map[string]map[string]interface{}{capsuleName: m},
	}
	in := models.ConsensusNodeInputs{
		Namespace:          "hiero-network-1",
		OrbitName:          "hiero-network-1",
		NodeId:             0,
		AccountId:          "0.0.3",
		Weight:             500,
		ConsensusImageRepo: "gcr.io/hedera-registry/consensus-node",
		ConsensusImageTag:  "0.74.2",
		ImagePinned:        true, // user pinned via --image-repo/--image-tag
	}

	step, err := CreateConsensusCapsule(in, fake.provider(), nil).Build()
	require.NoError(t, err)
	require.Equal(t, automa.StatusSuccess, step.Execute(context.Background()).Status)

	cn := findCapsule(t, fake.appliedObjs).Spec.PodProperties.Containers.ConsensusNode
	assert.Nil(t, cn.SoftwareVersionSource, "an explicit pin must drop the existing source")
	// With no source, the single SoftwareVersion is the one of the two we emit.
	require.NotNil(t, cn.SoftwareVersion, "pinned install keeps the single SoftwareVersion")
	assert.Equal(t, "gcr.io/hedera-registry", cn.SoftwareVersion.Repository)
}

func TestBuildSoftwareVersionSource(t *testing.T) {
	var none models.PullSecretSelector

	// nil / empty inputs yield no source.
	assert.Nil(t, buildSoftwareVersionSource(nil, none))
	assert.Nil(t, buildSoftwareVersionSource(&models.ImageSource{}, none))
	assert.Nil(t, buildSoftwareVersionSource(&models.ImageSource{
		Repositories: []models.ImageRepositoryRef{{Repository: "r", ImageName: "n", ImageTag: "t"}},
	}, none), "no layer hashes ⇒ nil")

	// A source with a platform key that has no OS/arch split is skipped; if it is
	// the only entry the whole source is nil (nothing verifiable).
	assert.Nil(t, buildSoftwareVersionSource(&models.ImageSource{
		Repositories: []models.ImageRepositoryRef{{Repository: "r", ImageName: "n", ImageTag: "t"}},
		LayerHashes:  map[string][]string{"bogus": {"sha256:x"}},
	}, none))

	// No secret selected for the host ⇒ no ImagePullSecrets on that repository.
	src := buildSoftwareVersionSource(&models.ImageSource{
		Repositories: []models.ImageRepositoryRef{{Repository: "ghcr.io/x", ImageName: "n", ImageTag: "t"}},
		LayerHashes:  map[string][]string{"linux/amd64": {"sha256:x"}},
	}, none)
	require.NotNil(t, src)
	assert.Nil(t, src.ImageRepositories[0].ImagePullSecrets)

	// The selector resolves the secret by registry host.
	src = buildSoftwareVersionSource(&models.ImageSource{
		Repositories: []models.ImageRepositoryRef{{Repository: "ghcr.io/x", ImageName: "n", ImageTag: "t"}},
		LayerHashes:  map[string][]string{"linux/amd64": {"sha256:x"}},
	}, models.PullSecretSelector{ByHost: map[string]string{"ghcr.io": "regcred"}})
	require.NotNil(t, src)
	require.Len(t, src.ImageRepositories[0].ImagePullSecrets, 1)
	assert.Equal(t, "regcred", src.ImageRepositories[0].ImagePullSecrets[0].Name)
}

// TestBuildSoftwareVersionSource_MultiRegistrySecrets checks the secret wiring for
// a source with several registries: only one host is mapped, so its secret must
// land on that repo alone and the other repo must stay secret-free. The
// coordinates are solo-operator 0.7.3, which ships the same image (index digest
// sha256:0c3ce3ca...) on both registries, so the shared layer hashes are valid.
func TestBuildSoftwareVersionSource_MultiRegistrySecrets(t *testing.T) {
	src := &models.ImageSource{
		Repositories: []models.ImageRepositoryRef{
			// Mapped host: gets the secret.
			{Repository: "ghcr.io/hashgraph/solo-operator", ImageName: "solo-operator", ImageTag: "0.7.3"},
			// Unmapped host: no secret.
			{Repository: "artifacts.hashgraph.io/solo-operator-docker-release-local", ImageName: "solo-operator", ImageTag: "0.7.3"},
		},
		// Real layer hashes for 0.7.3 (first two layers per platform).
		LayerHashes: map[string][]string{
			"linux/amd64": {
				"sha256:1c317bff3f3e33a6b7a13902b0ef7e0e700629354685f95643921e136031253b",
				"sha256:2cc7ee286bf3a9e6af5f71756d7fc8e22e23ce65fec9047d774511ffcef79fa8",
			},
			"linux/arm64": {
				"sha256:ff1b1d6ec9ee394d02ddd22a2a44618da9813780d28b83c5859eaf67a4f9fd05",
				"sha256:401d177fd1e8a1e0d7a48139788d026e9a2e919ccb122bedd110ac7cf351f53e",
			},
		},
	}
	// Map only the private host; the public host is left unmapped.
	sel := models.PullSecretSelector{ByHost: map[string]string{"ghcr.io": "private-registry-creds"}}

	out := buildSoftwareVersionSource(src, sel)
	require.NotNil(t, out)
	require.Len(t, out.ImageRepositories, 2)

	// Private registry (ghcr.io) carries the pull secret.
	require.Len(t, out.ImageRepositories[0].ImagePullSecrets, 1)
	assert.Equal(t, "private-registry-creds", out.ImageRepositories[0].ImagePullSecrets[0].Name)
	// Public registry (artifacts.hashgraph.io) carries no secret.
	assert.Nil(t, out.ImageRepositories[1].ImagePullSecrets)

	// Both platforms are verified, in sorted order.
	require.Len(t, out.ImageVerificationSpec, 2)
	assert.Equal(t, "amd64", out.ImageVerificationSpec[0].Architecture)
	assert.Equal(t, "arm64", out.ImageVerificationSpec[1].Architecture)
}

// TestCreateConsensusCapsule_SelectionStrategy verifies the three-way precedence:
// --registry-selection-strategy flag > manifest selectionStrategy > weaver
// default (Sequential).
func TestCreateConsensusCapsule_SelectionStrategy(t *testing.T) {
	mkInputs := func(flag, manifestStrategy string) models.ConsensusNodeInputs {
		return models.ConsensusNodeInputs{
			Namespace:                 "hiero-network-1",
			OrbitName:                 "hiero-network-1",
			NodeId:                    0,
			AccountId:                 "0.0.3",
			Weight:                    500,
			ConsensusImageRepo:        "gcr.io/hedera-registry/consensus-node",
			ConsensusImageTag:         "0.74.2",
			RegistrySelectionStrategy: flag,
			ConsensusImageSource: &models.ImageSource{
				Repositories: []models.ImageRepositoryRef{
					{Repository: "gcr.io/hedera-registry", ImageName: "consensus-node", ImageTag: "0.74.2"},
					{Repository: "docker.io/hashgraph", ImageName: "consensus-node", ImageTag: "0.74.2"},
				},
				LayerHashes:       map[string][]string{"linux/amd64": {"sha256:aaa"}},
				SelectionStrategy: manifestStrategy,
			},
		}
	}

	run := func(t *testing.T, flag, manifest, want string) {
		t.Helper()
		fake := &fakeCapsuleClient{existing: map[string]string{}}
		step, err := CreateConsensusCapsule(mkInputs(flag, manifest), fake.provider(), nil).Build()
		require.NoError(t, err)
		require.Equal(t, automa.StatusSuccess, step.Execute(context.Background()).Status)
		src := findCapsule(t, fake.appliedObjs).Spec.PodProperties.Containers.ConsensusNode.SoftwareVersionSource
		require.NotNil(t, src)
		assert.Equal(t, want, src.SelectionStrategy)
	}

	// No flag, no manifest ⇒ weaver default Sequential (deterministic failover).
	run(t, "", "", "Sequential")
	// Manifest alone is honoured when no flag is set.
	run(t, "", "Random", "Random")
	// Explicit flag beats the manifest.
	run(t, models.RegistrySelectionRandom, "Sequential", "Random")
	run(t, models.RegistrySelectionSequential, "Random", "Sequential")
	// Explicit flag with no manifest.
	run(t, models.RegistrySelectionSequential, "", "Sequential")
}

func TestSplitConsensusImage(t *testing.T) {
	repo, name := splitConsensusImage("gcr.io/hedera-registry/consensus-node")
	assert.Equal(t, "gcr.io/hedera-registry", repo)
	assert.Equal(t, "consensus-node", name)

	// No slash: whole value is the image name, empty repository.
	repo, name = splitConsensusImage("consensus-node")
	assert.Equal(t, "", repo)
	assert.Equal(t, "consensus-node", name)
}

// --- EnsureOrbit guard ---

func TestEnsureOrbit_ExistingOrbitMustMatchTheInstall(t *testing.T) {
	orbitSpec := func(daemon bool, ledger, chain string, extra map[string]interface{}) map[string]interface{} {
		network := map[string]interface{}{"ledgerId": ledger}
		if chain != "" {
			network["chainId"] = chain
		}
		consensus := map[string]interface{}{}
		if daemon {
			consensus["provisionerDaemonEnabled"] = true
		}
		spec := map[string]interface{}{"network": network, "consensus": consensus}
		for k, v := range extra {
			spec[k] = v
		}
		return spec
	}
	in := models.ConsensusNodeInputs{
		Namespace: "ns", OrbitName: "orbit", LedgerId: "0x00", ChainId: "295", ProvisionerDaemonEnabled: true,
	}

	daemonOff := in
	daemonOff.ProvisionerDaemonEnabled = false

	tests := []struct {
		name      string
		live      map[string]interface{}
		inputs    models.ConsensusNodeInputs
		wantField string // non-empty = expect a conflict failure naming this field
		wantFill  bool   // true = expect a fill-in (success that re-applies the Orbit)
	}{
		{name: "matches", live: orbitSpec(true, "0x00", "295", nil), inputs: in},
		{name: "daemon mode conflicts (live true, want false)", live: orbitSpec(true, "0x00", "295", nil), inputs: daemonOff, wantField: "provisionerDaemonEnabled"},
		// The CRD defaults a present consensus section's daemon flag, so a live false is set.
		{name: "daemon mode conflicts (live false, want true)", live: orbitSpec(false, "0x00", "295", nil), inputs: in, wantField: "provisionerDaemonEnabled"},
		{name: "ledgerId differs", live: orbitSpec(true, "0x01", "295", nil), inputs: in, wantField: "ledgerId"},
		{name: "chainId differs", live: orbitSpec(true, "0x00", "296", nil), inputs: in, wantField: "chainId"},
		{name: "orbit has a deploymentModel the install does not request", live: orbitSpec(true, "0x00", "295",
			map[string]interface{}{"deploymentModel": "MultipleKubernetesClusters"}), inputs: in, wantField: "deploymentModel"},
		{name: "requireDigestOnDeploy set on the Orbit", live: orbitSpec(true, "0x00", "295",
			map[string]interface{}{"requireDigestOnDeploy": true}), inputs: in, wantField: "requireDigestOnDeploy"},
		{name: "empty chainId equals zero", live: orbitSpec(false, "0x00", "0", nil),
			inputs: models.ConsensusNodeInputs{Namespace: "ns", OrbitName: "orbit", LedgerId: "0x00"}},
		// A minimal Orbit (empty genesis, e.g. created by a block node install) is
		// adopted: no conflict, and the install fills in its consensus settings.
		{name: "minimal Orbit is filled in", live: map[string]interface{}{}, inputs: in, wantFill: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeCapsuleClient{
				existing: map[string]string{"orbit": "deployed"},
				nested:   map[string]map[string]interface{}{"orbit": tc.live},
			}
			step, err := EnsureOrbit(tc.inputs, fake.provider()).Build()
			require.NoError(t, err)
			rpt := step.Execute(context.Background())
			switch {
			case tc.wantField != "":
				assert.Equal(t, automa.StatusFailed, rpt.Status)
				assert.Contains(t, rpt.Error.Error(), tc.wantField)
				assert.Empty(t, fake.applied, "a conflicting Orbit must not be re-applied")
			case tc.wantFill:
				assert.Equal(t, automa.StatusSuccess, rpt.Status)
				assert.NotEmpty(t, fake.applied, "a consensus-uninitialized Orbit must be filled in")
			default:
				assert.Equal(t, automa.StatusSuccess, rpt.Status)
				assert.Empty(t, fake.applied, "a matching Orbit must not be re-applied")
			}
		})
	}
}

func capsuleSecretsFor(t *testing.T, fake *fakeCapsuleClient, in models.ConsensusNodeInputs) (*operatorv1alpha1.ConsensusSecretResources, automa.TypeStatus, error) {
	t.Helper()
	step, err := CreateConsensusCapsule(in, fake.provider(), nil).Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())
	if report.Status != automa.StatusSuccess {
		return nil, report.Status, report.Error
	}
	return findCapsule(t, fake.appliedObjs).Spec.Secrets.SecretResources, report.Status, nil
}

func secretInputs() models.ConsensusNodeInputs {
	return models.ConsensusNodeInputs{
		Namespace:          "hiero-network-1",
		OrbitName:          "hiero-network-1",
		NodeId:             2,
		AccountId:          "0.0.5",
		Weight:             500,
		ConsensusImageRepo: "gcr.io/hedera-registry/consensus-node",
		ConsensusImageTag:  "0.74.2",
		GrpcTlsSecret:      "node2-grpc-tls-keys",
		SigningSecret:      "node2-gossip-keys",
	}
}

// The capsule must reference the neutral, index-free inner keys that
// `consensus keys import` writes, and the admin public key secret when one was
// resolved.
func TestCreateConsensusCapsule_NeutralKeyNamesAndAdminKey(t *testing.T) {
	in := secretInputs()
	in.SigningSecret = "node2-gossip-keys-20261101-3fa9c2e1"
	in.GrpcTlsSecret = "node2-grpc-tls-keys-20261101-b71e04aa"
	in.AdminKeySecret = "node2-admin-pubkey-9c0d1e2f"
	fake := &fakeCapsuleClient{existing: map[string]string{in.AdminKeySecret: "x"}}
	sr, status, err := capsuleSecretsFor(t, fake, in)
	require.Equal(t, automa.StatusSuccess, status, err)

	assert.Equal(t, in.SigningSecret, sr.SigningPrivateKey.SecretName)
	assert.Equal(t, "s-private.pem", sr.SigningPrivateKey.KeyName)
	assert.Equal(t, "s-public.pem", sr.SigningPublicCertificate.KeyName)
	assert.Equal(t, in.GrpcTlsSecret, sr.GrpcTlsPrivateKey.SecretName)
	assert.Equal(t, "hedera.key", sr.GrpcTlsPrivateKey.KeyName)
	assert.Equal(t, "hedera.crt", sr.GrpcTlsPublicCertificate.KeyName)
	require.NotNil(t, sr.AdminPublicKey)
	assert.Equal(t, in.AdminKeySecret, sr.AdminPublicKey.SecretName)
	assert.Equal(t, "admin.pub", sr.AdminPublicKey.KeyName)
}

func TestCreateConsensusCapsule_NoAdminKeyWhenNoneResolved(t *testing.T) {
	sr, status, err := capsuleSecretsFor(t, &fakeCapsuleClient{existing: map[string]string{}}, secretInputs())
	require.Equal(t, automa.StatusSuccess, status, err)
	assert.Nil(t, sr.AdminPublicKey)
}

func TestCreateConsensusCapsule_MissingAdminKeySecretFails(t *testing.T) {
	in := secretInputs()
	in.AdminKeySecret = "my-admin"

	_, status, err := capsuleSecretsFor(t, &fakeCapsuleClient{existing: map[string]string{}}, in)
	assert.NotEqual(t, automa.StatusSuccess, status, "a named admin secret that is missing must fail")
	require.Error(t, err)

	sr, status, err := capsuleSecretsFor(t, &fakeCapsuleClient{existing: map[string]string{"my-admin": "x"}}, in)
	require.Equal(t, automa.StatusSuccess, status, err)
	assert.Equal(t, "my-admin", sr.AdminPublicKey.SecretName)
}
