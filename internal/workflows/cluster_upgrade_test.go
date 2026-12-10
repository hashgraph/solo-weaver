// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"context"
	"testing"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashgraph/solo-weaver/internal/doctor"
	"github.com/hashgraph/solo-weaver/internal/kube"
)

func TestKubernetesHopWorkflow_FailureCarriesTheRecoveryHints(t *testing.T) {
	orig := recoverKubernetesHop
	t.Cleanup(func() { recoverKubernetesHop = orig })
	ran := false
	recoverKubernetesHop = func(_ context.Context, _ kube.ClientProviderFromContext, report *automa.Report) []string {
		require.NotNil(t, report, "the handler gets the hop's report")
		ran = true
		return []string{"recovery hint"}
	}

	// No kube client in the context: the first step fails.
	wf, err := KubernetesHopWorkflow("1.35.10", "1.36.5", "1.36.7").Build()
	require.NoError(t, err)
	report := wf.Execute(context.Background())

	require.True(t, ran)
	failure := doctor.DeepestFailureError(report)
	require.Error(t, failure)
	hints, _ := errx.Hints(failure)
	assert.Equal(t, "recovery hint", hints[len(hints)-1])
	assert.Greater(t, len(hints), 1, "the step's own hints are kept")
}

func TestKubernetesHopWorkflow_StopRunsTheFailureHandler(t *testing.T) {
	orig := recoverKubernetesHop
	t.Cleanup(func() { recoverKubernetesHop = orig })
	var handlerCtx context.Context
	recoverKubernetesHop = func(ctx context.Context, _ kube.ClientProviderFromContext, _ *automa.Report) []string {
		handlerCtx = ctx
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	wf, err := KubernetesHopWorkflow("1.35.10", "1.36.5", "1.36.7").Build()
	require.NoError(t, err)
	report := wf.Execute(ctx)

	require.Equal(t, automa.StatusFailed, report.Status)
	require.NotNil(t, handlerCtx, "the handler runs on a stopped hop")
	failure := doctor.DeepestFailureError(report)
	require.Error(t, failure)
	assert.Contains(t, failure.Error(), "the run was stopped")
}
