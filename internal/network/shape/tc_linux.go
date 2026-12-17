// SPDX-License-Identifier: Apache-2.0

//go:build linux

package shape

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"strings"

	"github.com/joomcode/errorx"
)

// tcBin is the absolute path to the tc binary. Absolute (never bare "tc" off
// PATH) so a caller cannot hijack the privileged invocation via an
// attacker-controlled directory (see docs/dev/security-model.md).
const tcBin = "/sbin/tc"

type execTCRunner struct{}

// run execs `tc <args...>` and wraps any non-zero exit with the combined output.
func (r *execTCRunner) run(ctx context.Context, args ...string) error {
	out, err := exec.CommandContext(ctx, tcBin, args...).CombinedOutput()
	if err != nil {
		return errorx.ExternalError.Wrap(err,
			"tc %s failed: %s", strings.Join(args, " "), strings.TrimSpace(string(out)))
	}
	return nil
}

func (r *execTCRunner) ClassChange(ctx context.Context, nic, minor, rate, ceil string, prio int) error {
	return r.run(ctx, tcClassChangeArgs(nic, minor, rate, ceil, prio)...)
}

func (r *execTCRunner) QdiscDelRoot(ctx context.Context, nic string) error {
	// Best-effort: swallow the error so a fresh veth (no root qdisc yet) or a
	// recycled veth name both start from a clean rebuild.
	_ = exec.CommandContext(ctx, tcBin, tcQdiscDelRootArgs(nic)...).Run()
	return nil
}

func (r *execTCRunner) QdiscAddRoot(ctx context.Context, nic, defaultMinor string) error {
	return r.run(ctx, tcQdiscAddRootArgs(nic, defaultMinor)...)
}

func (r *execTCRunner) ClassAddRoot(ctx context.Context, nic, rate, ceil string) error {
	return r.run(ctx, tcClassAddRootArgs(nic, rate, ceil)...)
}

func (r *execTCRunner) ClassAdd(ctx context.Context, nic, minor, rate, ceil string, prio int) error {
	return r.run(ctx, tcClassAddArgs(nic, minor, rate, ceil, prio)...)
}

func (r *execTCRunner) QdiscAddFqCodel(ctx context.Context, nic, minor, handle string) error {
	return r.run(ctx, tcQdiscAddFqCodelArgs(nic, minor, handle)...)
}

func (r *execTCRunner) ClassStats(ctx context.Context, dev string) (map[string]ClassStat, error) {
	out, err := tcOutput(ctx, "-s", "-j", "class", "show", "dev", dev)
	if err != nil {
		return nil, err
	}
	return parseClassStats(out, dev)
}

// QdiscRootExists implements TCRunner.
func (r *execTCRunner) QdiscRootExists(ctx context.Context, dev string) (bool, error) {
	out, err := tcOutput(ctx, "-j", "qdisc", "show", "dev", dev)
	if err != nil {
		// A missing device lands here: "cannot determine", not "no qdisc".
		return false, err
	}

	return qdiscRootPresent(out, dev)
}

// qdiscRootPresent decides whether `tc -j qdisc show` output declares weaver's
// root qdisc. Split from the exec so the "cannot determine" branches are
// testable without a kernel.
func qdiscRootPresent(out []byte, dev string) (bool, error) {
	// Empty stdout would decode as an empty list; reject it rather than read it
	// as "root qdisc gone".
	if len(bytes.TrimSpace(out)) == 0 {
		return false, errorx.ExternalError.New(
			"tc -j qdisc show dev %s produced no output; cannot determine whether the root qdisc is present", dev)
	}

	var raw []tcQdiscJSON
	if err := json.Unmarshal(out, &raw); err != nil {
		return false, errorx.ExternalError.Wrap(err,
			"failed to parse tc qdisc JSON for dev %s", dev)
	}

	for _, q := range raw {
		if q.isWeaverRoot() {
			return true, nil
		}
	}
	return false, nil
}

// newExecTCRunner returns the production TC runner that shells out to /sbin/tc.
func newExecTCRunner() TCRunner {
	return &execTCRunner{}
}
