# Command Reference

Every `solo-provisioner` command, by stack.

| Stack | Guide | What it does |
|---|---|---|
| `block node` | [block-node.md](block-node.md) | Install, upgrade, reset and remove a Hedera Block Node |
| `network` | [network/](network/) | Three scopes, one guide each: [firewall](network/firewall.md), [policy](network/policy.md), [shape](network/shape.md); plus [reassert](network/reassert.md), which spans all three |
| `alloy` / `eso` | [alloy.md](alloy.md) | Grafana Alloy metrics and logs; External Secrets Operator |
| `kube cluster` | [below](#kubernetes-cluster) | The Kubernetes stack underneath everything |
| `teleport` | [below](#teleport) | Secure SSH and kubectl access |
| `daemon service` | [below](#daemon-service) | The `solo-provisioner-daemon` systemd service |
| `consensus node` | [below](#consensus-node) | Install, uninstall, start and stop a consensus node (experimental) |
| `consensus migration soak` | [below](#consensus-migration-soak) | Consensus-node migration soak watcher |
| `diagnose logs` | [below](#diagnose-logs) | Read, follow and filter the CLI and daemon logs |
| `feature-gate` | [below](#utilities) | List feature gates and their maturity |
| `version` | [below](#utilities) | Version information |

Also useful:

- [Global flags](../reference/global-flags.md) — flags that work everywhere
- [Configuration](../reference/configuration.md) — config file, env vars, proxy
- [Deployment profiles](../reference/deployment-profiles.md) — what `--profile` selects
- [Workflows](../workflows.md) — end-to-end recipes
- [Monitoring the traffic shaper](../traffic-shaper-monitoring.md) — signals, alerts and what to check when one fires
- [Troubleshooting](../troubleshooting.md)

---

## Quick reference card

```bash
# INSTALLATION
# Download from: https://github.com/hashgraph/solo-weaver/releases
sudo ./solo-provisioner install

# BLOCK NODE
sudo solo-provisioner block node check       --profile=<profile>
sudo solo-provisioner block node install     --profile=<profile> [--values=<file>] [--plugin-preset=<preset>]
sudo solo-provisioner block node upgrade     --profile=<profile> [--values=<file>] [--with-reset|--purge-storage]
sudo solo-provisioner block node reconfigure --profile=<profile> [--values=<file>] [--no-restart]
sudo solo-provisioner block node reset       --profile=<profile> [--purge-storage]
sudo solo-provisioner block node uninstall   --profile=<profile> [--with-reset|--purge-storage]
sudo solo-provisioner block node reconcile-shaper --statusz-url=<url> [--check]
sudo solo-provisioner block node tc-attach   --veth=<iface> [--detach]

# KUBERNETES
sudo solo-provisioner kube cluster install
sudo solo-provisioner kube cluster uninstall
sudo solo-provisioner kube cluster upgrade --experimental [--all] [--to=<minor>]   # experimental
sudo solo-provisioner kube cluster upgrade --plan --experimental                 # read-only
sudo solo-provisioner kube operator install     # solo-operator (private images: needs pull secret)
sudo solo-provisioner kube operator uninstall

# NETWORK — HOST FIREWALL
sudo solo-provisioner network firewall create [--mgmt-cidrs=<cidr|fqdn,...>] [--blocked-cidrs=<cidr|fqdn,...>] [--from-file=<yaml>]
sudo solo-provisioner network firewall create-allow-rule --name=<name> [--proto=tcp|udp] [--icmp-echo]
sudo solo-provisioner network firewall add|remove --name=<name> [--cidr=<list>] [--port=<list>]
sudo solo-provisioner network firewall set    --name=<name> [--cidrs=<list>] [--ports=<list>]
sudo solo-provisioner network firewall show   [--name=<name>] [--output=yaml|commands]
sudo solo-provisioner network firewall delete --name=<name> | --all
sudo solo-provisioner network firewall reapply
sudo solo-provisioner network firewall refresh-dns

# NETWORK — WORKLOAD POLICY
sudo solo-provisioner network policy create --name=<name> --stamp=<class>|--deny [--ports=<list>] [--cidrs=<list>]
sudo solo-provisioner network policy add|remove --name=<name> --cidr=<list>
sudo solo-provisioner network policy set    --name=<name> [--cidrs=<list>]
sudo solo-provisioner network policy show   [--name=<name>]
sudo solo-provisioner network policy delete --name=<name>

# NETWORK — BANDWIDTH SHAPING
sudo solo-provisioner network shape create --device=egress|ingress --rate=<rate>|auto --default=<class>
sudo solo-provisioner network shape create --class=<name> --rate=<rate> [--ceil=<rate>] [--prio=<0-7>]
sudo solo-provisioner network shape set    --class=<name> [--rate=<rate>] [--ceil=<rate>]
sudo solo-provisioner network shape show   [--class=<name>]
sudo solo-provisioner network shape watch  --device=<dir> --iface=<iface> [--class=<name>] [--interval=<d>] [--count=<n>]
sudo solo-provisioner network shape delete --class=<name>

# NETWORK — RECOVERY (spans all three planes; the daemon runs this automatically)
sudo solo-provisioner network reassert [--check]

# TELEPORT
sudo solo-provisioner teleport node install    --token=<token> --proxy=<addr>
sudo solo-provisioner teleport node uninstall
sudo solo-provisioner teleport cluster install --values=<file>
sudo solo-provisioner teleport cluster uninstall

# EXTERNAL SECRETS OPERATOR (ESO)
sudo solo-provisioner eso operator install    [--namespace=<ns>] [--recover-partial-uninstall]
sudo solo-provisioner eso operator uninstall  [--namespace=<ns>]
sudo solo-provisioner eso secret create       --store=<name> --name=<secret> --namespace=<ns> --set KEY=store/path[#field]
sudo solo-provisioner eso secret delete       --name=<secret> --namespace=<ns>

# ALLOY
sudo solo-provisioner alloy cluster install   [--cluster-name=<name>] [--monitor-block-node]
sudo solo-provisioner alloy cluster uninstall

# DAEMON
sudo solo-provisioner daemon service install [--components=<list>] [--cn-node-id=<id>] [--cn-orbit=<ns>]
sudo solo-provisioner daemon service install --from-config=<path>
sudo solo-provisioner daemon service uninstall
sudo solo-provisioner daemon service check          # alias: status
sudo solo-provisioner daemon service start|stop

# CONSENSUS NODE (experimental: needs --experimental)
sudo solo-provisioner consensus node install   --experimental --namespace=<ns> --node-id=<id> --profile=<profile> [--deployment-package-dir=<dir>] [--start-policy=Auto|Manual] [--reconcile-timeout=<duration>]
sudo solo-provisioner consensus node uninstall --experimental --namespace=<ns> --node-id=<id> [--force]
sudo solo-provisioner consensus node start     --experimental --namespace=<ns> --node-id=<id> [--ready-timeout=<duration>]
sudo solo-provisioner consensus node stop      --experimental --namespace=<ns> --node-id=<id> [--ready-timeout=<duration>]

# CONSENSUS MIGRATION SOAK
sudo solo-provisioner consensus migration soak start  --node-id=<id> --cutover-ts=<RFC-3339> --migration-plan=<path>
sudo solo-provisioner consensus migration soak stop   [--keep-state]
sudo solo-provisioner consensus migration soak status

# DIAGNOSE
solo-provisioner diagnose logs [-n <count> | --head <count>] [-f] [--source=cli|daemon|all]
                               [--level=<level>] [--since=<dur|time>] [--grep=<regex>]
                               [--message=<regex>] [--field=key=value ...] [--output=text|json]
solo-provisioner diagnose logs --last-error [--source=cli|daemon|all] [--since=<dur|time>]
                               [--grep=<regex>] [--message=<regex>] [--field=key=value ...]

# UTILITIES
solo-provisioner version [--output=text|json]
solo-provisioner feature-gate [list] [--activation-version=<n>] [--maturity=alpha|beta|ga|deprecated]
                                     [--enabled[=false]] [--output=text|json]
solo-provisioner --help
```

---

> **Flags not listed below.** Every command in the sections that follow also accepts the
> [global flags](../reference/global-flags.md) — `--config`, `--output`, `--log-level`,
> `--force`, `--verbose`, `--non-interactive`.
>
> **`--profile`** does not apply to these stacks. `kube cluster install` accepts
> it as a hidden flag but **ignores** it; the others never took one.

## Kubernetes cluster

`kube cluster install` sets up a complete single-node Kubernetes environment.

### What gets installed

| Component | Role |
|---|---|
| kubeadm / kubelet | Cluster initialization and node agent |
| CRI-O | Container runtime |
| Cilium | Container networking (CNI) |
| MetalLB | Load balancer for bare-metal Kubernetes |
| Helm | Package manager |
| kubectl | Kubernetes CLI |
| k9s | Terminal Kubernetes UI |
| Metrics Server | Resource metrics for pods and nodes |
| bash-completion | Shell completion support for `kubectl` and `helm` (optional) |

### Shell completion

`kubectl` and `helm` get bash tab-completion set up alongside the binaries. Each gets a
one-line loader at `/usr/local/share/bash-completion/completions/<tool>` that generates the
completion script from the installed binary on first use, so it never goes stale when the
pinned tool version changes and it costs nothing at shell startup.

Completion needs a **login shell**. On Debian the bash-completion hook in `/etc/bash.bashrc`
ships commented out, so `sudo -s` and `sudo bash` get no completion at all regardless of what
is installed — use `sudo -i`, or log in fresh.

Completion is a convenience, not a cluster requirement. If the `bash-completion` package
cannot be installed, the cluster install carries on without it; the loaders are still written
and begin working as soon as the package is present. Only bash is set up today, and
`kube cluster uninstall` removes the loaders again.

```bash
sudo solo-provisioner kube cluster install

# Undo completed steps if a later one fails
sudo solo-provisioner kube cluster install --rollback-on-error
```

| Flag | What it does |
|---|---|
| `--stop-on-error` | Stop at the first failing step (default) |
| `--rollback-on-error` | Undo completed steps if a later one fails |
| `--continue-on-error` | Keep going past failures |

### State it records

Cluster install installs host binaries, so it records what the host now has in
`/opt/solo/weaver/state/system.yaml`, and the running CLI's version in `provisioner.yaml`.
It holds the `system` record for its whole run. While another command holds it (a
`teleport node install` or `uninstall`, or a `block node install` that is setting up the
cluster itself), it fails at once with `system is being modified (held by pid N)` and
changes nothing. Re-run it once that command finishes.

Each run whose workflow started adds one `install` / `cluster` entry to
`/opt/solo/weaver/state/action_history.yaml`, even when it fails. A failed install leaves
`system.yaml` as it was, and its entry records `outcome: failed`. See
[Action history](../dev/action-history.md).

### Two things it deliberately does not do

- **No node-specific firewall rules.** The `inet weaver-host-firewall` table is applied by the
  block-node workflow instead — see
  [Networking switches](block-node.md#networking-two-independent-switches).
- **`--node-type` declares the workload; `--profile` sizes it.** `--node-type` is the
  single component intended for this cluster (e.g. `consensus`, `block`) and, with
  `--profile`, selects which hardware floor the host is validated against. Cluster
  install is workload-agnostic and installs **no** operator/CRDs. Both flags are
  optional, with different scopes:
  - `--node-type` may stand alone → validate the substrate hardware floor only.
  - `--profile` **requires** `--node-type` (you cannot size a floor without a workload).

> **The solo-operator is installed separately** by [`kube operator install`](#operator),
> not by cluster install. Its chart and images may live in a private registry, so it needs
> credentials placed first. `--profile mainnet --node-type consensus` validates a mainnet
> consensus host but does not install anything operator-related.

### Operator

Installs/uninstalls the **solo-operator** (and its bundled CRDs) — required by
block nodes and consensus nodes. It is a single
cluster-scoped operator, so one install serves all namespaces/components.

```bash
# The operator's images are private; create its pull secret first, then install.
kubectl -n solo-operator create secret docker-registry private-registry-creds \
  --docker-server=ghcr.io --docker-username=<user> --docker-password=<token>
sudo solo-provisioner kube operator install               # --image-pull-secret private-registry-creds (default)
sudo solo-provisioner kube operator install --allow-upgrade  # upgrade an already-installed operator to the pinned version
sudo solo-provisioner kube operator uninstall             # idempotent; also clears a release stuck mid-install
```

| Flag | What it does |
|---|---|
| `--image-pull-secret` | Name of a docker-registry Secret in the operator namespace used to pull the operator's private images (default `private-registry-creds`). Must already exist; empty disables (public images). |
| `--allow-upgrade` | Upgrade the solo-operator to the pinned version if a different version is already installed. Off by default — a version mismatch fails rather than silently changing a running operator. |
| `--stop-on-error` / `--rollback-on-error` / `--continue-on-error` | Error-handling mode (mutually exclusive). |

> Run order: `kube cluster install` → create the `private-registry-creds` secret in `solo-operator` →
> `kube operator install` → `block node install` or `consensus node install`. See
> [acceptance-tests §F](../dev/acceptance-tests.md).

### Upgrade (experimental)

> **Experimental.** `kube cluster upgrade` is hidden and runs only with `--experimental` or
> `SOLO_PROVISIONER_ENABLE_KUBE_CLUSTER_UPGRADE=1`. Under `sudo`, use the flag, because `sudo` drops the
> environment.

`kube cluster upgrade` moves the cluster toward the Kubernetes and Cilium versions this binary
installs, one step at a time. Each run reads the live cluster, plans the steps left, and applies
the next one. `--all` applies every remaining step, reading the cluster again after each. How the
plan is built and what each step does is in [docs/dev/cluster-upgrade.md](../dev/cluster-upgrade.md). What to
expect on the node, and what to do when a step fails, is in the [cluster upgrade runbook](../cluster-upgrade-runbook.md).

```bash
sudo solo-provisioner kube cluster upgrade --plan --experimental
sudo solo-provisioner kube cluster upgrade --dry-run --experimental
sudo solo-provisioner kube cluster upgrade --experimental
sudo solo-provisioner kube cluster upgrade --all --experimental --to=1.35
sudo solo-provisioner kube cluster upgrade --all --experimental --force --output json
```

| Flag | Description |
|---|---|
| `--plan` (alias `--list`) | List every remaining upgrade step and change nothing |
| `--dry-run` | Show the next step and its pre-step checks, and change nothing |
| `--all` | Apply every remaining step, re-planning after each, instead of only the next one |
| `--to` | Stop at this Kubernetes minor (1.35) or its latest patch (1.35.10); defaults to the version this binary installs |
| `--stop-on-error` | Stop execution on first error (default behaviour when no execution-mode flag is set) |

`--plan`, `--dry-run` and `--all` cannot be combined. `--rollback-on-error` and
`--continue-on-error` are refused: a Kubernetes upgrade cannot be rolled back, and the next step
must not run after one failed.

Before it changes anything, an interactive run lists the steps it will apply and asks to go on.
`--force`, `--non-interactive` or a run without a terminal skips the question. With `--output json`,
a run whose stdin is a terminal is refused without `--force`, even with `--non-interactive` or a
piped stdout (`| jq`). Ctrl-C at the question is a no. With `--all`, the walk stops if the
plan changes from the steps confirmed.

Plan a maintenance window. A step to a new Kubernetes minor restarts every pod on the node, the
block node included. Other steps restart only their own components. See
[Downtime](../dev/cluster-upgrade.md#downtime).

A run holds the `system` and `cluster` state locks from the first read to the end, so another
command that changes the cluster fails at once with `<record> is being modified (held by pid N)`.
`--plan` and `--dry-run` take no lock.

To stop a run, press Ctrl-C:

- **Once** (or SIGHUP): the step that runs finishes and is recorded, and no other step starts. A
  SIGHUP, such as a dropped SSH session, never stops more than that.
- **Twice** (or SIGTERM): the step is stopped. A stopped Kubernetes step starts cri-o and the
  kubelet again and lifts the node's cordon, which can take minutes.
- **Three times**: the CLI exits at once with code 130.

Under `nohup`, SIGHUP is ignored as usual. After any stop, run the command again: a Kubernetes step
that stopped before it lifted its cordon is finished first (`--plan` shows `finish an interrupted
Kubernetes step`). When cri-o or the kubelet is not running, the plan is blocked with the command to
start them. While a `kubeadm upgrade apply`, `kubeadm upgrade node` or `cilium upgrade` still runs, the
next Kubernetes or Cilium step refuses to start and names the process; run the command again once it
ends.

When `kubeadm upgrade apply` or `cilium upgrade` fails, the error shows the last lines of its output.
All of it is in `/opt/solo/weaver/logs/kubeadm-upgrade-apply.log` or
`/opt/solo/weaver/logs/cilium-upgrade.log`; each run overwrites the file. Follow one that a stopped run
left running with `sudo tail -f <file>`.

Each step is one workflow and one `upgrade` / `cluster` entry in the action history. A step ends
by checking the node, waiting until the whole cluster can be read, and recording it. A record that
cannot be written is a warning, not a failure. When the cluster reaches or is at the target, the run
records the cluster and the host binaries, and adds an entry only when a record changed or the
record could not be written.

The run ends with what it applied and what is next. With `--output json` the last object has
`"type": "upgrade"`, the `outcome` (`applied`, `walked`, `at-target`, `blocked`, `declined`,
`stopped`, `interrupted` or `failed`), the steps `applied` and those `remaining`. The command exits
0 when the step or the walk finished, or the cluster is at the target. A walk stopped with Ctrl-C
ends `interrupted` and exits non-zero.

#### The plan

Kubernetes moves one minor at a time, and each minor step lands on that minor's latest patch.
Cilium moves first whenever it does not run on the next Kubernetes minor. Charts that a minor
needs are upgraded in their own step just before it. Charts the catalog no longer manages under
their release name, such as the Bitnami node-exporter, are migrated first. A cluster on Kubernetes
1.33.4 with Cilium 1.18.1 and MetalLB 0.15.2 gets:

```text
Cluster upgrade plan: 8 steps remaining (target: Kubernetes 1.36.5, Cilium 1.20.2)

  Version ladder:
  [next]  1. Cilium      1.18.1  -> 1.18.16  (patch)
          2. Cilium      1.18.16 -> 1.19.10  (minor)
          3. Kubernetes  1.33.4  -> 1.33.13  (patch)
          4. Kubernetes  1.33.13 -> 1.34.13  (minor)
          5. Cilium      1.19.10 -> 1.20.2   (minor)
          6. Kubernetes  1.34.13 -> 1.35.10  (minor)
          7. metallb     0.15.2  -> 0.16.1   (needed by Kubernetes 1.36)
          8. Kubernetes  1.35.10 -> 1.36.5   (minor)
```

When the cluster cannot be planned, for example because it has more than one node, its Cilium
agent and chart differ, or a chart's last Helm revision failed or is still pending, the command
lists each reason, changes nothing and exits non-zero. The plan needs the live cluster: with no
kubeconfig (run it with `sudo`), or when the API server does not answer, it says so and plans
nothing.

A node-exporter swap that stopped after it removed the Bitnami chart is planned again: the state
record still names the legacy chart. The swap checks that the `ServiceMonitor` CRD exists before it
removes anything (`alloy cluster install` installs it). A cri-o upgrade keeps the previous release's
config files under `/opt/solo/weaver/sandbox/backup/cri-o-before-<version>`; re-apply any change of
your own from there.

### Uninstall

Tears down the whole Kubernetes stack — kubeadm, CRI-O, Cilium, everything — while keeping the
downloads cache.

```bash
sudo solo-provisioner kube cluster uninstall
```

> **Every running workload stops.** This includes the block node.

It asks for confirmation first. `--force`, `--non-interactive` or a run without a terminal skips the
question. With `--output json`, a run whose stdin is a terminal is refused without `--force`.

It also stops and disables the solo-provisioner daemon and removes its unit file and its three unit
links: `/usr/lib/systemd/system/solo-provisioner-daemon.service`,
`/etc/systemd/system/solo-provisioner-daemon.service` and
`/etc/systemd/system/multi-user.target.wants/solo-provisioner-daemon.service`, including links an
earlier uninstall left dangling. A host without the daemon uninstalls as before. On a consensus host
this also ends a consensus migration soak in progress; its state is deleted with the rest of
`/opt/solo/weaver`, so it does not resume. The daemon binary stays in
`/opt/solo/weaver/bin`, and `block node install --traffic-shaping-enabled` provisions the daemon
again. Until then the host firewall stays loaded and is replayed at boot, but nothing re-asserts it
every minute. If the uninstall warns that the daemon was not stopped (systemd unreachable), run
`sudo systemctl stop solo-provisioner-daemon` before the next `block node install`.

It also deletes everything under `/opt/solo/weaver/state/` except `action_history.yaml` and the
`.lock` files, so it takes every state lock first. While any other solo-provisioner command holds one, it fails at
once with `<record> is being modified (held by pid N)`, before tearing anything down. Re-run it
once that command finishes.

It resets the cluster with `kubeadm reset` before anything else, and refuses before tearing anything
down when that reset cannot run: kubeadm fails verification or cannot be verified, or kubeadm is
missing from `/opt/solo/weaver/sandbox/bin` or CRI-O is not running while a control plane is still
on the host. A control plane is `admin.conf` or a control-plane static pod manifest under
`/etc/kubernetes` or its sandbox copy `/opt/solo/weaver/sandbox/etc/kubernetes`, or a running
`kube-apiserver`, `etcd`, `kube-controller-manager` or `kube-scheduler` process; one that cannot be
checked counts as present. The refusal holds with `--force` and with `--continue-on-error`, so no
flag tears down a cluster whose reset cannot run. The error names the files and processes it found
and how to fix it (put kubeadm back, start CRI-O, or reboot the host when only processes are left);
do that, then re-run the uninstall. When kubeadm is missing and no control plane is left, the reset
is skipped and the teardown goes on.

A `kubeadm reset` that runs and fails, or that exits 0 but leaves a control-plane process running,
also stops the uninstall before the teardown, in every error mode, and is recorded as a failed
uninstall. kubeadm may already have deleted etcd's data by then; its output is in
`/opt/solo/weaver/logs/kubeadm-reset.log`. The error says what to do: free a busy mount under
`/var/lib/kubelet`, or reboot the host to stop processes left running, then re-run the uninstall.
The process check goes by name, so another Kubernetes or etcd running on the same host counts too;
stop it before uninstalling.

The action history survives the uninstall and gains one `uninstall` / `cluster` entry naming
every state file it removed, even when the uninstall fails. An uninstall refused before the
teardown starts, by a held lock or a reset that cannot run, changed nothing and records
nothing. A later `kube cluster install` on the host appends to the same history. See [Action history](../dev/action-history.md).

---

## Teleport

Two independent agents:

| Agent | Gives you | Command |
|---|---|---|
| Node agent | SSH access to the host | `teleport node install` |
| Cluster agent | kubectl access to the cluster | `teleport cluster install` |

### Node agent (SSH)

```bash
sudo solo-provisioner teleport node install \
  --token=<join-token> \
  --proxy=proxy.teleport.example.com:443
```

| Flag | Required | What it does |
|---|---|---|
| `--token` | yes | Join token for the agent |
| `--proxy` | yes | Teleport proxy address as `host:port` |

`install` installs the catalog's Teleport version and skips a host where the agent is already installed, whatever version it runs. If the agent is only partly installed or configured, for example a binary or a command link in `/usr/local/bin` was deleted, `install` stops and lists the files rather than install or configure over it. Restore the missing files, or uninstall the agent and delete the listed files that remain, then install again.

Remove it, stopping the systemd service and cleaning up binaries and config:

```bash
sudo solo-provisioner teleport node uninstall
```

`uninstall` stops before removing a node agent that changed since solo-provisioner last
recorded it, or that it can't read: see [Drift guard](#drift-guard). For the node agent, a
change is its binaries installed or its `/usr/local/bin` links created. A hand edit of
`/etc/teleport/teleport.yaml` or of the service unit is not detected, and `uninstall` removes
it.

| Flag | Required | What it does |
|---|---|---|
| `--override-drift` | no | Proceed even if this destroys changes made outside solo-provisioner; they are recorded in the action history |

### Cluster agent (kubectl)

```bash
sudo solo-provisioner teleport cluster install --values=/path/to/teleport-values.yaml

# Pin a chart version the infrastructure catalog lists
sudo solo-provisioner teleport cluster install \
  --values=/path/to/teleport-values.yaml \
  --version=18.6.4
```

| Flag | Required | What it does |
|---|---|---|
| `--values` | yes | Teleport Helm values file |
| `--version` | no | Teleport Helm chart version (default: the catalog default) |

How the chart is checked depends on the version:

- **No `--version`, or a version the infrastructure catalog lists:** the chart is checked against its catalog checksum before it is installed. A checksum mismatch or a failed download stops the install.
- **Any other version:** the chart is installed from the Teleport repository without an integrity check, and a warning is logged. Use this only for a version you have verified yourself.

`teleport.version` in the config file works the same way as `--version`. Pick a version no newer than the Teleport cluster the agent joins. If the agent's Helm release is already deployed, `install` leaves it as it is, whatever chart version it runs. A release in any other state, such as failed or pending, is refused; check it with `helm history teleport-agent -n teleport-agent`.

Remove the Helm release:

```bash
sudo solo-provisioner teleport cluster uninstall
```

`uninstall` stops before removing a cluster agent that changed since solo-provisioner last
recorded it (its chart version pinned with a hand-run `helm upgrade`, say), or that it can't
read: see [Drift guard](#drift-guard). `teleport cluster install` keeps an existing release
and records it as it finds it.

| Flag | Required | What it does |
|---|---|---|
| `--override-drift` | no | Proceed even if this destroys changes made outside solo-provisioner; they are recorded in the action history |

### Drift guard

`teleport node uninstall` and `teleport cluster uninstall` stop before removing an agent
that changed since solo-provisioner last recorded it, by hand or by an earlier run that
stopped before recording. The run lists each changed field and exits non-zero, having
changed nothing.

- Re-run with `--override-drift` to remove it anyway. `--force`, `--non-interactive` and
  `--output=json` also go ahead.
- A run that goes ahead records the overwritten values in
  `/opt/solo/weaver/state/action_history.yaml`. Each change in the entry's `ownedDrift` says
  whether the run was allowed to destroy it (`destroyAllowed`), and whether the run's own read
  after the uninstall no longer finds it (`destroyed`). A run can fail and still have removed
  it; one that left it in place records `destroyed: false`.
- Each uninstall checks its own agent only. A change to the other agent never stops it, and
  stays on record for that agent's commands. An agent already removed by hand never stops it
  either.
- `install` records the agent as it finds it, so after it `uninstall` no longer stops for
  that change.

If solo-provisioner can't read the agent before the run, `uninstall` stops and says it
cannot verify it, even with `--override-drift`, `--force` or `--output=json`: nothing goes
past an agent nobody could see.

- For the cluster agent, that's a kubeconfig whose API server doesn't answer within 3
  seconds, or a Helm release list that fails. A flaky or unreachable API server now stops
  the uninstall: re-run once it answers.
- A host with no kubeconfig has no cluster to act on, so that never stops it. For a cluster
  that's gone for good, remove its kubeconfig first.
- `install` over an agent it can't read records `could not be read` and adopts what it
  finds.

---

## Daemon service

`solo-provisioner-daemon` is a long-running systemd service. It handles consensus-node upgrade
handoffs and, for block nodes with traffic shaping on, reconciles nft sets from statusz and
attaches ingress shaping on each pod create.

### Prerequisites

| Prerequisite | Detail |
|---|---|
| Root privileges | Every daemon command needs `sudo` |
| A reachable cluster | Via the admin kubeconfig |

### Install

One step: bootstrap `daemon.yaml`, provision RBAC, generate the daemon kubeconfig, and start
the service.

```bash
# Interactive — prompts for components, cn-node-id and cn-orbit when daemon.yaml is absent
sudo solo-provisioner daemon service install

# Non-interactive / CI: consensus-node only
sudo solo-provisioner daemon service install \
  --components=consensus-node --cn-node-id=0.0.3 --cn-orbit=hedera-network

# Override the CN upgrade staging directory
sudo solo-provisioner daemon service install \
  --components=consensus-node --cn-node-id=0.0.3 --cn-orbit=hedera-network \
  --cn-upgrade-dir=/custom/path/data/upgrade/current

# Copy a pre-built daemon.yaml into place, then run the workflow
sudo solo-provisioner daemon service install --from-config=/path/to/daemon.yaml
```

| Flag | What it does | Default |
|---|---|---|
| `--components` | Comma-separated components to enable: `consensus-node`, `block-node` | prompted |
| `--cn-node-id` | Hedera node identifier for the consensus node, e.g. `0.0.3` | prompted |
| `--cn-orbit` (alias `--cn-namespace`) | Namespace where consensus-node `NetworkUpgradeExecute` CRs are watched — the orbit *is* the namespace | prompted |
| `--cn-upgrade-dir` | Consensus-node upgrade staging directory | `/opt/hgcapp/services-hedera/HapiApp2.0/data/upgrade/current` |
| `--bn-orbit` (alias `--bn-namespace`) | Kubernetes namespace (orbit) for the block-node component | prompted |
| `--from-config` | Path to an existing `daemon.yaml` to copy to `/opt/solo/weaver/config/daemon.yaml` | none |

**How config bootstrap works:**

- If `daemon.yaml` already exists, its values are kept and the command does not prompt.
- Individual fields can still be overridden with the component-scoped flags above.
- If a component named in `--components` is missing from `daemon.yaml` or would not run (disabled,
  or with no monitor turned on), install stops before changing anything and prints how to fix it.
  It never adds or re-enables a component in an existing `daemon.yaml`. The `block node` commands
  write the block-node component from the block node's traffic-shaping setting, so for
  `block-node` the fix is `block node reconfigure --traffic-shaping-enabled`, or `block node install
  --traffic-shaping-enabled` when the block node is not installed, after `daemon service stop` if
  the daemon is running (and `daemon service start` if that command then fails). For
  `consensus-node` it is an edit to `daemon.yaml`, which the error spells out.
- An unknown name in `--components` fails the command.
- With `--from-config`, the file is checked before it is copied into place: it must exist and load, and
  when `--components` is also given it must enable those components. A source that is not a regular
  file, such as a pipe, can be read only once, so it is copied unchecked.

**Removing a component:** run `daemon service uninstall` first, then re-run `install` with the
new `--components` list. At least one component must be selected — RBAC and kubeconfigs are only
provisioned for the components you choose.

**After the service starts:** install checks that the daemon runs every component `daemon.yaml`
enables. The daemon skips a component whose kubeconfig it cannot use (missing, unreadable by the
`weaver` user, or malformed) and keeps running without it, so install fails, leaves the daemon
running, and prints how to find the cause and re-provision the component. A consensus-node
kubeconfig file that is missing or unreadable stops the daemon from starting instead. The `block node`
commands run the same check for block-node when traffic shaping is on.

### Check, start, stop, uninstall

```bash
# Print the full /status response: per-component monitor state, connectivity errors,
# and prerequisite probe failures. 'status' is an alias for 'check'.
sudo solo-provisioner daemon service check
sudo solo-provisioner daemon service status

sudo solo-provisioner daemon service start
sudo solo-provisioner daemon service stop
sudo solo-provisioner daemon service uninstall
```

`check` exits non-zero when a component prerequisite probe fails, a monitor is degraded, or the
daemon is not running every component `daemon.yaml` enables, for example a block-node it skipped
because its kubeconfig file could not be loaded. It also fails when `daemon.yaml` is missing or does
not load, or when the daemon answers `/health` but does not return a readable `/status`.

---

## Consensus node

> **Experimental.** The `consensus` group is hidden and runs only with `--experimental` or
> `SOLO_PROVISIONER_ENABLE_CONSENSUS_NODE_OPERATOR_MANAGED=1`. Under `sudo`, use the flag, because `sudo` drops the
> environment.

`consensus node install` creates the solo-operator CRs of one node: the Orbit, 11 config CRs and the
ConsensusCapsule. For the full install procedure, see
[acceptance-tests §F](../dev/acceptance-tests.md#f-consensus-node-deployment).

Only `--namespace` (alias `--orbit`) and `--node-id` apply to every `consensus node` subcommand. The
other install flags, `--profile` included, belong to `install`. Put them after the subcommand:
`consensus node install --profile local`, not `consensus node --profile local install`.

### Install: data volumes

```bash
# All volumes on PVCs of the cluster default StorageClass
sudo solo-provisioner consensus node install --experimental --namespace hiero-network-1 --node-id 0 \
  --profile local --default-volume-type pvc

# Only the saved volume on a PVC of a named StorageClass
sudo solo-provisioner consensus node install --experimental --namespace hiero-network-1 --node-id 0 \
  --profile local --volume name=saved,type=pvc,size=500Gi,storageClass=fast-ssd
```

| Flag | What it does |
|---|---|
| `--default-volume-type` | Default backing for all data volumes: `emptydir\|hostpath\|pvc` (empty = emptydir) |
| `--default-pvc-size` | Default PVC size for pvc-backed volumes when size= is omitted (empty = per-volume default) |
| `--default-pvc-storage-class` | Default StorageClass for pvc-backed volumes (empty = cluster default) |
| `--default-pvc-access-mode` | Default access mode for pvc-backed volumes: `ReadWriteOnce\|ReadWriteOncePod` (empty = ReadWriteOnce). A consensus node is a single writer; ReadWriteMany/ReadOnlyMany are rejected |
| `--volume` | Per-volume backing override, repeatable: `name=<vol>[,type=,path=,size=,storageClass=,accessMode=]` (e.g. `name=saved,size=500Gi,storageClass=fast-ssd`) |
| `--volumes-file` | YAML file of volume backings (`defaults:` + `volumes:`). CLI flags override the file |

> **`pvc` needs a StorageClass.** `kube cluster install` does not install one. Check with
> `kubectl get storageclass`. Preflight stops the install if a named StorageClass is missing, or if
> a volume needs the default and none exists. `--force` changes this to a warning.

### Install over kept PVCs

`consensus node uninstall` keeps the node's PVCs. A later install with the same namespace and node
ID finds them by name (`<orbit>-consensus-<node-id>-<volume>`). The solo-operator uses an existing
PVC as it is and never changes it. Before the install changes the cluster, the
`precheck-consensus-pvcs` step compares each existing PVC with the requested volume settings:

| Requested backing | Existing PVC | Result |
|---|---|---|
| any | none | The check passes (fresh install). |
| `pvc`, same size, storage class and access mode | yes | The check passes. The node uses the PVC and its data. |
| `pvc`, different size, storage class or access mode | yes | The install stops. `--force` uses the PVC as it is, and the requested settings have no effect. |
| `emptydir` or `hostpath` | yes | In a terminal, the install names each PVC and asks `Install consensus node <id> without the data in its kept PVCs?`. `Yes` installs without the data and keeps the PVC. `No` (the default) stops. `--force`, `--non-interactive` or `--output=json` install without the data, keep the PVC and show a warning. With no terminal and none of these flags, the install stops. |

The check compares sizes as quantities, so `1Ti` and `1024Gi` are equal. If you do not set a
storage class, the check accepts the class that the cluster gave the PVC. The error names each PVC
and gives the commands to continue:

- To keep a PVC, install again with its current values, for example `--volume name=saved,size=500Gi`.
- To make a PVC larger, pass `--expand-pvcs`.
- To start with a new PVC, or to remove a PVC that the node will not mount, pass `--recreate-pvcs`.

```bash
# Grow the kept saved PVC from 500Gi to 1Ti; the data is kept
sudo solo-provisioner consensus node install --experimental --namespace hiero-network-1 --node-id 0 \
  --volume name=saved,type=pvc,size=1Ti --expand-pvcs

# Delete the kept PVCs that differ or will not be mounted; their data is lost
sudo solo-provisioner consensus node install --experimental --namespace hiero-network-1 --node-id 0 \
  --volume name=saved,type=pvc,storageClass=fast-ssd --recreate-pvcs
```

| Flag | What it does |
|---|---|
| `--expand-pvcs` | Grow a kept PVC that is smaller than the requested size; size must be the only difference, the PVC must be Bound and its StorageClass must allow volume expansion. A PVC that solo-operator did not create for this node needs --force. The data is kept |
| `--recreate-pvcs` | Delete each kept PVC that differs from the requested volume settings (the operator then creates it again) or that this install will not mount (emptydir/hostpath). DELETES THE DATA in those PVCs. The node must be uninstalled. A PVC that solo-operator did not create for this node needs --force. Asks for confirmation; without a prompt (--non-interactive, --output=json or no terminal), needs --force |

The flags follow these rules:

- `--expand-pvcs` covers only a larger size. A smaller size, or a different storage class or access
  mode, needs `--recreate-pvcs`. If you pass both flags, `--expand-pvcs` takes the PVCs that it can
  grow, and `--recreate-pvcs` takes the others.
- If a PVC cannot grow (it is not Bound, it has no StorageClass, or its StorageClass does not allow
  expansion), the install stops. It never deletes that PVC instead.
- `--recreate-pvcs` deletes only the PVCs that differ or that the node will not mount. It keeps the
  PVCs that match. For an `emptydir` or `hostpath` volume, it only deletes the PVC.
- `--recreate-pvcs` stops if the node is still installed, because its pod uses the PVCs. Run
  `consensus node uninstall` first.
- Without `--force`, `--expand-pvcs` and `--recreate-pvcs` change only the PVCs that solo-operator
  created for this node. Such a PVC has the labels `app.kubernetes.io/managed-by=solo-operator`,
  `operator.solo.hiero.org/orbit=<orbit>`, `operator.solo.hiero.org/node-id=<id>` and
  `volume-type=<volume>`. If a PVC that a flag would change does not have these labels (for example,
  you or another tool created it), the install stops before the prompt and changes no PVC. To see
  the labels, run `kubectl -n <namespace> get pvc --show-labels`. If the PVC is for this node, run
  install again with `--force`. The install then changes the PVC and the summary shows a warning.
  `--force` also skips the delete prompt.
- The flags never change a PVC whose UID, size or access modes cannot be read. If
  `--recreate-pvcs` would delete such a PVC, or `--expand-pvcs` would grow it, the install stops
  and changes no PVC, also with `--force`. In all other cases, the install handles such a PVC as
  before.
- If the install mounts a kept PVC that solo-operator did not create for this node, the summary
  shows a warning. The install continues.
- `--recreate-pvcs` names each PVC that it will delete, with its size, and asks for confirmation. If
  no PVC will be deleted, it does not ask. `--force` skips the prompt and deletes the PVCs. With
  `--non-interactive`, `--output=json` or no terminal (for example cron, CI, `ssh` without `-t`, or
  input from a pipe), there is no prompt, and only `--force` allows the delete. Without `--force`,
  the install stops before it changes anything, and the error names the PVCs. A pipe on the output,
  such as `| tee install.log`, keeps the prompt, because the prompt reads stdin and writes to stderr.
  If stderr also goes to a pipe or a file (`2>&1 | tee` or `> install.log 2>&1`), there is no prompt.
- The install deletes only the PVCs that you confirmed. If a PVC that will be deleted is not in the
  list that you confirmed (it was created or created again after the prompt), the install stops
  and changes no PVC. Run install again to confirm the new list. If the node is still installed, or
  a PVC cannot grow, the install stops before the prompt.
- The summary at the end of the install names each PVC that `--expand-pvcs` expanded or
  `--recreate-pvcs` deleted. If the install fails, the summary names the PVCs that were deleted
  before the failure. If a delete fails, the summary also names that PVC and each PVC that the
  install kept.
- A flag wins over `--force` for the PVCs that it covers.
- The `precheck-consensus-pvcs` step only checks the PVCs. The `reconcile-consensus-pvcs` step
  changes them, directly before the ConsensusCapsule is created.
- Before the first change, the `reconcile-consensus-pvcs` step sends the ConsensusCapsule to the
  cluster as a server-side dry-run. If the cluster rejects the capsule (admission, RBAC or schema),
  the install stops with the rejection message and changes no PVC.
- The install tries the capsule apply again, up to 4 times in total, if the API server or the
  network fails for a short time. It does not try again after a rejection.
- If the capsule apply still fails after `--recreate-pvcs` deleted PVCs (for example, the API server
  is not available), the data in those PVCs is gone and no node is installed. The error and the
  summary name the deleted PVCs. Fix the cause and run the same install command again. The deleted
  PVCs no longer exist, so the install creates new ones.

> **Data loss.** `--recreate-pvcs` deletes PVC data, and `--rollback-on-error` cannot restore it. An
> expanded PVC cannot become smaller again. If the PersistentVolume reclaim policy is `Retain`, the
> old PersistentVolume stays `Released` and the new PVC gets a new PersistentVolume.
>
> The new size of an expanded PVC can show in `status.capacity` only after the node pod mounts the
> volume. The install does not wait for it. If a later install finds a mounted PVC whose
> `status.capacity` is smaller than its requested size, the summary shows a warning that the
> expansion is not finished, with a `kubectl describe pvc` command.

### Start policy

`--start-policy` sets `spec.startPolicy` on the node's ConsensusCapsule. It tells when the consensus
process starts:

| Value | Effect |
|---|---|
| `Auto` | The process starts when the pod boots, after the network genesis. |
| `Manual` | The process stays stopped until you run `consensus node start`. |

Install does not set `spec.desiredRunState`. That field belongs to `consensus node start` and
`consensus node stop` (see [Start and stop](#start-and-stop)). An interactive install does not prompt
for the start policy. If the node stays stopped after install, the next steps show the
`consensus node start` command.

`--start-policy Manual` does not stop a node that `consensus node start` started. Its
`desiredRunState` stays `Running`. To hold that node stopped, run `consensus node stop`.

If you do not give `--start-policy`, a new node gets `Auto`. `install --force` on an installed node
keeps the current policy of that node, so a `Manual` node stays `Manual`. To change the policy, give
the flag. Install never changes a value that `consensus node start` or `stop` set.

```bash
# Install node 0 and keep it stopped, then start it after the network genesis
sudo solo-provisioner consensus node install --experimental --namespace hiero-network-1 --node-id 0 \
  --profile local --deployment-package-dir ./pkg --start-policy Manual
sudo solo-provisioner consensus network genesis --experimental --namespace hiero-network-1
sudo solo-provisioner consensus node start --experimental --namespace hiero-network-1 --node-id 0
```

### Install: reconcile wait

After `consensus node install` applies the ConsensusCapsule, it waits until the solo-operator
reads the current spec: `status.observedGeneration` reaches `metadata.generation`. Any phase is
a success. Install does not wait for the node to run. If the operator does not reconcile the
capsule within `--reconcile-timeout`, install fails with a non-zero exit code. Before this check,
an operator that could not reconcile the capsule (for example, an RBAC error) gave exit 0 and no pod.

```bash
# Wait up to 5 minutes, for example on a slow registry
sudo solo-provisioner consensus node install --experimental --namespace hiero-network-1 --node-id 0 \
  --profile local --reconcile-timeout 5m

# Do not wait
sudo solo-provisioner consensus node install --experimental --namespace hiero-network-1 --node-id 0 \
  --profile local --reconcile-timeout 0
```

| Flag | What it does |
|---|---|
| `--reconcile-timeout` | How long to wait for the solo-operator to reconcile the ConsensusCapsule (read its new spec). The install fails after this time; it does not wait for the node to run. 0 skips the wait. Default `3m`. |

Example error:

```text
Error: the solo-operator did not reconcile consensus node 0 in 3m0s
Hints:
  - Read the operator log: kubectl -n solo-operator logs deploy/solo-operator-controller-manager
  - Inspect the capsule conditions and events: kubectl -n hiero-network-1 describe consensuscapsule <capsule>
  - After you repair the cause, the operator reconciles the node automatically. Do not install it again.
```

If the capsule has conditions with `status=False` at the timeout, the error shows them first, for example
`condition ApplicationPropertiesReady=False (ConfigMapNotFound): referenced config "app-props" has no ConfigMap "app-props" yet`.

If install cannot read the capsule at the timeout, the error gives the API error, not the operator.

After this failure, the capsule, the Orbit and the config CRs stay in the cluster, and the node is
in `state.yaml`. `--rollback-on-error` does not remove them. When you repair the cause, the operator
reconciles the existing capsule. To remove the node, run `consensus node uninstall`.

The install status line and the `consensus network genesis` readiness wait show a capsule that the
operator has not reconciled as `not reconciled yet`, not as `Pending`. Genesis counts such a
capsule as not ready, so it fails at `--ready-timeout`.

### Uninstall

`consensus node uninstall` removes one node:

1. It removes the ConsensusCapsule ownerReference from the node's PVCs. The solo-operator makes the
   capsule the owner of the PVCs, so without this step Kubernetes deletes the PVCs with the capsule.
2. It deletes the node's ConsensusCapsule and waits until the capsule is gone. Directly before the
   delete, and on each poll while it waits, it releases any PVC that the capsule owns again.
3. It deletes the node's 11 config CRs.
4. It deletes the Orbit only when no other ConsensusCapsule is left in the namespace.
5. It removes the node from `state.yaml`. When the Orbit is gone, it also removes the Orbit.

The command keeps the gossip and gRPC TLS Secrets, the PVCs and the hostPath data. When the last
node is removed, the solo-operator also deletes the orbit's `NetworkGenesis` CR together with the
Orbit. The genesis ConfigMaps that it generated (for example `genesis-config`) stay. To install the
network again, run `consensus network genesis` again after the nodes are installed.
When the node is already gone, the command succeeds and changes nothing.

```bash
sudo solo-provisioner consensus node uninstall --experimental --namespace hiero-network-1 --node-id 0

# Skip the confirmation prompt
sudo solo-provisioner consensus node uninstall --experimental --namespace hiero-network-1 --node-id 0 --force
```

`--node-id` is required, because `0` is a valid ID. The global `--force` and `--non-interactive`
flags skip the confirmation prompt. With `--output json`, a run whose stdin is a terminal is refused without `--force`.

| Flag | Required | What it does |
|---|---|---|
| `--node-id` | yes | Consensus node ID (0-based). |
| `--namespace` (alias `--orbit`) | no | Kubernetes namespace (also used as the Orbit CR name). Default `hiero-network-1`. |

> **The node stops.** Deleting the ConsensusCapsule removes the node's pod. The Secrets, PVC data
> and hostPath data stay. To remove them, delete them manually. emptyDir data (the default volume
> type) is deleted with the pod.

### Start and stop

`consensus node start` and `consensus node stop` start and stop the consensus process of an
installed node. The pod and its sidecars stay up. The commands do not start or stop the process
themselves. They set `spec.desiredRunState` on the node's ConsensusCapsule, and the solo-operator
starts or stops the process:

| Command | `spec.desiredRunState` | The command waits until |
|---|---|---|
| `start` | `Running` | the capsule phase is `Running` or `Active` |
| `stop` | `Stopped` | `status.runState` and the capsule phase are `Stopped` |

Each command does these steps:

1. It makes sure that the node is installed. `start` also makes sure that the node is not offline
   (`spec.offline`) and that the namespace has a network genesis (the `genesis-config` ConfigMap).
2. It sets `spec.desiredRunState` with server-side apply, under its own field manager
   `solo-weaver-runstate`. The apply sends only this field, so it does not change the rest of the
   capsule. A later `consensus node install --force` keeps the value.
3. It waits until the solo-operator has read the change (`status.observedGeneration`) and acted on
   it, then it shows the phase and the run state. If the phase becomes `Failed`, the command fails
   immediately.

The commands work for both start policies (`Auto` and `Manual`). The value stays on the capsule. If
the pod of a stopped `Auto` node restarts, the process starts at boot, and then the solo-operator stops
it again. `consensus network genesis` does not wait for a node that is stopped.

When the value is already correct, the command changes nothing and succeeds. `stop` before the
network genesis, or on an offline node, sets the value and does not wait, because no process runs.

```bash
# Stop node 0, then start it again
sudo solo-provisioner consensus node stop  --experimental --namespace hiero-network-1 --node-id 0
sudo solo-provisioner consensus node start --experimental --namespace hiero-network-1 --node-id 0

# Set the value and do not wait
sudo solo-provisioner consensus node stop --experimental --namespace hiero-network-1 --node-id 0 --ready-timeout 0
```

| Flag | Required | What it does |
|---|---|---|
| `--node-id` | yes | Consensus node ID (0-based). |
| `--namespace` (alias `--orbit`) | no | Kubernetes namespace (also used as the Orbit CR name). Default `hiero-network-1`. |
| `--ready-timeout` (`start`) | no | How long to wait for the node to reach phase Running or Active (0 disables the wait). Default `5m`. |
| `--ready-timeout` (`stop`) | no | How long to wait for the operator to stop the consensus process (0 disables the wait). Default `5m`. |

If the wait times out, `spec.desiredRunState` stays set and the solo-operator continues to act on
it. Examine the capsule with `kubectl -n <ns> get consensuscapsule <name> -o yaml`.

If a `stop` timed out because the consensus process did not stop (phase still `Active`), a
later `start` succeeds immediately. The phase `Active` comes from the process that did not stop.

---

## Consensus migration soak

Drives the consensus-node migration **soak watcher** that runs inside
`solo-provisioner-daemon`. These commands talk to the running daemon over its Unix socket, so
the daemon must already be installed and running — see [Daemon service](#daemon-service).

Soak lifecycle lives under `consensus migration soak`, separate from the `daemon service` tree
which is scoped to daemon lifecycle only.

```bash
# Start
sudo solo-provisioner consensus migration soak start \
  --node-id=0.0.3 \
  --cutover-ts=2025-09-01T00:00:00Z \
  --migration-plan=/path/to/migration-plan.yaml

# Stop and delete state — the daemon will NOT auto-resume
sudo solo-provisioner consensus migration soak stop

# Stop but keep elapsed soak time — the daemon WILL auto-resume on its next restart
sudo solo-provisioner consensus migration soak stop --keep-state

# Status
sudo solo-provisioner consensus migration soak status
```

| Command | Flag | Required | What it does |
|---|---|---|---|
| `start` | `--node-id` | yes | Consensus node ID |
| `start` | `--cutover-ts` | yes | Cutover timestamp, RFC-3339 (`2025-09-01T00:00:00Z`) |
| `start` | `--migration-plan` | yes | Path to the migration plan file on the host |
| `stop` | `--keep-state` | no | Preserve `cutover-state.jsonl` so the daemon resumes on restart. Default `false` |

---

## Diagnose logs

The CLI and the daemon write their logs as JSON, one object per line. `diagnose logs` reads those files and shows them as readable console lines, so you do not need `tail` or `jq`. It needs no cluster and works on a host that is only partly installed.

| Log | File |
|---|---|
| `cli` | `/opt/solo/weaver/logs/solo-provisioner.log` |
| `daemon` | `/opt/solo/weaver/logs/solo-provisioner-daemon.log` |

```bash
# The last 50 entries of the CLI log
sudo solo-provisioner diagnose logs

# Follow the daemon log, warnings and above
sudo solo-provisioner diagnose logs --source daemon -f --level warn

# Both logs, merged by time, for one field value in the last hour
sudo solo-provisioner diagnose logs --source all --since 1h --field reason=UpgradeMonitorWatchClosed

# The first 20 entries that mention cilium, as JSON
sudo solo-provisioner diagnose logs --head 20 --grep cilium --output json

# The most recent error, in full, after a command has already failed
sudo solo-provisioner diagnose logs --last-error
```

| Flag | What it does |
|---|---|
| `--source` | Log to read: `cli` (default), `daemon`, or `all`. `all` merges both by timestamp. |
| `-n`, `--tail` | Show the last N entries that match. Default `50`. `0` shows none, which is useful with `--follow`. |
| `--head` | Show the first N entries that match instead of the last. Cannot be combined with `--tail` or `--follow`. |
| `-f`, `--follow` | Keep streaming new entries, and keep following across log rotation. |
| `--level` | Show entries at this level and above: `trace`, `debug`, `info`, `warn`, `error`, `fatal`, `panic`. |
| `--since` | Show entries newer than a duration (`10m`, `2h`) or an RFC3339 time. |
| `--grep` | Show entries whose caller, message or `key=value` fields match a regular expression. |
| `--message` | Show entries whose message matches a regular expression. Fields are not searched. |
| `--field` | Show entries where a field equals a value, as `key=value`. Repeat the flag to require several. A dotted key such as `step.name` reaches a nested field. |
| `--last-error` | Show the most recent error in full (stack trace, reason, hints), as `-V` would have. Combine with `--source`, `--since`, `--grep`, `--message` or `--field`. Cannot be combined with `--tail`, `--head`, `--follow` or `--level`. |

How it behaves:

- Every filter must match.
- When any filter is set, lines that are not JSON are left out.
- With `--output json` the matching entries are printed unchanged, one JSON object per line, so you can pipe them to `jq`.
- Colors are used only when the output is a terminal. Set `NO_COLOR` to turn them off.
- A log file that does not exist yet is treated as empty. With `--follow` the command waits for it to appear.

### Replaying the last error

When a command fails, the short error panel suggests re-running with `-V`. Re-running a long or one-shot command is often not possible. The failure is already in the log, with its full stack trace, reason code and hints, so `--last-error` shows it again in the same layout `-V` uses:

```bash
sudo solo-provisioner diagnose logs --last-error
```

- It picks the newest entry at `error` level or above. The filters you pass decide which errors count, so `--source all --field reason=FileMissing` shows the latest `FileMissing` error from either log.
- Only what the log recorded is shown. The error type and code are not in the log, so they are left out.
- If no error matches, it prints `No error entries found.` and exits 0. With `--output json` it prints nothing in that case, and otherwise prints the raw log entry.

---

## Utilities

```bash
# Human-readable
solo-provisioner version

# JSON
solo-provisioner version --output=json

# Short flag
solo-provisioner -v
```

### Feature gates

```bash
solo-provisioner feature-gate list
solo-provisioner feature-gate list --maturity=alpha --output=json
```

Lists each feature gate with its maturity, the activation version it turns on at, whether it is
enabled, and a description. For ALPHA features it also prints the opt-in env var. Read-only; runs
without `sudo`. The root `--help` footer shows the current activation version.

| Flag | Description |
|---|---|
| `--activation-version` | Show only features that activate at this activation version (0 = all). |
| `--maturity` | Show only features with this maturity (alpha\|beta\|ga\|deprecated). |
| `--enabled` | Show only enabled features; `--enabled=false` shows only disabled. |

Help is available at every level of the command tree:

```bash
solo-provisioner --help
solo-provisioner block --help
solo-provisioner block node --help
solo-provisioner block node install --help
```
