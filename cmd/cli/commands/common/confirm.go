// SPDX-License-Identifier: Apache-2.0

package common

import (
	"github.com/automa-saga/errx"
	"github.com/joomcode/errorx"

	"github.com/hashgraph/solo-weaver/internal/ui/prompt"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
)

// ShouldConfirm reports whether a command should ask before a destructive action. A
// command decides this here, not with prompt.ShouldPrompt: JSON output sets
// ui.NonInteractive, so ShouldPrompt is false and the question would be skipped for a
// person at a terminal. ShouldConfirm refuses that run instead; they must pass --force.
func ShouldConfirm(force bool) (bool, error) {
	if err := refuseUnconfirmedJSON(force); err != nil {
		return false, err
	}
	return prompt.ShouldPrompt(force), nil
}

// refuseUnconfirmedJSON refuses a run with --output json and no --force when stdin is a
// terminal. A run whose stdin is not a terminal is allowed.
func refuseUnconfirmedJSON(force bool) error {
	if force || !OutputIsJSON() || !prompt.StdinIsTerminal() {
		return nil
	}
	return errx.Decorate(errorx.RejectedOperation.New("a run with --output json cannot ask for confirmation"),
		reasons.PreconditionNotMet, "Pass --force to go on without the question.")
}
