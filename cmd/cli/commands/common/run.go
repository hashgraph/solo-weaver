// SPDX-License-Identifier: Apache-2.0

package common

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/logx"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/joomcode/errorx"
	"github.com/spf13/cobra"

	"github.com/automa-saga/version"
	"github.com/hashgraph/solo-weaver/internal/doctor"
	"github.com/hashgraph/solo-weaver/internal/migration"
	"github.com/hashgraph/solo-weaver/internal/state"
	"github.com/hashgraph/solo-weaver/internal/ui"
	"github.com/hashgraph/solo-weaver/internal/workflows"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/internal/workflows/steps"
	pkgconfig "github.com/hashgraph/solo-weaver/pkg/config"
	"github.com/hashgraph/solo-weaver/pkg/models"
)

const KeyRequireGlobalChecks = "requireGlobalChecks"

// OutputFormat holds the value of the root persistent --output/-o flag. Like
// ui.NonInteractive and ui.VerboseLevel, it is bound directly by the root
// command's SetVarP so the value is visible to this package without threading a
// *cobra.Command through every workflow-run call site. It selects the stdout
// log format: "text" (default) keeps the human-readable console / TUI, while
// "json" emits the summary object on stdout and NDJSON log lines on stderr.
var OutputFormat string

// resolveOutputFormat normalizes the raw --output value to "text" or "json".
// Only an explicit "json" selects machine output; every other value (including
// empty or malformed) falls back to "text" so an unrecognized format never
// silently produces unexpected machine output.
func resolveOutputFormat(raw string) string {
	if strings.ToLower(strings.TrimSpace(raw)) == "json" {
		return "json"
	}
	return "text"
}

// OutputIsJSON reports whether the operator requested machine-readable JSON
// output on stdout via --output json.
func OutputIsJSON() bool {
	return resolveOutputFormat(OutputFormat) == "json"
}

// ensureLogConfig returns the log configuration with file logging enabled
// and a directory default. The CLI's log filename is hardcoded — not
// config-overridable — so it stays distinct from the daemon's log file
// ("solo-provisioner-daemon.log") and the summary table's logPath always
// reflects where the CLI actually writes. See the matching hardcode in
// cmd/cli/commands/root.go's initConfig.
func ensureLogConfig() logx.LoggingConfig {
	cfg := pkgconfig.Get().Log
	cfg.FileLogging = true
	if cfg.Directory == "" {
		cfg.Directory = models.Paths().LogsDir
	}
	cfg.Filename = "solo-provisioner.log"
	return cfg
}

// RunWorkflow executes a workflow function and renders progress via Bubble Tea
// with spinners and status icons, or raw zerolog output when --non-interactive is set.
// It returns the first error encountered (workflow execution error or step failure)
// so cobra RunE handlers can propagate it to the top-level error handler in main.go.
func RunWorkflow(ctx context.Context, fn func() (*automa.Report, error)) error {
	if ui.IsUnformatted() {
		report, err := fn()
		if err != nil {
			return err
		}
		return finalizeWorkflowReport(report)
	}

	// Capture os.Stdout BEFORE creating the program so third-party libs
	// (Helm OCI pull, syspkg) write to the captured pipe, not the terminal.
	origStdout, restoreStdout := ui.CaptureOutput()

	restore := sync.OnceFunc(restoreStdout)

	m := ui.NewModel()
	opts := []tea.ProgramOption{tea.WithOutput(origStdout)}
	it := InterrupterFrom(ctx)
	if it != nil {
		// Ctrl-C is a key press while the TUI owns the terminal.
		m = m.WithInterrupt(func() { it.Request(false) })
		opts = append(opts, tea.WithoutSignalHandler())
	}
	program := tea.NewProgram(m, opts...)
	if it != nil {
		defer it.takeOver(
			func(level InterruptLevel, msg string) { program.Send(ui.InterruptMsg{Level: int(level), Text: msg}) },
			func() {
				program.Kill()
				waitAtMost(program.Wait, tuiShutdownWait)
				restore()
			})()
	}

	// Replace the default notify handler to feed messages into the TUI.
	prevHandler := *notify.As()
	notify.SetDefault(ui.NewTUIHandler(program))
	defer notify.SetDefault(&prevHandler)

	// Re-apply console suppression with the program reference so that a
	// zerolog hook forwards log messages to the TUI as transient detail
	// text beneath the currently running step.
	ui.SuppressConsoleLogging(ensureLogConfig(), program)

	// Suppress Go standard log output while the TUI owns stdout.
	origLogOutput := log.Writer()
	log.SetOutput(io.Discard)

	// Execute the workflow in a background goroutine; the TUI event loop
	// owns the main goroutine until the workflow finishes.
	type fnResult struct {
		report *automa.Report
		err    error
	}
	resultCh := make(chan fnResult, 1)
	go func() {
		report, err := fn()
		resultCh <- fnResult{report: report, err: err}
		program.Send(ui.WorkflowDoneMsg{Report: report, Err: err})
	}()

	finalModel, tuiErr := program.Run()

	// Restore stdout, log, and detach the TUI log hook before printing the summary.
	restore()
	log.SetOutput(origLogOutput)
	ui.SuppressConsoleLogging(ensureLogConfig())

	// Always drain resultCh. In the normal path the goroutine sends its result
	// before WorkflowDoneMsg (which causes tea.Quit), so this is a non-blocking
	// read. When the TUI exits early (e.g. SSH/headless: BubbleTea quits without
	// a terminal error before WorkflowDoneMsg arrives), we block here until fn()
	// finishes — preventing a goroutine leak and ensuring we have the real result.
	wfResult := <-resultCh

	if tuiErr != nil {
		fmt.Printf("TUI error: %v\n", tuiErr)
		if wfResult.err != nil {
			return wfResult.err
		}
		return finalizeWorkflowReport(wfResult.report)
	}

	result, ok := finalModel.(ui.Model)
	if !ok {
		return errorx.AssertionFailed.New("unexpected TUI model type")
	}

	// Use the TUI model's report/err (set by WorkflowDoneMsg). Fall back to the
	// goroutine's direct result when the TUI quit before WorkflowDoneMsg was
	// processed — e.g. in SSH/headless mode where BubbleTea exits cleanly but
	// model.Report() returns nil, causing finalizeWorkflowReport(nil) → exit 0.
	report := result.Report()
	fnErr := result.Err()
	if report == nil && fnErr == nil {
		report = wfResult.report
		fnErr = wfResult.err
	}

	if fnErr != nil {
		return fnErr
	}
	return finalizeWorkflowReport(report)
}

// tuiShutdownWait bounds how long an exit on Ctrl-C waits for the TUI to give
// the terminal back.
const tuiShutdownWait = 2 * time.Second

// waitAtMost runs wait and returns when it does, or after d.
func waitAtMost(wait func(), d time.Duration) {
	done := make(chan struct{})
	go func() {
		wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(d):
	}
}

// RunWorkflowBuilder is a convenience wrapper that builds an automa workflow
// and runs it via RunWorkflow.
func RunWorkflowBuilder(ctx context.Context, b automa.Builder) error {
	return RunWorkflow(ctx, func() (*automa.Report, error) {
		step, err := b.Build()
		if err != nil {
			return nil, err
		}
		return step.Execute(ctx), nil
	})
}

// takeStateWarnings returns the state package's warnings for this run. A var so
// tests can stub it.
var takeStateWarnings = state.TakeWarnings

// finalizeWorkflowReport saves the YAML report, renders the run summary, and
// returns the deepest failure error in the report tree — a sub-workflow's error
// gets rewrapped by automa, dropping errorx properties like ErrPropertyResolution
// that the leaf still has.
func finalizeWorkflowReport(report *automa.Report) error {
	if report == nil {
		return nil
	}

	// Before the report is saved, so the file, the summary table and the JSON
	// summary all carry them.
	steps.AddReportWarnings(report, takeStateWarnings())

	logCfg := ensureLogConfig()
	now := time.Now()
	if logCfg.UTC {
		now = now.UTC()
	}
	timestamp := now.Format("20060102_150405")
	reportPath := path.Join(logCfg.Directory, fmt.Sprintf("setup_report_%s.yaml", timestamp))
	reportErr := steps.PrintWorkflowReport(report, reportPath)

	totalDuration := report.EndTime.Sub(report.StartTime)
	logPath := path.Join(logCfg.Directory, logCfg.Filename)
	daemonLogPath := ""
	if p := path.Join(logCfg.Directory, "solo-provisioner-daemon.log"); fileExists(p) {
		daemonLogPath = p
	}

	// Human mode only: JSON mode emits its summary object last (below) instead,
	// since the table would otherwise corrupt stdout's JSON.
	if !OutputIsJSON() {
		fmt.Print(ui.RenderSummaryTable(report, totalDuration, reportPath, logPath, daemonLogPath))
	}

	// report_path is the machine-readable handoff for automation, so do not
	// claim a successful save when the write failed.
	if reportErr != nil {
		logx.As().Error().
			Err(reportErr).
			Str("report_path", reportPath).
			Msg("Failed to save workflow report")
	} else {
		logx.As().Info().
			Str("report_path", reportPath).
			Str("log_path", logPath).
			Msg("Workflow report is saved")
	}

	// Emit the machine-readable summary, tagged "type":"summary".
	if OutputIsJSON() {
		printJSONSummary(report, totalDuration, reportPath)
	}

	if err := doctor.DeepestFailureError(report); err != nil {
		return err
	}
	return report.Error
}

// printJSONSummary writes one compact JSON object summarising the workflow run
// to stdout. It bypasses logx, whose --output json events go to stderr.
func printJSONSummary(report *automa.Report, duration time.Duration, reportPath string) {
	// Hoisted so automation reads warnings without walking the report tree.
	// Always an array, never null, so consumers can range over it unconditionally.
	warnings := ui.CollectWarnings(report)
	if warnings == nil {
		warnings = []string{}
	}

	summary := struct {
		Type       string         `json:"type"`
		Status     string         `json:"status"`
		DurationMS int64          `json:"duration_ms"`
		ReportPath string         `json:"report_path"`
		Warnings   []string       `json:"warnings"`
		Report     *automa.Report `json:"report"`
	}{
		Type:       "summary",
		Status:     report.Status.String(),
		DurationMS: duration.Milliseconds(),
		ReportPath: reportPath,
		Warnings:   warnings,
		Report:     report,
	}

	b, err := json.Marshal(summary)
	if err != nil {
		logx.As().Error().Err(err).Msg("Failed to marshal JSON summary")
		return
	}
	fmt.Println(string(b))
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// RunPersistentPreRun is the body of the root PersistentPreRunE hook.
// It runs before every command and is responsible for:
//  1. Verifying the weaver installation (skipped for commands that opt out via SkipGlobalChecks).
//  2. Running any pending startup migrations.
func RunPersistentPreRun(cmd *cobra.Command, args []string) error {
	if cmd == nil {
		return nil
	}

	// `--version` on the root command must work on an uninstalled host: the
	// root's RunE prints the version and returns, so running the installation
	// check first would defeat the flag's purpose. Limit the bypass to the
	// root (Parent == nil) so an inherited --version on a subcommand — which
	// has no print path — still goes through the normal checks. Query
	// PersistentFlags directly: it's where the flag is declared, and unlike
	// Flags() it doesn't depend on cobra's pre-Execute merge step (which
	// matters in unit tests that invoke this PreRun without Execute).
	if cmd.Parent() == nil {
		if v, _ := cmd.PersistentFlags().GetBool(FlagVersion().Name); v {
			return nil
		}
	}

	if !RequireGlobalChecks(cmd) {
		return nil
	}

	wb, err := workflows.CheckWeaverInstallationWorkflow().Build()
	if err != nil {
		doctor.CheckErr(cmd.Context(), err)
	}

	// Execute quietly — the default logx-based notify handler logs to the file
	// only. Errors are surfaced via CheckReportErr below.
	report := wb.Execute(cmd.Context())
	if report != nil && report.Error != nil {
		doctor.CheckReportErr(cmd.Context(), report)
	}

	// Run any pending startup migrations before any command executes.
	if err := RunStartupMigrations(cmd.Context(), cmd.CommandPath()); err != nil {
		return err
	}

	return nil
}

// persistProvisionerVersion records the running binary's version to the on-disk
// state file. A var so tests can stub it to exercise the best-effort swallow in
// RunStartupMigrations without a writable state dir.
var persistProvisionerVersion = state.PersistProvisionerVersion

// startupMigrationsLockWait bounds how long an invocation waits for another
// one's startup migrations to finish; some (e.g. a Cilium agent restart) are slow.
const startupMigrationsLockWait = 5 * time.Minute

// RunStartupMigrations runs a single ordered pass over all startup-scoped migrations.
// commandPath names the invoking command in the pass's log lines.
// It is a no-op when no migrations apply and the recorded version is current. A
// migration that defers does not fail the pass; it is retried on a later
// invocation, so the recorded version stays where it was until then.
func RunStartupMigrations(ctx context.Context, commandPath string) error {
	onDiskCLIVersion, mctx, migrations, err := pendingStartupMigrations()
	if err != nil {
		return err
	}

	// Lock only when something applies, so read-only invocations by users
	// without write access to the state dir are unaffected. Re-check under the
	// lock: a concurrent invocation may have run these migrations meanwhile.
	if len(migrations) > 0 {
		release, err := state.AcquireStartupMigrationsLock(models.Paths().StateDir, startupMigrationsLockWait)
		if err != nil {
			return err
		}
		defer release()

		if onDiskCLIVersion, mctx, migrations, err = pendingStartupMigrations(); err != nil {
			return err
		}
	}
	currentCLIVersion := version.Get().Version

	// Record the running version so boundary migrations aren't re-run next time and
	// pre-state-tracking clusters get a provisioner.yaml. Persist regardless of whether a
	// migration applied — coupling it to that would stop backfilling once nothing
	// crosses the baseline — but not while one is deferred (RecordStartupPass).
	// Gate on a version change and a provisioned host so a fresh machine keeps no
	// state file. Best-effort.
	var stamp func() (bool, error)
	if onDiskCLIVersion != currentCLIVersion && workflows.KubernetesInstalled() {
		stamp = func() (bool, error) { return persistProvisionerVersion() }
	}
	if len(migrations) == 0 && stamp == nil {
		logx.As().Debug().Msg("No startup migrations needed")
		return nil
	}

	var wf automa.Step
	if len(migrations) > 0 {
		if wf, err = migration.MigrationsToWorkflow(migrations, mctx).Build(); err != nil {
			return err
		}
	}

	pass := &state.StartupPass{FromVersion: onDiskCLIVersion, ToVersion: currentCLIVersion, Pending: migrations}
	return state.RecordStartupPass(ctx, models.Paths().StateDir, pass, stamp, func() (state.StartupPassRun, error) {
		if wf == nil {
			logx.As().Debug().Msg("No startup migrations needed")
			return state.StartupPassRun{}, nil
		}
		// systemd sets INVOCATION_ID for a service, such as the DNS-refresh timer's.
		logx.As().Info().Str("command", commandPath).Bool("systemd", os.Getenv("INVOCATION_ID") != "").
			Msg("Running startup migrations...")
		start := time.Now()
		report := wf.Execute(ctx)
		elapsed := time.Since(start).Round(time.Millisecond).String()
		run := state.StartupPassRun{Outcome: steps.OutcomeOf(report)}
		run.Migrations, run.RolledBack, run.Failed = migration.RanIDs(report)
		run.Deferred = mctx.Deferred()
		if report.Error != nil {
			logx.As().Error().Str("command", commandPath).Str("elapsed", elapsed).Str("failed", run.Failed).
				Msg("Startup migrations failed")
			// The workflow error only names the failed step; the migration's own
			// error carries the reason and hints the operator needs.
			if err := doctor.DeepestFailureError(report); err != nil {
				return run, err
			}
			return run, report.Error
		}
		if len(run.Deferred) > 0 {
			logx.As().Warn().Int("deferred", len(run.Deferred)).
				Str("command", commandPath).Str("elapsed", elapsed).
				Msg("Startup migrations completed; some were deferred to a later command")
			return run, nil
		}
		logx.As().Info().Str("command", commandPath).Str("elapsed", elapsed).
			Msg("Startup migrations completed successfully")
		return run, nil
	})
}

// pendingStartupMigrations reads the provisioner version last written to disk
// (the "installed" CLI version before the current binary first ran) and
// returns the startup migrations that apply to it.
func pendingStartupMigrations() (string, *migration.Context, []migration.Migration, error) {
	onDiskCLIVersion, err := state.ReadProvisionerVersionFromDisk()
	if err != nil {
		return "", nil, nil, err
	}

	// An absent provisioner.yaml (pre-state-tracking cluster) reads back as "". Treat it as the
	// 0.0.0 baseline so pending migrations still run instead of being skipped as a fresh
	// install
	mctx := &migration.Context{
		Component: migration.ScopeStartup,
		Data:      &automa.SyncStateBag{},
	}
	mctx.Data.Set(migration.CtxKeyInstalledCLIVersion, migration.ResolveInstalledCLIVersion(onDiskCLIVersion))
	mctx.Data.Set(migration.CtxKeyCurrentCLIVersion, version.Get().Version)

	migrations, err := migration.GetApplicableMigrations(migration.ScopeStartup, mctx)
	if err != nil {
		return "", nil, nil, err
	}
	return onDiskCLIVersion, mctx, migrations, nil
}

// DefaultRunE is a default RunE function that shows help message and provides a placeholder to add common behaviour.
// We always add a run function to commands to ensure cobra marks it as Runnable and allows our commands to invoke
// PersistentPreRunE functions of the root command.
func DefaultRunE(cmd *cobra.Command, args []string) error {
	return cmd.Help()
}

// SkipGlobalChecks marks a command to skip global pre-run checks.
// This is useful for commands like 'install' that need to run before any checks can be performed.
// It sets the annotation "requireGlobalChecks" to "false".
func SkipGlobalChecks(cmd *cobra.Command) {
	if cmd.Annotations == nil {
		cmd.Annotations = make(map[string]string)
	}
	cmd.Annotations[KeyRequireGlobalChecks] = "false"
}

// RequireGlobalChecks checks if a command requires global pre-run checks.
// By default, commands require global checks unless explicitly marked to skip them.
func RequireGlobalChecks(cmd *cobra.Command) bool {
	if cmd.Annotations == nil {
		return true
	}

	val, ok := cmd.Annotations[KeyRequireGlobalChecks]
	if !ok {
		return true
	}

	return val != "false"
}
