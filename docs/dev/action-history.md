# Action history

`/opt/solo/weaver/state/action_history.yaml` records every action solo-provisioner ran on a
host and the state files each one changed. Persisted state says what a component looked like
after its last run; the action history is the only account of which command got it there.
No production code reads the file back. It is for operators and tooling, which read it with
`state.ReadActionHistory`.

## The contract

Every state update leaves an entry. A state update is writing, removing or moving a state file:

- a component file: `profile`, `firewall`, `system`, `cluster`, `blocknode`, `consensus`,
  `teleport` (`<id>.yaml`);
- `provisioner.yaml`;
- the pre-split legacy state: `state.yaml`, its `.legacy` and `.diverged-*` copies, and the
  `*.installed` / `*.configured` marker files.

Lock files, logs, reports and the host firewall's own config file are not state.

An action is recorded once its workflow has started, however it ends, because by then it may
have changed the host. A command that stops earlier (bad input, a lock another command holds,
state it cannot read, the drift guard, a cluster reset that cannot run) changed nothing and
records nothing.

State files are written first and the entry second. A crash between the two, or an append
that fails after the state landed, leaves state with no entry. By then the action has run, so
a lost entry never fails the command: it ends as the action did, and a warning says the entry
was not appended and which file to check. A re-run records its entry with no `components`,
since the files already hold its content. That is the accepted limit of writing state and
history without a transaction. Every other way a run can end is recorded.

State files and history appends are synced to disk. Each append starts on a new line, so an
entry a full disk cut short doesn't run into the next one. A file or entry that landed but could
not be synced counts as written: its entry is not marked `notPersisted` and still names the file.
Every command says it was not synced to disk, rather than that it was not recorded.

## Entry format

The file is a stream of YAML documents, one per entry, appended in order:

```yaml
---
intent:
  action: uninstall
  target: firewall
inputs:
  force: true
timestamp: 2026-10-24T09:12:03Z
outcome: succeeded
components:
  - firewall
```

| Field | Meaning |
|---|---|
| `intent` | The action and its target, e.g. `install` / `blocknode`. |
| `inputs` | The inputs the action ran with. |
| `timestamp` | When the entry was recorded. |
| `outcome` | `succeeded` or `failed`. A workflow that failed and was rolled back is `failed`: a rollback does not prove the host is back where it was. |
| `notPersisted` | Set only when a state file the action meant to write did not land, so persisted state does not match what the action did: a component file, or `provisioner.yaml` when a version stamp failed (in the command's workflow, or in a startup pass that changed files). A failed action that wrote nothing is just `failed`. |
| `error`, `reason` | Why the action failed or its state did not land, as the operator sees it, and the reason code attached to that error. For a failed workflow, this is the failed step's own error. |
| `components` | The state files whose content the action changed, created or removed. |
| `ownedDrift` | The out-of-band changes to the action's owned components that it ran over. |

### `components`

`components` names a file only when its content moved: a run that rewrites a file with the same
content lists nothing, and timestamps never count. So the latest entry naming a file is the
action that last changed it. A component file is named by its id; `provisioner.yaml` is
`provisioner`; the legacy files are `legacy`. When `notPersisted` is set, `components` lists
only the files that did land.

Entries written before the machine record was split into `profile`, `firewall` and `system`
name `machine`, and entries written before outcomes were recorded have no `outcome`.

### `ownedDrift`

Each record names the component and field, its persisted and live values, and:

- `destroyAllowed`: the drift guard let the run go ahead over a change its action destroys;
- `destroyed`: the run was allowed to destroy the change (`destroyAllowed`) and its own read
  after the workflow no longer finds it. A run that converges over a change without being
  allowed to destroy it, such as a block node run over host firewall drift, records `false`
  even when it overwrote the change;
- `unconfirmed`: the run was allowed to destroy the change, but its read after the workflow
  failed, so whether the change is gone is unknown;
- `unobserved`: the run could not read the live value at all. The drift guard stops a run that
  would destroy such a change, so `destroyAllowed` is never set with it.

The `eso operator` and `alloy cluster` commands have no drift guard: they only warn. So their
records leave `destroyAllowed` and `destroyed` false whether or not the run changed the release
(`alloy cluster uninstall` removes a hand-upgraded `grafana-alloy`, for example), and set
`unobserved` when the cluster could not be read before the run.

A record that keeps the operator's decision, such as the host firewall's, is never replaced by
what the host shows, so the same drift is recorded again on every run until it is repaired.

## Which files each target can change

`state.TargetFiles(target)` lists the state files a target's commands can change. Tooling uses
it to go from a target to its files. `bll.NewBaseHandler`, `state.RunOwning` and
`state.CheckTargetOwns` refuse to manage a component outside their target's row, so the table can't drift from the writers.

| Target | Files |
|---|---|
| `blocknode` | `blocknode`, `profile`, `firewall`, `system`, `provisioner` |
| `consensus` | `consensus`, `profile` |
| `teleport-node` | `teleport`, `system` |
| `teleport-cluster` | `teleport` |
| `firewall` | `firewall` |
| `alloy` | `cluster` |
| `eso` | `cluster` |
| `cluster` | every state file: `kube cluster uninstall` removes them all |
| `system` | every state file: a startup migration pass can rewrite them all |

## Which commands record what

| Command | Entry |
|---|---|
| `block node`, `consensus`, `teleport` commands | One entry per run, after its workflow, naming the files it changed. A run whose workflow failed still writes its state and records `failed`. |
| `network firewall create` | `install` / `firewall`. `inputs.config` is the applied table in the `--from-file` format, and `inputs.force` the `--force` flag. |
| `network firewall delete` (with or without `--all`) | `uninstall` / `firewall`, with `inputs.force`. |
| Other `network firewall` verbs | Nothing: `create-allow-rule`, `delete --name`, `add`, `remove`, `set`, `reapply` and `refresh-dns` change only the firewall's own config and the kernel, not a state file. |
| `kube cluster install` | `install` / `cluster`. A failed install leaves the `system` record as it was and records `failed`. |
| `kube cluster upgrade` | `upgrade` / `cluster`, one entry per hop, naming the files the hop wrote. A charts or structural hop that failed still records the cluster, except that a node-exporter swap that stopped after removing the old chart keeps the record of it, so the next upgrade finishes the swap. |
| `eso operator install`, `eso operator uninstall` | `install` or `uninstall` / `eso`, naming `cluster` when the record changed; `inputs.namespace` is the `--namespace` flag. The run records the whole cluster as it leaves it, a failed run too, except that it keeps the record of a node-exporter swap `kube cluster upgrade` stopped, so the next upgrade finishes it. `ownedDrift` lists the out-of-band changes to the ESO release found before the run. |
| `alloy cluster install`, `alloy cluster uninstall` | `install` or `uninstall` / `alloy`, naming `cluster` when the record changed. The install's `inputs` are `profile`, `clusterName`, `environment` and `monitorBlockNode`; the uninstall has none. Otherwise as for `eso operator`, with `ownedDrift` for the `alloy`, `node-exporter` and `prometheus-operator-crds` releases; only an uninstall that leaves no `grafana-alloy` drops the record of a stopped node-exporter swap. |
| `kube cluster uninstall` | `uninstall` / `cluster`, naming every state file it removed. The uninstall empties the state directory but keeps `action_history.yaml`, so the history outlives the cluster, and the `.lock` files it holds, so no other command can write state before it records what it removed. |

When a command's workflow records the provisioner version (cluster creation inside
`kube cluster install` or `block node install`), that command's entry lists `provisioner`; a
version that step could not record shows in the step's own completion line, and marks the entry
`notPersisted` with "the provisioner version was not recorded; startup migrations may run again
on the next invocation". A version written but not synced counts as recorded. A version the
startup pass could not record, and a pass entry that could not be written, are shown as a
warning, once; a startup migration that deferred is a warning on every command until it runs.
A command whose workflow ran lists it in that workflow's run summary: the summary table, the
saved report and, under `--output=json`, the JSON summary's `warnings`. A command that stopped
before a workflow ran prints it when the command ends, on stderr, as one NDJSON `warn` record
per warning under `--output=json`.

## Startup migration passes

The startup migrations that run before a command, and the version stamp that ends them, are one
action: a `migrate` / `system` entry.

```yaml
---
intent:
  action: migrate
  target: system
inputs:
  fromVersion: 0.14.0
  toVersion: 0.15.0
  migrations: [per-component-state, cilium-agent-restart]
outcome: succeeded
components: [profile, firewall, system, cluster, blocknode, consensus, teleport, provisioner, legacy]
```

- `migrations` lists every migration the pass applied that is still in effect, host ones
  included. `rolledBack` lists those applied and then rolled back after a later one failed, and
  `failed` the one that failed. A migration whose rollback failed stays in `migrations`.
  `fromVersion` is empty on a host with no recorded version.
- `deferred` lists the migrations that could not run yet, such as the Cilium ones while the
  Kubernetes API is down; they run again on a later command. `toVersion` is the running
  binary's version. The version was recorded only if `components` names `provisioner`; a pass
  with `deferred` never records it.
- A pass is recorded when it changed a state file. A pass that changed no state file records
  nothing: a pass whose migrations only deferred, host-only migrations on a host with nothing to
  stamp, a stamp that found `provisioner.yaml` already describing the running binary (such as a
  concurrent invocation's second stamp, which waits a few seconds for the first one's lock), a
  stamp that failed with nothing else changed, or a failed pass whose rollback put every state
  file back (no state update happened; the log file has every attempt). A failed pass that left
  a file changed records `failed`.
- A version stamp that fails warns the operator. If the pass changed files, its entry is also
  marked `notPersisted`; a stamp that fails on its own appends nothing, so one that keeps failing
  doesn't add an entry on every invocation. A stamp that wrote `provisioner.yaml` but could not
  sync it is not `notPersisted`: the entry names `provisioner`, and the warning says the version
  was not synced to disk.
- If the files the pass's migrations touched can't be read, the entry names none of them, and
  the operator is warned.
- `components` names `provisioner` only when the stamp itself changed `provisioner.yaml`. When
  migrations ran, it also compares the files they declare and the legacy files; a pass that only
  stamps compares no file. So a command running at the same time is not credited to the pass:
  a stamp-only pass runs without the startup lock. `per-component-state` declares every
  component file and `provisioner.yaml`, so a write during that split, which runs once on a
  pre-split host, is credited to the pass.
- Recording a pass is best-effort: an entry that cannot be written, or was appended but not
  synced, becomes a warning, and the pass's own result stands.

## Writing state in code

- Start every entry with `state.NewEntry(ctx, intent, inputs)`. For a workflow's run,
  `steps.WorkflowEntry` also sets the outcome, the failed step's error and the provisioner
  version from the report.
- Write state only through `state.Writer.Commit` (or `state.RunOwning`, for a command outside
  `BaseHandler`). It writes the listed component files, then appends the entry, on every exit:
  when a file did not land, the entry is marked `notPersisted` with the error. An entry that
  can't be appended is always a warning, never `Commit`'s error. When the entry's outcome is
  `failed`, an unsynced write is a warning too, and `Commit` returns nil, so the command reports
  the workflow's own failure.
- Use `state.Writer.Record` for an action that changed the host but whose state never reached
  `Commit`, such as a refresh that failed after the workflow. With a cause (the action failed),
  an entry that can't be appended is a warning and `Record` returns nil, so the command fails
  with the action's own error, reason and hints intact.
- Use `state.RecordAround` for an action that changes state files without `Commit`, such as
  `kube cluster uninstall`. It compares every state file before and after, so the caller must
  hold every lock for them; if the files can't be read, the entry names none and the operator
  is warned. It returns the action's own error.
- Record a workflow's run inside the function passed to `common.RunWorkflow`, before it
  returns the report, so a warning about recording it reaches the run summary and the saved
  report.
- The startup pass runs through `state.RecordStartupPass`. A startup migration that writes state
  lives in `internal/state` and declares its files with `stateFiles(dir)`; see
  [Migration Framework](migration-framework.md#startup-migration-runner).
- A new writer's target needs a row in `state.TargetFiles`.
- `TestEveryStateWriterIsAccountedFor` (`internal/state/lock_invariant_test.go`) fails when a
  call that writes state appears without a row saying how it holds its lock and how its write
  reaches the action history.
