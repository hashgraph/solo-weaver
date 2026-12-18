# Global Flags

Flags on this page work on every `solo-provisioner` command.

| Flag | Short | What it does | Default |
|---|---|---|---|
| `--config` | `-c` | Path to config file. On an already-installed block node the file's `blockNode` settings override what is recorded for the running release. See [Configuration](configuration.md). | none |
| `--output` | `-o` | Output format: `text` or `json`. | `text` |
| `--log-level` | — | Log level: `debug`, `info`, `warn`, `error`. | from config file |
| `--force` | `-y` | Force an override, or skip a confirmation prompt. | `false` |
| `--verbose` | `-V` | Show expanded step-by-step output. Repeat for more detail. | off |
| `--non-interactive` | — | Turn off the TUI and print raw log lines. A command that would ask for confirmation goes on without asking, as it does with no terminal. Use this in CI. | `false` |
| `--version` | `-v` | Print the version and exit. | — |
| `--help` | `-h` | Print help for the command you typed it on. | — |

> `--force`, `--non-interactive` and `--output=json` also let a command that would destroy
> changes made outside solo-provisioner go ahead, and record the overwritten values in the
> action history. Without them, such a command stops and names `--override-drift`. None of
> them gets past something solo-provisioner couldn't read. Today that is
> `teleport node uninstall` and `teleport cluster uninstall`: see
> [Drift guard](../commands/README.md#drift-guard).

> `eso operator uninstall` is the exception: `--force` and `--non-interactive` do not get it
> past External Secrets Operator objects that still hold finalizers, because going ahead could
> only leave a partial uninstall. See
> [`eso operator uninstall`](../commands/alloy.md#eso-operator-uninstall). Recovering from one
> takes the install's own `--recover-partial-uninstall` flag, not `--force`.

> `consensus node install` stops when a kept PVC differs from the requested volume settings. When
> it will not mount a kept PVC, it asks for confirmation in a terminal. `--force` skips the stop and
> the question. `--non-interactive` and `--output=json` skip only the question, and install without
> the data of that PVC. The `--recreate-pvcs` delete needs a confirmed prompt or `--force`. With
> `--non-interactive`, `--output=json` or no terminal on stdin or stderr, there is no prompt, so the
> install stops before it deletes a PVC, unless `--force` is set. A confirmation covers only the PVCs
> that the prompt named. If other PVCs are found after the prompt, the install stops.
> `--force` also lets `--expand-pvcs` and `--recreate-pvcs` change a PVC that solo-operator did not
> create for this node. Without `--force`, the install stops before it changes such a PVC. See
> [Install over kept PVCs](../commands/README.md#install-over-kept-pvcs).

> `--profile` is **not** a global flag. It lives on the command stacks that need it —
> `block node …` and `alloy cluster install`. `kube cluster install` does not take one.
> See [Deployment profiles](deployment-profiles.md).

## Choosing an output format

`--output` picks the **stdout** format. It does not change what the command does, with one
exception. A JSON run cannot ask for confirmation, so on a terminal it is refused. For a command
that asks for confirmation:

| Flag | stdin is a terminal | stdin is not a terminal |
|---|---|---|
| `--non-interactive` | goes on without asking | goes on without asking |
| `--output json` | refused unless `--force` | goes on without asking |

`--output json --non-interactive` on a terminal is refused too. See the commands that ask in
[the command guide](../commands/README.md).

**`text` (default)** — for a person:

- On a terminal you get the interactive TUI.
- Piped, or with `--non-interactive`, you get plain console log lines.

**`json`** — for automation (Ansible, `jq`, CI):

- **stdout carries data only.** For a workflow command that is the tagged summary
  object; for a one-shot command (`network reassert`) it is a single JSON document.
  A command with its own `--output` (`network firewall show`) is the exception.
- The summary object:
  `{"type":"summary","status":…,"report_path":…,"warnings":[…],"report":{…}}`
  `warnings` hoists every step's non-fatal, operator-facing warning (for example
  a block-node storage path that is not on local block storage) so automation can
  read them without walking `report`. It is always an array, empty when clean.
- Select the summary by its tag, not by position:
  ```bash
  solo-provisioner block node install --profile=mainnet -o json | jq 'select(.type=="summary")'
  ```
- **One JSON object per log event (NDJSON) on stderr.** Read progress from there:
  ```bash
  solo-provisioner block node install --profile=mainnet -o json 2>&1 >/dev/null | jq -r .message
  ```
- `-o json` **forces non-interactive mode**. The TUI never renders, matching
  `kubectl -o json` and `terraform -json`.
- Human-facing error panels also go to **stderr**, so the stdout JSON stays clean.

A command whose workflow runs writes the workflow report file (`setup_report_<timestamp>.yaml`)
either way; its path shows up in the `report_path=…` log field and in the JSON summary object.
A command that stops before its workflow starts — bad input, a lock another command holds, the
drift guard, an uninstall whose reset cannot run — writes neither: the error panel goes to
stderr and the exit code is non-zero.

## Error-handling flags

Workflow commands (`block node …`, `kube cluster …`, `alloy cluster …`, `eso operator …`) accept one of these.
They are mutually exclusive.

| Flag | On failure | Default |
|---|---|---|
| `--stop-on-error` | Stop at the first failing step. Steps already done stay done. | `true` |
| `--rollback-on-error` | Undo the steps that already succeeded, then stop. | `false` |
| `--continue-on-error` | Log the failure and keep going. | `false` |

```mermaid
flowchart LR
    S[Step fails] --> Q{Which flag?}
    Q -->|--stop-on-error| A[Stop.<br/>Completed steps remain]
    Q -->|--rollback-on-error| B[Undo completed steps,<br/>then stop]
    Q -->|--continue-on-error| C[Log it,<br/>run the next step]
```

> Rollback is not shown in the TUI. To confirm it ran, check `helm list -A` or the
> workflow report YAML named in `report_path=…`.

## Hidden flags

`--skip-hardware-checks` skips hardware validation. It is hidden on purpose: skipping the
checks can leave you with an unstable node or lost data. See [hidden flags](../dev/hidden-flags.md).
