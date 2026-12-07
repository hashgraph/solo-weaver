// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"github.com/automa-saga/logx"
	"github.com/hashgraph/solo-weaver/cmd/cli/commands/common"
	"github.com/hashgraph/solo-weaver/internal/workflows"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/spf13/cobra"
)

var uninstallCmd = &cobra.Command{
	Use:   "uninstall",
	Short: "Uninstall Grafana Alloy observability stack",
	Long:  "Uninstall the Grafana Alloy observability stack including Node Exporter and Prometheus CRDs",
	RunE: func(cmd *cobra.Command, args []string) error {
		logx.As().Debug().
			Strs("args", args).
			Msg("Uninstalling Alloy observability stack")

		execMode, err := common.GetExecutionMode(flagContinueOnError, flagStopOnError, flagRollbackOnError)
		if err != nil {
			return err
		}
		opts := workflows.DefaultWorkflowExecutionOptions()
		opts.ExecutionMode = execMode

		wb := workflows.WithWorkflowExecutionMode(workflows.NewAlloyUninstallWorkflow(), opts)

		intent := models.Intent{Action: models.ActionUninstall, Target: models.TargetAlloy}
		if err := common.RunWorkflowRecordingCluster(cmd.Context(), wb, intent, nil); err != nil {
			return err
		}

		logx.As().Info().Msg("Successfully uninstalled Alloy observability stack")
		return nil
	},
}
