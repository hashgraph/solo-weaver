// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"testing"

	"github.com/automa-saga/errx"
	"github.com/hashgraph/solo-weaver/internal/doctor"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/require"
)

func TestRollbackError_KeepsTheStopErrorsReasonAndHints(t *testing.T) {
	stopErr := errx.Decorate(errorx.ExternalError.New("timed out waiting for systemd to stop sw-test.service"),
		reasons.ServiceOperationFailed,
		"Check for a job still queued: sudo systemctl list-jobs")
	disableErr := errorx.ExternalError.New("failed to disable service sw-test.service")

	err := rollbackError("sw-test.service", stopErr, disableErr)

	reason, ok := errx.ReasonOf(err)
	require.True(t, ok, "%v", err)
	require.Equal(t, reasons.ServiceOperationFailed, reason)
	hints, _ := errx.Hints(err)
	require.Equal(t, []string{"Check for a job still queued: sudo systemctl list-jobs"}, hints)
	msg := doctor.OperatorMessage(err)
	require.Contains(t, msg, "timed out waiting for systemd to stop sw-test.service")
	require.Contains(t, msg, "failed to disable service sw-test.service")
	require.NotContains(t, msg, "{reason:")
}

func TestRollbackError_WithoutAStopErrorIsTheDisableError(t *testing.T) {
	disableErr := errorx.ExternalError.New("failed to disable service sw-test.service")

	require.Same(t, disableErr, rollbackError("sw-test.service", nil, disableErr))
}
