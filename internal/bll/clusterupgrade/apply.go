// SPDX-License-Identifier: Apache-2.0

package clusterupgrade

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	"github.com/joomcode/errorx"

	"github.com/hashgraph/solo-weaver/internal/doctor"
	"github.com/hashgraph/solo-weaver/internal/kube"
	"github.com/hashgraph/solo-weaver/internal/rsl"
	"github.com/hashgraph/solo-weaver/internal/state"
	"github.com/hashgraph/solo-weaver/internal/workflows/notify"
	"github.com/hashgraph/solo-weaver/internal/workflows/steps"
	"github.com/hashgraph/solo-weaver/pkg/fsx"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
)

// Check is one pre-hop check: what was checked, whether it passed and why not.
type Check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// Checks are the pre-hop checks of one hop, in order.
type Checks []Check

func (cs *Checks) add(name string, ok bool, detail string) {
	if ok {
		detail = ""
	}
	*cs = append(*cs, Check{Name: name, OK: ok, Detail: detail})
}

// Failed returns the checks that did not pass.
func (cs Checks) Failed() Checks {
	var out Checks
	for _, c := range cs {
		if !c.OK {
			out = append(out, c)
		}
	}
	return out
}

// Err returns an error naming every failed check, or nil when all passed.
func (cs Checks) Err() error {
	failed := cs.Failed()
	if len(failed) == 0 {
		return nil
	}
	parts := make([]string, len(failed))
	for i, c := range failed {
		parts[i] = c.Name + ": " + c.Detail
	}
	return errx.Decorate(
		errorx.RejectedOperation.New("the hop cannot run: %s", strings.Join(parts, "; ")),
		reasons.PreconditionNotMet,
		"Run 'solo-provisioner kube cluster upgrade --plan --experimental' to see the next hop for this cluster.")
}

// WorkflowRunner runs a hop's workflow through run, which builds and executes
// it and returns its report, and returns the hop's failure. The command passes
// common.RunWorkflow, which also renders and saves the report.
type WorkflowRunner func(ctx context.Context, run func() (*automa.Report, error)) error

// Keys of a hop's action history inputs.
const (
	inputComponent  = "component"
	inputStep       = "step"
	inputFrom       = "from"
	inputTo         = "to"
	inputCiliumCLI  = "cilium-cli"
	inputCrio       = "cri-o"
	inputCharts     = "charts"
	inputKubernetes = "kubernetes"
)

// NodesReadyStepID is the id of the step that checks the node after a hop.
const NodesReadyStepID = "check-nodes-ready"

// How long a hop waits for the cluster to be fully readable before it records
// it, and how often it looks. Variables so tests can shorten them.
var (
	readableTimeout  = 2 * time.Minute
	readableInterval = 5 * time.Second
)

// Seam so tests need no cluster for the node check.
var nodesReadyStep = func() automa.Builder {
	return steps.CheckClusterNodesReady(NodesReadyStepID, kube.ClientFromContext)
}

// heldFor checks that locks cover ids in src's state directory. A hop reads and
// writes its records only under locks its caller holds for the whole run.
func heldFor(src LiveSources, locks *state.HeldLocks, ids ...state.ComponentID) error {
	if src.State == nil {
		return errx.Decorate(errorx.IllegalArgument.New("every live source must be set"), reasons.Internal)
	}
	return locks.Covers(filepath.Dir(src.State.State().StateFile), ids...)
}

// readHopLive is readLive for a hop. A cluster the probe cannot reach is an
// error with what to do about it, and every error is decorated for the
// operator.
func readHopLive(ctx context.Context, src LiveSources) (rsl.ClusterShape, Matrix, error) {
	shape, m, reach, err := readLive(ctx, src)
	switch {
	case errorx.IsOfType(err, errorx.IllegalArgument), errorx.IsOfType(err, errorx.IllegalFormat):
		return rsl.ClusterShape{}, Matrix{}, errx.Decorate(err, reasons.Internal)
	case err != nil:
		return rsl.ClusterShape{}, Matrix{}, errx.Decorate(err, reasons.StateOperationFailed,
			"Run the command with sudo, check that 'kubectl get nodes' works on this host, and see the log for the cause.")
	case !reach.Observed():
		cause, remedy := unreachableOnNode(ctx, src, reach)
		logx.As().Warn().Msg("Cannot reach the cluster; the hop will not run: " + cause)
		return rsl.ClusterShape{}, Matrix{}, errx.Decorate(
			errorx.RejectedOperation.New("the hop cannot run: %s", cause),
			reasons.PreconditionNotMet, sentence(remedy))
	}
	return shape, m, nil
}

// clusterReadable is the finish gate's read: nil once the probe reaches the
// cluster and the checker reads all of it.
func clusterReadable(src LiveSources) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		if r := src.Probe(); !r.Observed() {
			cause, _ := unreachable(r)
			return errorx.IllegalState.New("%s", cause)
		}
		cs, err := src.Cluster.RefreshState(ctx)
		if err != nil {
			return err
		}
		if cs.Unobserved {
			return errorx.IllegalState.New("not every node and release of the cluster could be read")
		}
		return nil
	}
}

// recordFunc writes a hop's records. It returns the files whose content
// changed and whether the cluster it was to record could not be read, which
// keeps the record as it was.
type recordFunc func(ctx context.Context) (files []state.ChangedFile, unread bool, err error)

// step adapts w to steps.RecordState and notes in unread what it saw.
func (w recordFunc) step(unread *bool) func(ctx context.Context) ([]state.ChangedFile, error) {
	return func(ctx context.Context) ([]state.ChangedFile, error) {
		files, u, err := w(ctx)
		*unread = u
		return files, err
	}
}

// hopRecord is the RecordState write of a hop: the cluster as the checker reads
// it when ids include the cluster, then patch, persisted for ids only.
func hopRecord(src LiveSources, ids []state.ComponentID, patch func(*state.State)) recordFunc {
	return func(ctx context.Context) ([]state.ChangedFile, bool, error) {
		st := src.State.State()
		unread := false
		if slices.Contains(ids, state.ComponentCluster) {
			cs, err := src.Cluster.RefreshState(ctx)
			if err != nil {
				return nil, false, errx.Decorate(errorx.InternalError.Wrap(err, "unexpected error from the cluster checker"),
					reasons.Internal)
			}
			st.ClusterState, unread = cs, cs.Unobserved
		}
		if patch != nil {
			patch(&st)
		}
		files, err := src.State.Set(st).Persist(ids...)
		return files, unread, err
	}
}

// runHop runs wb as hop through run: the hop's steps, a check that the node
// is ready, a wait until the cluster is fully readable, then RecordState with
// write. The run is one progress phase named by hopTitle, so the hop stays on
// screen after it ends. When the hop fails, afterFailure, if set, records what
// the hop may have changed before it failed, even after the run's ctx was
// cancelled. One upgrade entry with inputs and the files written is appended
// once the workflow has run.
func runHop(ctx context.Context, src LiveSources, run WorkflowRunner, hop Hop, inputs map[string]string,
	wb *automa.WorkflowBuilder, write, afterFailure recordFunc) error {
	intent := models.Intent{Action: models.ActionUpgrade, Target: models.TargetCluster}
	return run(ctx, func() (*automa.Report, error) {
		var unread bool
		wf, err := wb.Steps(
			nodesReadyStep(),
			steps.WaitClusterReadable(clusterReadable(src), readableTimeout, readableInterval),
			steps.RecordState(write.step(&unread)),
		).Build()
		if err != nil {
			return nil, errx.Decorate(errorx.InternalError.Wrap(err, "failed to build the hop workflow"), reasons.Internal)
		}
		// Notified here, not through the builder's callbacks: WithOnFailure
		// replaces the hop's own failure handler.
		title := hopTitle(hop)
		notify.As().PhaseStart(ctx, wf, "%s", title)
		report := wf.Execute(ctx)
		stopped := errorx.IsOfType(doctor.DeepestFailureError(report), steps.ErrStoppedBeforeChange)
		switch {
		case stopped:
			// A stop on request before the hop changed anything is not a
			// failure. The phase ends as skipped, which the TUI shows as
			// neutral; the report itself stays failed.
			stopped := *report
			stopped.Status = automa.StatusSkipped
			notify.As().PhaseCompletion(ctx, wf, &stopped, "%s", title)
		case report.Status == automa.StatusFailed:
			notify.As().PhaseFailure(ctx, wf, report, "%s", title)
		default:
			notify.As().PhaseCompletion(ctx, wf, report, "%s", title)
		}
		entry := steps.WorkflowEntry(ctx, intent, inputs, report)
		if afterFailure != nil && !(stopped && stopSkipsAfterFailure(hop)) && steps.OutcomeOf(report) == state.OutcomeFailed {
			unread = recordAfterFailure(context.WithoutCancel(ctx), afterFailure, &entry, report, inputs[inputComponent])
		}
		if unread {
			warnUnreadAfter(report, "hop")
		}
		steps.RecordEntry(src.State, entry, report)
		return report, nil
	})
}

// stopSkipsAfterFailure reports whether hop skips its after-failure write when
// it stopped on request before it changed anything. A charts or structural hop
// then has nothing to record. The Kubernetes and Cilium writes also record host
// binaries an earlier run may have left unrecorded, so they still run.
func stopSkipsAfterFailure(hop Hop) bool {
	return hop.Kind == KindCharts || hop.Kind == KindStructural
}

// hopTitle names hop in the progress output. Kubernetes, Cilium and
// structural hops use the run summary's text. A charts hop does not: the TUI
// cuts a line at the terminal width and the bar and duration follow the title,
// so one chart is named without the list and several by their count.
func hopTitle(hop Hop) string {
	var name string
	switch {
	case hop.Kind == KindCharts && len(hop.Charts) == 1:
		c := hop.Charts[0]
		name = "chart " + c.Chart + " " + c.From + " -> " + c.To
	case hop.Kind == KindCharts:
		name = fmt.Sprintf("%d charts", len(hop.Charts))
	default:
		name = hop.Describe()
	}
	return "Upgrade " + name + " (" + string(hop.Step) + ")"
}

// recordAfterFailure runs write after a failed hop of component, names the files
// it wrote in entry, logs that it ran, and returns whether the cluster could not
// be read. As in RecordState, a file written but not synced is a warning, and a
// write that fails is a warning that marks entry NotPersisted: the hop's own
// failure stays the error.
func recordAfterFailure(ctx context.Context, write recordFunc, entry *state.ActionHistory, report *automa.Report,
	component string) bool {
	files, unread, err := write(ctx)
	entry.Components = append(entry.Components, files...)
	switch {
	case err == nil && len(files) == 0:
		logx.As().Debug().Str("component", component).Msg("Nothing to record after the failed hop")
	case err == nil:
		logx.As().Info().Str("component", component).Any("files", files).Msg("Recorded what the failed hop changed")
	case errorx.IsOfType(err, fsx.FileSyncError):
		logx.As().Warn().Err(err).Str("component", component).
			Msg("Recorded what the failed hop changed, but could not sync it to disk")
		steps.AddReportWarnings(report, []string{"What the failed hop changed was recorded but not synced to disk: " +
			doctor.OperatorMessage(err) + "."})
	default:
		logx.As().Warn().Err(err).Str("component", component).Msg("Failed to record what the failed hop changed")
		entry.NotPersisted = true
		steps.AddReportWarnings(report, []string{"What the failed hop changed was not recorded: " +
			doctor.OperatorMessage(err) + ". The next run of this command records it."})
	}
	return unread
}

// warnUnreadAfter says that the cluster could not be read after what, a hop or
// the upgrade, so the record kept may predate what it changed.
func warnUnreadAfter(report *automa.Report, what string) {
	logx.As().Warn().Str("component", "cluster").
		Msg("Could not read the live state after the " + what + "; the record kept may predate the " + what + "'s changes")
	steps.AddReportWarnings(report, []string{"cluster could not be read after the " + what + "; its recorded state " +
		"may predate the " + what + "'s changes, which the next run may report as out-of-band"})
}

// recordSoftware patches st with name installed at version.
func recordSoftware(st *state.State, name, version string) {
	if st.MachineState.Software == nil {
		st.MachineState.Software = map[string]state.SoftwareState{}
	}
	sw := st.MachineState.Software[name]
	sw.Name, sw.Version, sw.Installed = name, version, true
	st.MachineState.Software[name] = sw
}

// sentence makes s a sentence: a capital first letter and a full stop.
func sentence(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:] + "."
}
