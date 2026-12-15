// SPDX-License-Identifier: Apache-2.0

package service

import (
	"encoding/json"
	"fmt"

	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	"github.com/hashgraph/solo-weaver/cmd/cli/commands/common"
	"github.com/hashgraph/solo-weaver/internal/daemon"
	"github.com/hashgraph/solo-weaver/internal/workflows"
	"github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
	"github.com/spf13/cobra"
)

var checkCmd = &cobra.Command{
	Use:     "check",
	Aliases: []string{"status"},
	Short:   "Check the health of the solo-provisioner-daemon service",
	Long: "Verify the daemon installation: unit file present, service enabled and running, " +
		"binary exists, sudoers entry in place, Unix socket responding to /health, and all " +
		"component prerequisites satisfied. Exits non-zero if the daemon is running but " +
		"component prerequisites (e.g. upgrade directory ownership) are not yet met, or if it " +
		"is not running every component daemon.yaml enables (it skips one it cannot build).",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := common.RunWorkflowBuilder(cmd.Context(), workflows.NewDaemonServiceCheckWorkflow()); err != nil {
			return err
		}

		paths := models.Paths()

		// Print the full /status response so the operator can see component state.
		status := steps.FetchDaemonStatus(paths.DaemonSockPath)
		if status != nil {
			if out, err := json.MarshalIndent(status, "", "  "); err == nil {
				fmt.Fprintln(cmd.OutOrStdout(), string(out))
			}
		}

		// Exit non-zero if any component probe or monitor is unhealthy, or the
		// daemon is not running a component daemon.yaml enables. The warning is
		// logged either way, so a missing component does not hide it.
		warning := steps.CheckDaemonComponentPrerequisites(paths.DaemonSockPath)
		if warning != "" {
			logx.As().Warn().Msg(warning)
		}
		if err := expectedComponentsError(paths, status); err != nil {
			return err
		}
		if warning != "" {
			return errorx.IllegalState.New(
				"daemon is running but component health issues detected — " +
					"fix the issues listed above and re-run: sudo solo-provisioner daemon service check")
		}

		logx.As().Info().Msg("solo-provisioner-daemon service is healthy")
		return nil
	},
}

// expectedComponentsError fails unless status lists every component the
// daemon.yaml at paths enables. The daemon skips a component it cannot build
// and keeps running, so a healthy daemon can still be missing one.
func expectedComponentsError(paths models.WeaverPaths, status *daemon.StatusResponse) error {
	cfgPath := paths.DaemonConfigPath
	cfg, err := daemon.LoadDaemonConfig(cfgPath)
	if daemon.IsConfigNotFound(err) {
		return errx.Decorate(err, reasons.FileMissing,
			"Check the daemon config: sudo ls -l "+cfgPath,
			"The daemon reads it only when it starts, and cannot start without it; once it is back, restart the "+
				"daemon: sudo systemctl restart "+daemonServiceName,
			"Or recreate it: sudo solo-provisioner daemon service stop && sudo solo-provisioner daemon service install "+
				"(it asks for the components, or pass --components)")
	}
	if err != nil {
		return errx.Decorate(err, reasons.PreconditionNotMet,
			"Fix what the error names in "+cfgPath+", then restart the daemon: sudo systemctl restart "+daemonServiceName)
	}
	if status == nil {
		return steps.DaemonStatusUnreadableError(nil)
	}
	return steps.MissingDaemonComponentsError(status, cfg.ExpectedComponents(), nil)
}
