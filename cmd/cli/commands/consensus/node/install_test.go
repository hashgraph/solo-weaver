// SPDX-License-Identifier: Apache-2.0

package node

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/hashgraph/solo-weaver/internal/consensus/pvcplan"
	"github.com/hashgraph/solo-weaver/internal/ui"
	"github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pkgWithAdminKeys returns a package dir; with content it also writes node-admin-keys.json.
func pkgWithAdminKeys(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	if content != "" {
		path := filepath.Join(dir, nodeAdminKeysPath)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	return dir
}

// confirmSpy records whether the prompt ran and returns the given answer.
func confirmSpy(answer bool, err error) (func() (bool, error), *bool) {
	called := false
	return func() (bool, error) {
		called = true
		return answer, err
	}, &called
}

func TestCheckNodeAdminKeys_Present(t *testing.T) {
	confirm, called := confirmSpy(false, nil)
	require.NoError(t, checkNodeAdminKeys(pkgWithAdminKeys(t, `{"0":"ab"}`), false, false, confirm))
	assert.False(t, *called)
}

func TestCheckNodeAdminKeys_NoPackage(t *testing.T) {
	confirm, called := confirmSpy(false, nil)
	require.NoError(t, checkNodeAdminKeys(" ", false, false, confirm))
	assert.False(t, *called)
}

func TestCheckNodeAdminKeys_MissingNonInteractiveFails(t *testing.T) {
	confirm, called := confirmSpy(true, nil)
	err := checkNodeAdminKeys(pkgWithAdminKeys(t, ""), false, false, confirm)
	require.ErrorContains(t, err, "node-admin-keys.json")
	assert.False(t, *called)
}

func TestCheckNodeAdminKeys_EmptyFileCountsAsMissing(t *testing.T) {
	for _, content := range []string{"", " \n\t"} {
		dir := pkgWithAdminKeys(t, "x")
		require.NoError(t, os.WriteFile(filepath.Join(dir, nodeAdminKeysPath), []byte(content), 0o644))
		confirm, _ := confirmSpy(true, nil)
		require.Error(t, checkNodeAdminKeys(dir, false, false, confirm), "content %q", content)
	}
}

func TestCheckNodeAdminKeys_MissingAllowed(t *testing.T) {
	confirm, called := confirmSpy(false, nil)
	require.NoError(t, checkNodeAdminKeys(pkgWithAdminKeys(t, ""), true, true, confirm))
	assert.False(t, *called)
}

func TestCheckNodeAdminKeys_MissingInteractive(t *testing.T) {
	dir := pkgWithAdminKeys(t, "")

	yes, called := confirmSpy(true, nil)
	require.NoError(t, checkNodeAdminKeys(dir, false, true, yes))
	assert.True(t, *called)

	no, _ := confirmSpy(false, nil)
	require.ErrorContains(t, checkNodeAdminKeys(dir, false, true, no), "aborted")

	boom := errors.New("prompt failed")
	failing, _ := confirmSpy(false, boom)
	require.ErrorIs(t, checkNodeAdminKeys(dir, false, true, failing), boom)
}

// recreateConfirm records whether a PVC prompt ran and returns the given answer.
func recreateConfirm(answer bool) (func(string, string, bool) (bool, error), *bool) {
	called := false
	return func(string, string, bool) (bool, error) {
		called = true
		return answer, nil
	}, &called
}

// previewFinder returns the given lookup result and records whether the lookup ran.
func previewFinder(p pvcplan.Preview, err error) (func() (pvcplan.Preview, error), *bool) {
	called := false
	return func() (pvcplan.Preview, error) {
		called = true
		return p, err
	}, &called
}

var savedRef = models.ConsensusPVCRef{Name: "orbit-consensus-0-saved", UID: "uid-saved"}

var removePreview = pvcplan.Preview{
	Remove:      []models.ConsensusPVCRef{savedRef},
	RemoveLines: []string{"orbit-consensus-0-saved (500Gi)"},
}

var unmountedPreview = pvcplan.Preview{
	Unmounted:      []models.ConsensusPVCRef{savedRef},
	UnmountedLines: []string{"saved is emptydir, but PVC orbit-consensus-0-saved exists"},
	Keep:           "--volume name=saved,type=pvc,size=1Gi",
}

// recreateGates: --recreate-pvcs in a terminal, without --force.
var recreateGates = pvcPromptGates{recreate: true, canConfirm: true, namespace: "ns"}

// unmountedGates: an interactive install without --recreate-pvcs.
var unmountedGates = pvcPromptGates{canConfirm: true, shouldPrompt: true, namespace: "ns"}

// #1473: the CLI lookup uses the same OrbitName as the install handler.
func TestPVCLookupInputs_UsesSharedOrbitName(t *testing.T) {
	in := pvcLookupInputs(models.ConsensusNodeInputs{Namespace: "orbit-ns", OrbitName: "stale"})
	assert.Equal(t, models.ConsensusOrbitName("orbit-ns"), in.OrbitName)
}

func TestCheckPVCPrompts_NoPromptSkipsLookup(t *testing.T) {
	for name, g := range map[string]pvcPromptGates{
		"flag not set":                  {canConfirm: true},
		"--non-interactive or no TTY":   {recreate: true},
		"--force is the consent":        {recreate: true, force: true, canConfirm: true},
		"--force with no prompt either": {recreate: true, force: true},
	} {
		find, looked := previewFinder(removePreview, nil)
		confirm, called := recreateConfirm(true)
		confirmed, accepted, err := checkPVCPrompts(g, find, confirm)
		require.NoError(t, err, name)
		assert.Empty(t, confirmed, "%s: the precheck step reads --force, not a prompt result", name)
		assert.Empty(t, accepted, name)
		assert.False(t, *looked, name)
		assert.False(t, *called, name)
	}
}

func TestCheckPVCPrompts_NothingToDeleteDoesNotPrompt(t *testing.T) {
	find, _ := previewFinder(pvcplan.Preview{}, nil)
	confirm, called := recreateConfirm(true)
	confirmed, _, err := checkPVCPrompts(recreateGates, find, confirm)
	require.NoError(t, err)
	assert.Empty(t, confirmed)
	assert.False(t, *called)
}

func TestCheckPVCPrompts_ConfirmedReturnsNamedPVCs(t *testing.T) {
	find, _ := previewFinder(removePreview, nil)
	var desc string
	var def bool
	confirm := func(_ string, description string, defaultValue bool) (bool, error) {
		desc, def = description, defaultValue
		return true, nil
	}
	confirmed, _, err := checkPVCPrompts(recreateGates, find, confirm)
	require.NoError(t, err)
	assert.Equal(t, []models.ConsensusPVCRef{savedRef}, confirmed, "the consent covers only the named PVCs")
	assert.Contains(t, desc, "orbit-consensus-0-saved (500Gi)", "the prompt names each PVC it deletes")
	assert.False(t, def, "the safe answer is the default")
}

// #1473: a lookup error or a plan that cannot run (capsule exists, expand blocked) stops before the prompt.
func TestCheckPVCPrompts_RecreateLookupErrorStopsWithoutPrompt(t *testing.T) {
	lookupErr := errx.Decorate(errorx.IllegalState.New("consensus node 0: --recreate-pvcs cannot delete PVCs while ConsensusCapsule exists"),
		reasons.PreconditionNotMet, "Uninstall the node first")
	find, _ := previewFinder(pvcplan.Preview{}, lookupErr)
	confirm, called := recreateConfirm(true)
	confirmed, _, err := checkPVCPrompts(recreateGates, find, confirm)
	require.ErrorIs(t, err, lookupErr)
	assert.Empty(t, confirmed)
	assert.False(t, *called)
}

func TestCheckPVCPrompts_DeclinedDeleteAborts(t *testing.T) {
	find, _ := previewFinder(removePreview, nil)
	confirm, called := recreateConfirm(false)
	confirmed, _, err := checkPVCPrompts(recreateGates, find, confirm)
	require.Error(t, err)
	assert.Empty(t, confirmed)
	assert.True(t, *called)
	assert.True(t, errorx.IsOfType(err, errorx.RejectedOperation))
	reason, _ := errx.ReasonOf(err)
	assert.Equal(t, reasons.PreconditionNotMet, reason)
	hints, _ := errx.Hints(err)
	assert.Contains(t, hints, "Run install again without --recreate-pvcs to keep the PVCs")
}

func TestCheckPVCPrompts_PromptErrorReturns(t *testing.T) {
	boom := errors.New("prompt failed")
	for name, tc := range map[string]struct {
		g pvcPromptGates
		p pvcplan.Preview
	}{
		"delete prompt":    {recreateGates, removePreview},
		"unmounted prompt": {unmountedGates, unmountedPreview},
	} {
		find, _ := previewFinder(tc.p, nil)
		_, _, err := checkPVCPrompts(tc.g, find, func(string, string, bool) (bool, error) { return true, boom })
		require.ErrorIs(t, err, boom, name)
	}
}

func TestCheckPVCPrompts_UnmountedLookupErrorSkipsPrompt(t *testing.T) {
	find, _ := previewFinder(pvcplan.Preview{}, errors.New("no cluster"))
	confirm, called := recreateConfirm(true)
	_, accepted, err := checkPVCPrompts(unmountedGates, find, confirm)
	require.NoError(t, err, "the precheck step reports lookup errors")
	assert.Empty(t, accepted)
	assert.False(t, *called)
}

func TestCheckPVCPrompts_NoUnmountedPVCsDoesNotPrompt(t *testing.T) {
	find, looked := previewFinder(pvcplan.Preview{}, nil)
	confirm, called := recreateConfirm(true)
	_, accepted, err := checkPVCPrompts(unmountedGates, find, confirm)
	require.NoError(t, err)
	assert.Empty(t, accepted)
	assert.True(t, *looked)
	assert.False(t, *called)
}

func TestCheckPVCPrompts_UnmountedConfirmedReturnsNamedPVCs(t *testing.T) {
	find, _ := previewFinder(unmountedPreview, nil)
	var desc string
	var def bool
	confirm := func(_ string, description string, defaultValue bool) (bool, error) {
		desc, def = description, defaultValue
		return true, nil
	}
	_, accepted, err := checkPVCPrompts(unmountedGates, find, confirm)
	require.NoError(t, err)
	assert.Equal(t, []models.ConsensusPVCRef{savedRef}, accepted)
	assert.Contains(t, desc, "PVC orbit-consensus-0-saved", "the prompt names the PVC")
	assert.False(t, def, "the safe answer is the default")
}

func TestCheckPVCPrompts_UnmountedDeclinedStopsWithKeepHint(t *testing.T) {
	find, _ := previewFinder(unmountedPreview, nil)
	confirm, _ := recreateConfirm(false)
	_, accepted, err := checkPVCPrompts(unmountedGates, find, confirm)
	require.Error(t, err)
	assert.Empty(t, accepted)
	assert.Contains(t, err.Error(), "aborted")
	hints, _ := errx.Hints(err)
	assert.Contains(t, hints, "To keep the data, back the volumes with their PVCs again: --volume name=saved,type=pvc,size=1Gi")
}

// One lookup feeds both prompts.
func TestCheckPVCPrompts_OneLookupForBothPrompts(t *testing.T) {
	calls := 0
	find := func() (pvcplan.Preview, error) {
		calls++
		return pvcplan.Preview{}, nil
	}
	confirm, _ := recreateConfirm(true)
	g := recreateGates
	g.shouldPrompt = true
	_, _, err := checkPVCPrompts(g, find, confirm)
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
}

// testRunner returns an installRunner with an interactive terminal and the given lookup and
// answer. The inputs that reach the workflow go into *got; *ran is false if it did not run.
func testRunner(p pvcplan.Preview, answer bool) (installRunner, *models.UserInputs[models.ConsensusNodeInputs], *bool) {
	got := &models.UserInputs[models.ConsensusNodeInputs]{}
	ran := false
	confirm, _ := recreateConfirm(answer)
	return installRunner{
		canConfirm:   func() bool { return true },
		shouldPrompt: func(force bool) bool { return !force },
		confirm:      confirm,
		preview:      func(models.ConsensusNodeInputs) (pvcplan.Preview, error) { return p, nil },
		run: func(in models.UserInputs[models.ConsensusNodeInputs]) error {
			ran = true
			*got = in
			return nil
		},
	}, got, &ran
}

// #1475: the prompt answers reach the inputs of the workflow, where the PVC steps read them.
func TestInstallRunner_PromptAnswersReachWorkflow(t *testing.T) {
	other := models.ConsensusPVCRef{Name: "other", UID: "uid-other"}
	r, got, ran := testRunner(pvcplan.Preview{
		Remove:    []models.ConsensusPVCRef{savedRef},
		Unmounted: []models.ConsensusPVCRef{other},
	}, true)

	require.NoError(t, r.install(false, models.ConsensusNodeInputs{NodeId: 3, Namespace: "ns", RecreatePVCs: true}))
	require.True(t, *ran)
	assert.Equal(t, []models.ConsensusPVCRef{savedRef}, got.Custom.ConfirmedPVCRemovals)
	assert.Equal(t, []models.ConsensusPVCRef{other}, got.Custom.AcceptedUnmountedPVCs)
	assert.Equal(t, int64(3), got.Custom.NodeId)
	assert.Equal(t, models.NodeTypeConsensus, got.Common.NodeType)
}

func TestInstallRunner_DeclinedPromptDoesNotRun(t *testing.T) {
	r, _, ran := testRunner(removePreview, false)

	require.Error(t, r.install(false, models.ConsensusNodeInputs{RecreatePVCs: true}))
	assert.False(t, *ran)
}

// #1475: --force and --non-interactive reach the inputs of the workflow.
func TestInstallRunner_ForceAndNonInteractiveReachWorkflow(t *testing.T) {
	orig := ui.NonInteractive
	t.Cleanup(func() { ui.NonInteractive = orig })

	for _, tc := range []struct{ force, nonInteractive bool }{{true, true}, {false, false}, {true, false}, {false, true}} {
		ui.NonInteractive = tc.nonInteractive
		r, got, _ := testRunner(pvcplan.Preview{}, true)
		require.NoError(t, r.install(tc.force, models.ConsensusNodeInputs{}))
		assert.Equal(t, tc.force, got.Common.Force, "force=%v nonInteractive=%v", tc.force, tc.nonInteractive)
		assert.Equal(t, tc.nonInteractive, got.Common.NonInteractive, "force=%v nonInteractive=%v", tc.force, tc.nonInteractive)
	}
}

func nextStepsOutput(heldStopped bool) string {
	var buf bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&buf)
	printConsensusInstallNextSteps(cmd, "hiero-network-1", 2, heldStopped, "")
	return buf.String()
}

func TestPrintConsensusInstallNextSteps_HeldStoppedPrintsStartCommand(t *testing.T) {
	out := nextStepsOutput(true)
	assert.Contains(t, out, "consensus node start --experimental --namespace hiero-network-1 --node-id 2")
	assert.Contains(t, out, "3. Watch the node come up")
}

func TestPrintConsensusInstallNextSteps_NotHeldHasNoStartStep(t *testing.T) {
	out := nextStepsOutput(false)
	assert.NotContains(t, out, "consensus node start")
	assert.Contains(t, out, "2. Watch the node come up")
}

func TestNodeHeldStopped(t *testing.T) {
	statusReport := func(held string) *automa.Report {
		return &automa.Report{Id: "install", StepReports: []*automa.Report{
			{Id: "setup", StepReports: []*automa.Report{
				{Id: steps.ReportCapsuleStatusStepId, Metadata: map[string]string{"heldStopped": held}},
			}},
		}}
	}

	assert.False(t, nodeHeldStopped("Manual", statusReport("false")), "a started Manual node is not held")
	assert.True(t, nodeHeldStopped("Auto", statusReport("true")), "a stopped Auto node is held")
	assert.True(t, nodeHeldStopped("Manual", nil), "no status read: Manual is held")
	assert.False(t, nodeHeldStopped("", &automa.Report{Id: "install"}), "no status read: empty flag is not held")
}
