// SPDX-License-Identifier: Apache-2.0

package common

import (
	"github.com/automa-saga/errx"
	"github.com/joomcode/errorx"

	"github.com/hashgraph/solo-weaver/internal/ui/prompt"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
)

// RefuseUnconfirmedJSON refuses a run with --output json and no --force when stdin is a
// terminal. Call it before a command's confirmation. JSON output sets ui.NonInteractive,
// so prompt.ShouldPrompt is false and the confirmation is skipped; a person at the
// terminal must pass --force instead. A run whose stdin is not a terminal is allowed.
func RefuseUnconfirmedJSON(force bool) error {
	if force || !OutputIsJSON() || !prompt.StdinIsTerminal() {
		return nil
	}
	return errx.Decorate(errorx.RejectedOperation.New("a run with --output json cannot ask for confirmation"),
		reasons.PreconditionNotMet, "Pass --force to go on without the question.")
}
