# Block Node Commands

Everything under `solo-provisioner block node …`. These commands install and run a Hedera
Block Node, including the Kubernetes cluster underneath it.

All of them need `sudo`.

> **Flags not listed on this page.** Every command here also accepts the
> [global flags](../reference/global-flags.md) — `--config`, `--output`, `--log-level`,
> `--force`, `--verbose`, `--non-interactive`.
>
> **`--profile`** is a persistent flag on `block`, so every subcommand below takes it. It
> selects the target network and with it the hardware floor and sizing defaults — see
> [Deployment profiles](../reference/deployment-profiles.md).

## What you will end up with `block node install`

```mermaid
flowchart TB
    H["Your Linux host"]
    subgraph K["Kubernetes (single node)"]
      direction LR
      C["CRI-O + Cilium<br/>MetalLB + solo-operator"]
      O["HelmCapsule<br/>(component: block-node)"]
      B["Block node pod"]
    end
    H --> K
    C --- O
    O --- B
```

`block node install` builds all of it except solo-operator, which `kube operator install`
adds first (see the prerequisite below).

> **Two ways to deploy.** By default solo-provisioner installs and upgrades the
> `block-node-server` chart itself, with Helm. The **operator-managed** path is
> experimental and off by default: pass the hidden `--experimental` flag, or set
> `SOLO_PROVISIONER_ENABLE_BLOCK_NODE_OPERATOR_MANAGED=1` (under `sudo`, use the flag,
> because `sudo` drops the environment; setting it to `0` disables the path and makes
> `--experimental` fail), to apply a **`HelmCapsule`** custom resource
> (component `block-node`) and let **solo-operator** install and reconcile the chart.
> The rest of this page describes that path. Without the opt-in, every command runs the
> direct Helm path and ignores the solo-operator notes below.
>
> A block node managed by solo-operator cannot be changed by the direct Helm path: without the
> opt-in, `install`, `upgrade`, `reconfigure`, `reset` and `uninstall` refuse it, because
> the operator would revert a Helm change.
>
> On the operator path, solo-provisioner still owns the host-level
> pieces — storage directories, PVs/PVCs, namespace, and the network plane — and
> renders the chart values, but the release itself is operator-managed. Every
> lifecycle command below drives that CR (apply, patch, or delete); the operator
> continuously reconciles the release to match it.
>
> This changes the meaning of a few flags — see the per-command notes. A block node
> installed by the direct Helm path (a Helm release, with no HelmCapsule) is a *legacy*
> release. The next `upgrade` or `reconfigure` with the opt-in adopts it
> in place: solo-provisioner creates the `HelmCapsule` for the existing release, and
> solo-operator takes it over with a `helm upgrade` — no reinstall, and the pod keeps
> its data. With `--reuse-values` (default) the capsule uses `valuesMode: ResetThenReuse`, so Helm
> keeps the values the release was running with. `install --force` also adopts it, but
> with a clean render (no value reuse). `reset` and `uninstall` work on a legacy release as is.
> A cluster set up by an older solo-provisioner has no solo-operator: run
> `kube operator install` before the first `upgrade` or `reconfigure`.

> **solo-operator is a prerequisite of the operator path.** With the opt-in, `block node install`, `upgrade` and `reconfigure`
> require the solo-operator
> (with the `HelmCapsule` CRD, operator v0.9.0+) already installed in the cluster — it
> is **not** installed by `kube cluster install`. Install it first with
> `sudo solo-provisioner kube operator install`. Each command fails fast with that
> guidance, before any network or storage change, if the operator (or its CRDs) is missing.
> On a host with no cluster, `install --experimental` refuses before any change: run
> `kube cluster install` and `kube operator install` first.
>
> **Co-locating with a consensus node.** A block node and a consensus node can share a
> namespace and Orbit. Use the same `--namespace` for both and set the consensus
> `--orbit-name` to that namespace (block node uses the namespace as its Orbit name).
> The Orbit is filled in cooperatively: whichever installs first creates it, and the
> other adds its own settings — so either install order works. Block node `uninstall`
> (and a failed `install`) leaves the Orbit, because it may be shared and an empty Orbit
> is harmless; the next install reuses it. The last consensus node `uninstall` deletes
> it only when no block node references it. To remove a leftover Orbit:
> `kubectl delete orbit <namespace>`.

## Lifecycle

```mermaid
stateDiagram-v2
    [*] --> Checked: block node check
    Checked --> Running: block node install
    Running --> Running: block node upgrade<br/>(new chart version)
    Running --> Running: block node reconfigure<br/>(same version, new settings)
    Running --> Running: block node reset<br/>(wipe data, keep release)
    Running --> [*]: block node uninstall
```

| Command | Chart version | Helm values | Data on disk | Turns features on/off |
|---|---|---|---|---|
| `check` | — | — | — | no (read-only) |
| `install` | you pick | you pick | created | yes |
| `upgrade` | **changes** | you pick | kept (unless `--with-reset` / `--purge-storage`) | no |
| `reconfigure` | unchanged | you pick | kept (unless `--with-reset` / `--purge-storage`) | yes |
| `reset` | unchanged | unchanged | **wiped** | no |
| `uninstall` | release removed | — | kept unless you ask | no |

The short version of the difference between the three middle rows:

- **Changing the chart version?** `upgrade`.
- **Changing settings on the same version?** `reconfigure`.
- **Just need empty storage?** `reset`.

---

## `check` — is this machine ready?

Read-only preflight. Run it before `install` to find problems early. If the deployed
block node is managed by solo-operator and `--experimental` is not set, it also warns
that the lifecycle commands need `--experimental`.

```bash
# Basic check
sudo solo-provisioner block node check --profile=mainnet

# Size the check for a specific plugin preset
sudo solo-provisioner block node check --profile=mainnet --plugin-preset=lfh

# Size it for an explicit plugin list
sudo solo-provisioner block node check --profile=mainnet \
  --plugins=com.hedera.block.suites.BlockStreamPublishing,com.hedera.block.suites.LocalFileSystemRecorder
```

It checks:

- CPU, memory and disk against the profile's hardware floor
- Required dependencies
- Network connectivity
- Storage availability
- The storage media backing each block-node storage path, warning when a path is
  not on local block storage (NFS, a FUSE object store, tmpfs/overlay, a local
  filesystem on a network block device, or a local filesystem on an iSCSI,
  Fibre Channel or NVMe over Fabrics LUN). The block node scans every stored
  block at startup, so non-local archive storage can push that scan past the
  liveness timeout. This is a warning only - it never fails the check.

The media check inspects the paths `install` would use: the storage flags
(`--base-path`, `--archive-path`, ...) if you pass them, otherwise the config
file, otherwise the defaults. Pass the same storage flags you will pass to
`install` so the check looks at the right mounts. On a machine with a deployed
block node it inspects the deployed paths.

The run summary lists the filesystem and mount point behind every storage path,
so the backing media is visible on a healthy machine too:

```text
  Storage media:
    live: ext4 over iSCSI on /mnt/lun0 (not local block storage)
    archive: fuse.s3fs on /mnt/s3 (not local block storage)
    log: xfs on /opt/hedera/blocknode
  Warnings:
    ! /mnt/lun0 (live) is on ext4 over iSCSI, not local block storage; the block node scans every stored block at startup and may exceed its liveness timeout
    ! /mnt/s3 (archive) is on fuse.s3fs, not local block storage; the block node scans every stored block at startup and may exceed its liveness timeout
```

A LUN reached over iSCSI, Fibre Channel or NVMe over Fabrics carries an ordinary
local filesystem on an ordinary `sd*` or `nvme*` device, so it is identified from
the fabric of the controller behind it, and the line names that fabric alongside
the filesystem (`ext4 over iSCSI`, `xfs over NVMe/TCP`). The same holds under
LVM or dm-crypt: the check walks down to the devices underneath, so an LVM
volume on a Ceph RBD, NBD or DRBD device reads `ext4 over Ceph RBD`.

The media check runs before the other checks, so a failed hardware check does
not hide its warning.

When the paths or the mount table cannot be read, the block says
`not determined: <reason> (see the log)` rather than going silent.

| Flag | What it does | Default |
|---|---|---|
| `--plugin-preset` | Preset to size hardware for: `lfh`, `rfh`, `custom` (legacy `tier1-lfh`/`tier1-rfh` accepted) | `""` |
| `--plugins` | Comma-separated plugin list. Overrides `--plugin-preset` | `""` |

---

## `install` — deploy a block node

Installs the Kubernetes cluster (if it is not there yet) and the block node on top of it.

```bash
# Smallest useful invocation
sudo solo-provisioner block node install --profile=local

# Production, with a config file and custom Helm values
sudo solo-provisioner block node install \
  --profile=mainnet \
  --config=/etc/solo-provisioner/config.yaml \
  --values=/etc/solo-provisioner/block-node-values.yaml

# Custom storage layout
sudo solo-provisioner block node install \
  --profile=mainnet \
  --base-path=/mnt/nvme \
  --live-size=50Gi \
  --archive-size=500Gi \
  --log-size=10Gi \
  --application-state-size=500Mi

# Pin the chart version and namespace
sudo solo-provisioner block node install \
  --profile=testnet \
  --chart-version=0.22.1 \
  --namespace=hedera-block
```

### Helm flags

| Flag | What it does |
|---|---|
| `--values`, `-f` | Custom Helm values file |
| `--chart-repo` | Helm chart repository URL |
| `--chart-version` | Pin a specific chart version |
| `--namespace` | Kubernetes namespace |
| `--release-name` | Helm release name |
| `--timeout` | Budget for the Helm install/upgrade as a Go duration (`10m`, `600s`, `1h`). Exceeding it rolls the operation back (`--atomic`). Default `5m0s` |

> These feed the `HelmCapsule` the operator reconciles: `--chart-repo` + `--chart-version`
> become its `chart.{repo,version}`, `--release-name` its release name, `--values` is
> rendered into `spec.values`, and `--timeout` is the operator's Helm budget.

#### Earliest managed block

solo-provisioner does not set `BLOCK_NODE_EARLIEST_MANAGED_BLOCK`, so the block node default
applies: the node manages every block from genesis. Blocks below the value are not the node's
job. It never asks the consensus node to resend a lost one, and after a restart it accepts a
block across a gap. If the live chain is below the value, a lost block stalls the stream.

Set it only when the node joins a running network and should not backfill, and set it just above
the current chain head. Do not set `"0"`: the block node docs say it breaks a genesis network.

```yaml
blockNode:
  config:
    BLOCK_NODE_EARLIEST_MANAGED_BLOCK: "44500000"
```

`upgrade` and `reconfigure` reuse the release's values, so a value already on the release stays
when `--values` leaves the key out. To remove it, run `reconfigure --no-reuse-values` with a
values file that does not set the key. That flag drops every value earlier `--values` files put
on the release, so the file must hold all of them:

```bash
kubectl get configmap -n <namespace> -o yaml | grep BLOCK_NODE_EARLIEST_MANAGED_BLOCK

sudo solo-provisioner block node reconfigure --profile=testnet --no-reuse-values \
  --values=/etc/solo-provisioner/block-node-values.yaml
```

### Storage flags

Set `--base-path` and the rest default under it, or set each path yourself.

| Storage | Path flag | Size flag | Available on |
|---|---|---|---|
| Live | `--live-path` | `--live-size` | all chart versions |
| Archive | `--archive-path` | `--archive-size` | all chart versions |
| Log | `--log-path` | `--log-size` | all chart versions |
| Verification | `--verification-path` | `--verification-size` | chart **< 0.37.0** |
| Application state | `--application-state-path` | `--application-state-size` | chart **>= 0.37.0** |
| Plugins | `--plugins-path` | `--plugins-size` | chart **>= 0.28.1** |

`--base-path` sets the parent directory for all of the above.

> **Verification and application state swap at chart 0.37.0.** Verification retires and
> application-state appears in the same cutover
> ([hiero-block-node#3025](https://github.com/hiero-ledger/hiero-block-node/pull/3025)).
> Passing the flag for the storage that is not active on your chart version is silently
> ignored, so it is safe to pass both.

### Plugin flags

| Flag | What it does |
|---|---|
| `--plugin-preset` | A chart profile name (`lfh`, `rfh`, and any other `plugin-profile-<name>` the chart ships), `custom`, or `none` to leave the chart default alone. Prompts if you omit it. Legacy `tier1-lfh`/`tier1-rfh` are accepted as aliases for `lfh`/`rfh` |
| `--plugins` | Comma-separated plugin list. Overrides `--plugin-preset` |
| `--plugins-size` | PV/PVC size for plugin storage (`5Gi`, `10Gi`) |
| `--plugins-path` | Path for plugin storage |

**How a preset resolves.** A preset name maps to the chart's own
`values-overrides/plugin-profile-<name>.yaml` — the list is not baked into solo-provisioner.
At deploy time it pulls the target chart and reads that profile's plugin set, so the list is
always correct for the chart version you install, and **any profile the chart ships is
selectable by name with no solo-provisioner release** (e.g. a future `--plugin-preset=all`
works as soon as the chart has `plugin-profile-all.yaml`). `tier1-lfh`/`tier1-rfh` resolve
to `lfh`/`rfh` for backward compatibility. Resolution precedence (first match wins):

1. `--plugins` — your explicit list is used verbatim. Names not in the chart's known set
   (`plugin-profile-all.yaml`) are logged as a warning to catch typos early, but still applied,
   so community plugins work.
2. a `--values` file that sets `plugins.names` — your file wins; no chart profile is read.
3. `--plugin-preset=<profile>` (including the default `lfh`) — read from the chart's
   `plugin-profile-<profile>.yaml`. An unknown profile fails with the list of profiles the
   chart actually ships.
4. `--plugin-preset=none` (or unset) with no `--values` names — weaver reads the chart's own
   `values.yaml` default and sets `plugins.names` to it, so the **version-correct** default is
   applied on install and on upgrade (rather than Helm `--reuse-values` keeping a stale list,
   which could miss a newly-required plugin and crash-loop the node).

Choosing `custom` interactively opens a free-text prompt where you type the plugin names
(comma- or space-separated); there is no enumerated picker, since community plugins are not
known to solo-provisioner. Non-interactively, pass `--plugins` (which implies `custom`).

> **facility-app-state.** Recent block-node charts do not start without the
> `facility-app-state` plugin (`No ApplicationStateFacility provided`). The `lfh` and
> `rfh` presets include it automatically because they are read from the chart (which
> is the source of truth for the exact version it became required). A custom `--plugins`
> list, or `plugins.names` in your `--values` file, must include it yourself.

### Retention flags

| Flag | What it does | Default |
|---|---|---|
| `--historic-retention` | Historic block retention threshold. `0` means unlimited | `0` |
| `--recent-retention` | Recent block retention threshold | `96000` |

### Service exposure

| Flag | What it does | Default |
|---|---|---|
| `--load-balancer-enabled` | Add the MetalLB address-pool annotation to the block node service. Set `false` where there is no MetalLB | `true` |

See [Block-node service exposure](../block-node-service-exposure.md) for how this interacts
with `service.type` and the chart's split topology.

---

## Networking: two independent switches

`block node install` can also set up the host's network state. There are **two separate
opt-in switches**, and neither is on by default:

```mermaid
flowchart TB
    subgraph HF["--firewall-enabled  (default: false)"]
        F1["inet weaver-host-firewall<br/>SSH/mgmt allowlist, ICMP policy,<br/>block list, in-cluster ports"]
    end
    subgraph TS["--traffic-shaping-enabled  (default: false)"]
        T1["inet weaver-workload-policy<br/>classify BN traffic into QoS classes"]
        T2["tc HTB hierarchy<br/>egress NIC + per-pod ingress veth"]
        T3["solo-provisioner-daemon<br/>reconciles sets from BN statusz"]
        T1 --- T2 --- T3
    end
```

- The two switches are **independent**. Turning one on says nothing about the other.
- Both decisions are **durable**: they are recorded in runtime state, and later `upgrade` and
  `reconfigure` runs honour them.
- `upgrade` never changes either one. To flip a switch after install, use
  [`reconfigure`](#reconfigure--change-settings-without-changing-the-version).

### Host firewall (`--firewall-enabled`)

Lays down the `inet weaver-host-firewall` nftables table — the host's own SSH/management
allowlist, ICMP policy, operator block list, and in-cluster host-service ports.

| Flag | What it does | Default |
|---|---|---|
| `--firewall-enabled` | Turn the host firewall on | `false` |
| `--mgmt-cidrs` | SSH/management allowlist CIDRs. **Empty skips the firewall entirely** | none |
| `--blocked-cidrs` | Operator block list, CIDRs and/or domain names. Dropped inbound, outbound and forwarded — including established connections | none |
| `--mgmt-ports` | Management TCP port(s). Comma-separated or repeated | `22` |
| `--pod-cidr` | Pod CIDR for the in-cluster host-service ports rule | auto-detected |
| `--in-cluster-ports` | In-cluster host-service ports | `6443,4244,7472,10250` |

Worth knowing:

- **An empty `--mgmt-cidrs` skips the firewall.** That is deliberate — a default-drop policy
  with an empty allowlist would lock you out of SSH.
- **`--blocked-cidrs` needs `--firewall-enabled`.** Both live on the same table, rendered by
  the same step.
- **`--blocked-cidrs` is not `bn-restricted`.** The block list is a plain deny list, dropped
  before every other rule, and is yours for its whole lifetime. `bn-restricted` lives on the
  workload plane and is managed automatically by the daemon.
- **A domain name in the block list must resolve.** `--mgmt-cidrs` and `--blocked-cidrs` both
  take names, but an unresolvable one is refused on every path in the block list rather than
  warned about — losing an entry there stops denying a host instead of stopping admitting one.
  See [Domain names in address lists](network/firewall.md#domain-names-in-address-lists).
- **node-exporter's port 9100 is not in the in-cluster defaults.** If the host runs
  `alloy cluster install`, add it to `--in-cluster-ports` or run `sudo solo-provisioner network firewall add --in-cluster-port 9100`.
  A new table without it prints that command.
- **Hand edits are reported.** `install`, `reconfigure` and `upgrade` warn when the live
  firewall differs from its config. See [Out-of-band changes](#out-of-band-changes).

Full command surface: [Network commands](network/) — [firewall](network/firewall.md), [policy](network/policy.md), [shape](network/shape.md).

### Traffic shaping (`--traffic-shaping-enabled`)

One switch creates all three parts — workload policy plane, tc HTB shaping, and the daemon.
There is no separate daemon prompt or flag.

| Flag | What it does | Default |
|---|---|---|
| `--traffic-shaping-enabled` | Turn on the policy plane + tc shaping + daemon | `false` |
| `--egress-interface` | Physical NIC for the egress HTB hierarchy (`eth0`). Auto-detected from the default route | auto |
| `--link-rate` | NIC line rate (`1gbit`, `100mbit`), or `auto` to detect and store the link speed at install time | auto-detect at each boot |
| `--shape` | Per-class override, repeatable: `--shape <class>=rate=<r>,ceil=<c>,prio=<p>` | profile defaults |

```bash
sudo solo-provisioner block node install \
  --profile=mainnet \
  --traffic-shaping-enabled \
  --egress-interface=eth0 \
  --link-rate=1gbit \
  --shape publisher=rate=800mbit,ceil=1gbit,prio=0
```

What install sets up for you:

- **Seven BN policies**, created idempotently on the `inet weaver-workload-policy` plane:
  `bn-publisher`, `bn-subscriber-in`, `bn-partner-out`, `bn-public-out`, `bn-health`,
  `bn-restricted`, `bn-backfill`. The rendered `.nft` is persisted for boot replay.
- **The publish port restricted to known publishers.** `bn-publisher` drops every source
  outside its membership set on the publish port, so only publishers listed in the block
  node's `known-publishers.json` can stream blocks. The port is read from the chart values
  (`blockNode.ports.publisher`, else `service.port`, else `40840`). An upgrade or reconfigure
  that reuses the release's values also keeps a `blockNode.ports.publisher` the release already
  has when `--values` leaves it out. Until the daemon reports a
  publisher the port is closed to everyone, and install warns about it. On a block node that
  serves every facility on one port, subscribers, block-access and server-status clients are
  restricted to the same sources; set `blockNode.ports.publisher` to give the publisher its
  own port.
- **Both tc shapes** — the egress NIC hierarchy and the per-pod ingress hierarchy — using the
  default per-class budgets, so the daemon can attach ingress shaping on the next pod create
  with no manual step. Ingress bandwidth defaults to the egress `--link-rate`.
- **The daemon**, installed and provisioned for this namespace. If it is already running, it
  is restarted with the new `daemon.yaml`. Either way the command fails if the daemon then runs
  without its block-node component, for example because that component's kubeconfig file is
  missing or unreadable, or if it does not return a readable `/status`. If systemd does not say
  whether the daemon is running, it is left alone and the command prints a warning with the
  `daemon service install` command to run.

Two details that surprise people:

- **No set starts with members.** Every set's membership, `bn-restricted` included, is
  reconciled at runtime by the daemon from the block node's statusz. There is no install-time
  flag to seed one.
- **`bn-health` is not a classifier.** It drops the block node's health/statusz port on the
  forward path from every source. The kubelet and the provisioner both reach the pod without
  crossing that hook, so nothing needs allowlisting and the port is unreachable from off-node.

Re-running install never clobbers set membership you applied by hand or per-class shape
values you tuned. `--force` re-renders the static rules.

Class budgets and the `network shape` commands: [`network shape`](network/shape.md).

### Daemon flags

| Flag | What it does | Default |
|---|---|---|
| `--daemon-bin` | Path to a pre-built `solo-provisioner-daemon` to install as-is. Highest precedence | none |
| `--daemon-version` | Version to download when the daemon is installed. Ignored if `--daemon-bin` is set | this CLI's version |
| `--statusz-base-url` | Explicit `http(s)` base URL for the BN statusz endpoint, e.g. for a port-forward | discovered from the pod |
| `--statusz-poll-interval` | How often the monitor polls statusz, as a Go duration (`5s`, `30s`) | `5s` |

The daemon binary is resolved in this order:

1. `--daemon-bin`
2. `SOLO_PROVISIONER_DAEMON_BIN`
3. A daemon already installed in the weaver bin directory
4. Download from the infrastructure catalog at `--daemon-version`

If every source comes up empty, the command fails with a hint listing the ways to supply a
binary. It never prompts for a path. When systemd does not report the daemon's state, that
check waits until the block node is installed: if systemd still does not answer, nothing is
installed; if it reports the daemon stopped, the command fails with the same hint.

> **Locally-built CLIs** carry version `0.0.0`, which has no release to download. That is
> fine: `sudo solo-provisioner install` copies the co-built daemon from the same `bin/`
> directory, so `task build` followed by a self-install leaves a matching daemon in place.

### Both planes are dual-stack

- v4 and v6 sets are always rendered on both `inet weaver-host-firewall` and
  `inet weaver-workload-policy`.
- `--mgmt-cidrs`, `--blocked-cidrs`, `--pod-cidr` and `network policy --cidrs` accept mixed
  IPv4/IPv6 lists. Each entry is routed to the matching family's set.
- The host firewall's default-drop input chain admits the ICMPv6 traffic IPv6 cannot live
  without: Neighbor Discovery (NS/NA/RS/RA, hop-limit-255 guarded), MLD, and `packet-too-big`
  (the IPv6 PMTUD signal).
- **Auto-detection only finds the v4 pod CIDR.** For IPv6 workload classification, pass the v6
  pod CIDR explicitly.

---

## `upgrade` — move to a new chart version

```bash
# New values file
sudo solo-provisioner block node upgrade --profile=mainnet --values=/path/to/new-values.yaml

# New chart version
sudo solo-provisioner block node upgrade --profile=mainnet --chart-version=0.23.0

# New values, ignoring whatever the previous release had
sudo solo-provisioner block node upgrade --profile=mainnet \
  --values=/path/to/values.yaml --no-reuse-values

# Upgrade and wipe storage in one go
sudo solo-provisioner block node upgrade --profile=mainnet \
  --chart-version=0.24.0 --with-reset

# Wipe storage and leave the node stopped
sudo solo-provisioner block node upgrade --profile=mainnet \
  --chart-version=0.24.0 --with-reset --no-scale-up

# Move to new storage paths and a new version in one pass
sudo solo-provisioner block node upgrade --profile=mainnet \
  --chart-version=0.24.0 --base-path=/new/path --purge-storage
```

| Flag | What it does | Default |
|---|---|---|
| `--no-reuse-values` | Do not reuse the previous release's values | `false` |
| `--with-reset` | Wipe block node data directories. PVs and PVCs are kept | `false` |
| `--purge-storage` | Delete PVs and PVCs as well as wiping data, then recreate them at the requested paths. Implies `--with-reset` | `false` |
| `--no-scale-up` | Leave the StatefulSet at 0 replicas when the upgrade completes instead of scaling it back up | `false` |
| `--timeout` | Helm operation budget as a Go duration. Rolls back on overrun | `5m0s` |

> **Upgrade never flips a feature switch.** It does not expose `--firewall-enabled` or
> `--traffic-shaping-enabled` and never prompts for them. A version bump is routine, so it
> reads the install decision and re-asserts the matching network state create-if-missing.
> To change what is enabled, use `reconfigure`.
>
> One exception: on a node installed before solo-provisioner v0.25.0 that never chose traffic
> shaping, upgrade removes any traffic shaping an earlier upgrade turned on, and logs a warning.
> To keep it, run `reconfigure --traffic-shaping-enabled` afterwards.

> **Operator-driven (and legacy handling).** Upgrade patches the block node's
> `HelmCapsule` with the new chart version and rendered values and waits for
> solo-operator to reconcile the release — there is no direct `helm upgrade`.
> `--reuse-values` (default) sets the capsule's `valuesMode: ResetThenReuse`, so Helm merges your
> rendered values over the release's current values and operator-set values weaver does
> not render are preserved; `--no-reuse-values` uses `Reset` and applies only the
> freshly-rendered values. An upgrade that adds storage always uses `Reset` and first
> orphan-deletes the StatefulSet, as the direct-Helm path does. The capsule is applied with `atomic` and `maxAttempts: 1`: one
> attempt, rolled back on failure, never retried by the operator. If it fails,
> solo-provisioner restores the previous spec. After a storage migration the restore forces a
> Helm run to recreate the StatefulSet, checks that it exists, and then deletes the PV/PVCs
> the migration created. `--timeout` is the operator's Helm budget; solo-provisioner waits up
> to twice that, plus a minute, to cover the rollback, and does not restore while the operator
> is still applying the change. `--timeout` also bounds the wait for the pod to become ready
> afterwards (at least 5m). The capsule always
> sets `replicaCount: 1`, so a `0` reused from an older `--no-scale-up` never stops the node.
> After the capsule is ready solo-provisioner scales the StatefulSet to 1 replica itself
> (solo-operator skips an unchanged release, so a node left stopped would otherwise stay down),
> and `--no-scale-up` scales it to 0 afterwards. solo-operator does not watch the
> StatefulSet, so it does not revert either scale. A **legacy**
> (pre-operator, direct-Helm) release is **adopted** in place: the `HelmCapsule` is
> created for the existing release and solo-operator upgrades it in place (with
> `--reuse-values`, Helm keeps the release's own values, as `helm get values` shows them). Upgrade
> and reconfigure check that solo-operator is installed and running first.

---

## `reconfigure` — change settings without changing the version

Re-applies configuration to a running block node on its current chart version. This is the
only command that can turn the firewall or traffic shaping on or off after install.

```bash
# New values
sudo solo-provisioner block node reconfigure --profile=mainnet --values=/path/to/updated-values.yaml

# Skip the pod rollout-restart
sudo solo-provisioner block node reconfigure --profile=mainnet \
  --values=/path/to/values.yaml --no-restart

# Turn on traffic shaping for a node installed without it
sudo solo-provisioner block node reconfigure --profile=mainnet --traffic-shaping-enabled=true

# Tear down a host firewall that was previously enabled
sudo solo-provisioner block node reconfigure --profile=mainnet --firewall-enabled=false

# Re-apply configuration but leave the node stopped
sudo solo-provisioner block node reconfigure --profile=mainnet \
  --values=/path/to/values.yaml --no-scale-up

# Point the daemon at a port-forwarded BN and slow its polling
sudo solo-provisioner block node reconfigure --profile=mainnet \
  --statusz-base-url=http://127.0.0.1:8080 --statusz-poll-interval=10s
```

| Flag | What it does | Default |
|---|---|---|
| `--no-reuse-values` | Do not reuse the previous release's values | `false` |
| `--no-restart` | Skip the rollout-restart of the block node pod | `false` |
| `--with-reset` | Wipe data directories. PVs and PVCs are kept | `false` |
| `--purge-storage` | Delete PVs and PVCs as well as wiping data. Implies `--with-reset` | `false` |
| `--no-scale-up` | Leave the StatefulSet at 0 replicas when the reconfigure completes, and skip the rollout-restart | `false` |
| `--firewall-enabled` | Turn the host firewall on or off. Same sub-flags as `install` | current state |
| `--traffic-shaping-enabled` | Turn the traffic-shaping bundle on or off. Same sub-flags as `install` | persisted state |
| `--statusz-base-url` | Override the statusz endpoint. Omitting it preserves what is on disk | preserved |
| `--statusz-poll-interval` | Change the poll cadence. Omitting it preserves what is on disk | preserved |

> **Operator-driven, and how the pod picks up config.** Reconfigure patches the
> `HelmCapsule` with the re-rendered values; solo-operator reconciles the release.
> The `block-node-server` chart has no checksum/config annotation, so a ConfigMap-only
> change would not restart the pod on its own — solo-provisioner injects an
> `operator.solo.hiero.org/config-hash` pod annotation (a hash of the effective
> values) so the pod **rolls when the config changes**. When the change does not roll
> the pod (or nothing changed), reconfigure restarts it, as on the direct Helm path.
> `--no-restart` preserves the deployed config-hash and skips that restart, so the pod
> is **not** rolled (the new config still lands in the ConfigMap and takes effect on
> the next restart). `--reuse-values` behaves as on `upgrade`. A **legacy**
> (pre-operator) release is **adopted** in place, as on `upgrade`.

> **Changing the Service shape.** Normal install/upgrade/reconfigure keep the Service
> type stable, so they are not affected by the Cilium reconciler bug (#619). If you
> deliberately change the Service **shape** through `reconfigure --values` (for example
> toggling `loadBalancer.enabled`, which flips the main Service between `ClusterIP` and
> `LoadBalancer`), Cilium can drop the `spec.type` transition and blackhole the external
> IP. solo-provisioner detects the shape change and **restarts the Cilium DaemonSet
> automatically** so the LoadBalancer entry is rebuilt (the agent restart is safe —
> established connections survive); the reachability probe is the backstop. If that
> restart ever fails, the remedy is `kubectl rollout restart ds/cilium -n kube-system`.

### How the two switches are seeded

A reconfigure that does not pass the flag never changes what is enabled.

| Switch | Seeded from |
|---|---|
| `--firewall-enabled` | The firewall's **current on-host state**. A live `inet weaver-host-firewall` table always seeds **enabled**, even one you created by hand with `network firewall create`. If the record says disabled, every run also warns about it ([Out-of-band changes](#out-of-band-changes)) |
| `--traffic-shaping-enabled` | The **persisted install decision** |

Teardown only happens on an explicit toggle — passing `=false`, or answering **No** to the
prompt for a feature that is currently on:

- Turning the firewall off removes the `inet weaver-host-firewall` table.
- Turning traffic shaping off removes every `bn-*` policy, the tc egress shaping, and the
  daemon's block-node monitor. It does **not** uninstall the shared daemon service, so a
  co-located component (consensus-node monitoring, say) keeps running.
- Turning traffic shaping on activates the daemon, same as `install`.

> **Changing a storage path needs `--purge-storage`.** A local PV's `hostPath.path` is
> immutable, so the PV/PVCs must be deleted and recreated at the new paths. A path change
> passed to `reconfigure`, `upgrade` or `reset` without it is rejected with a clear error,
> whether or not `--with-reset` is also set.

> **Changing the chart or the version needs `upgrade`.** Neither has a flag here, but a
> `--config` file naming a `blockNode.version` or `blockNode.chart` other than the
> deployed one is rejected rather than applied — `reconfigure` re-applies values at the
> running chart and version and checks neither move for safety. `--force` does not skip
> these; use [`upgrade`](#upgrade--move-to-a-new-chart-version), which enforces
> no-downgrade and warns on a chart switch.
>
> **Changing a volume size needs `--purge-storage`.** A `blockNode.storage.*Size` other
> than the deployed one is rejected too, on `reset` and `upgrade` as well as here:
> resizing means deleting and recreating the PersistentVolume, which only
> `--purge-storage` does.

---

## `reset` — wipe storage, keep the release

```bash
sudo solo-provisioner block node reset --profile=mainnet

# Wipe storage and leave the node stopped
sudo solo-provisioner block node reset --profile=mainnet --no-scale-up

# Re-lay the PV/PVC topology at new paths, same version, no chart upgrade
sudo solo-provisioner block node reset --profile=mainnet \
  --base-path=/new/path --purge-storage
```

| Flag | What it does | Default |
|---|---|---|
| `--purge-storage` | Delete the PVs and PVCs after step 3 and recreate them at the requested paths before step 4 | `false` |
| `--no-scale-up` | Stop after step 3, leaving the StatefulSet at 0 replicas once the storage is cleared | `false` |

What happens, in order:

1. Scale the block node down to 0 replicas.
2. Wait for the pods to terminate.
3. Clear every storage directory — archive, live, log, plus whichever optional storages your
   chart version has (verification below 0.37.0, application-state from 0.37.0, plugins from
   0.28.1).
4. Scale back up to 1 replica.
5. Wait for the pod to become ready.

> **How scaling works.** Steps 1 and 4 scale the StatefulSet directly, for an
> operator-managed node as well as a direct-Helm one. The `HelmCapsule` is left
> untouched: the `block-node-server` chart ignores `replicaCount: 0`, and solo-operator
> does not watch the StatefulSet, so it does not revert the scale. Reset changes neither
> the chart version nor the rendered config — only the replica count.

> **This deletes all block data.** There is no undo. Think twice on `mainnet`.

To reset and change version at the same time, use `upgrade --with-reset` instead.

### Moving to new storage paths

`--purge-storage` deletes the PVs and PVCs once the deployed directories are cleared and
recreates them at the paths you pass, between steps 3 and 4. It is the only way to move a
block node's storage without a chart upgrade — the release's chart and values stay exactly
as deployed.

```bash
sudo solo-provisioner block node reset --profile=mainnet \
  --base-path=/new/path --purge-storage
```

The directories that get cleared are always the **deployed** ones, so the data you are
replacing is removed rather than orphaned. `--purge-storage` also implies the data wipe, so
there is nothing to keep: use `uninstall --purge-storage` if you want the volumes gone for
good, and `reconfigure --purge-storage` if the same move should also re-apply chart values.

### Leaving the node stopped

`--no-scale-up` ends the command with the StatefulSet at 0 replicas, so you can
inspect or seed the empty storage tree before the node starts writing to it again.

Bring the node back up with any of:

```bash
kubectl scale statefulset <name> -n <namespace> --replicas=1
sudo solo-provisioner block node reconfigure --profile=mainnet
sudo solo-provisioner block node upgrade --profile=mainnet --chart-version=<next>
```

> **Do not use `reset` to restart the node.** It clears the storage directories before
> scaling up, so anything you staged during the stop is discarded.

The flag is one-shot — nothing is recorded on disk. The next `reconfigure` or `upgrade`
starts the node again unless you pass `--no-scale-up` to that command too.

> **Only `reset` keeps the pod down for the whole operation.** `reconfigure` and
> `upgrade` run `helm upgrade` with `--wait`, so on those two the pod starts and becomes
> ready before the scale-down lands. If the node must never touch the wiped directories,
> use `reset --no-scale-up`.

---

## `uninstall` — remove the block node

Three variants, depending on what you want to keep:

| Command | Helm release | Data on disk | PV/PVC objects |
|---|---|---|---|
| `block node uninstall` | removed | kept | kept |
| `block node uninstall --with-reset` | removed | **wiped** | kept |
| `block node uninstall --purge-storage` | removed | **wiped** | **deleted** |

```bash
# Keep everything on disk for a future re-install
sudo solo-provisioner block node uninstall --profile=mainnet

# Start fresh on disk, keep the PV/PVC topology
sudo solo-provisioner block node uninstall --profile=mainnet --with-reset

# Full cleanup
sudo solo-provisioner block node uninstall --profile=mainnet --purge-storage
```

Which one to pick:

- **Re-installing against the same data?** Plain `uninstall`.
- **Want a clean disk but the same PV layout?** `--with-reset`.
- **Done with this node?** `--purge-storage`. This is the only targeted way to remove the
  block-node PVs without tearing down the whole cluster with `kube cluster uninstall`.

> **Works for both deployment models.** For an operator-managed node, `uninstall`
> deletes the `HelmCapsule` and solo-operator removes the Helm release; for a legacy
> (pre-operator, direct-Helm) node it runs a Helm uninstall directly. In both cases the
> release/workload is removed but the PVs/PVCs and on-disk data are **kept** unless you
> pass `--with-reset` or `--purge-storage`. A legacy node does not need an uninstall to
> move under the operator — `upgrade` or `reconfigure` adopts it in place.

---

## `reconcile-shaper` — sync policy sets from statusz

Reads the block node's statusz endpoints and rewrites the workload policy sets whose
membership changed. The daemon runs this for you; run it by hand to debug. It works the
same whether or not the block node is managed by solo-operator; `--experimental` changes nothing.

```bash
# Dry run — print the desired membership, touch nothing. No privilege needed.
solo-provisioner block node reconcile-shaper --statusz-url=http://10.0.0.5:8080 --check

# Apply — read live nft, diff, rewrite what changed. Needs root.
sudo solo-provisioner block node reconcile-shaper --statusz-url=http://10.0.0.5:8080

# Machine-readable
sudo solo-provisioner block node reconcile-shaper --statusz-url=http://10.0.0.5:8080 --output=json
```

| Flag | What it does | Default |
|---|---|---|
| `--statusz-url` | Base URL of the block node's statusz endpoints. **Required** | — |
| `--check` | Print the desired-membership digest only. Reads and writes no nft state | `false` |

### What it reconciles

Two different things, from two different parts of statusz:

**Set membership** — which addresses are in a policy's `@<name>` set:

| statusz direction + category | Policy set | Key |
|---|---|---|
| inbound publisher | `bn-publisher` | address |
| inbound partner | `bn-partner-out` | address |
| inbound restricted | `bn-restricted` | address |
| outbound partner | `bn-backfill` | compound `address . port` |

**Listener ports** — which ports feed a policy's `<name>_ports` match:

| statusz category | Ports set(s) |
|---|---|
| partner | `bn-partner-out` |
| public | `bn-subscriber-in`, `bn-public-out` |

Not touched by the reconciler: the public category has no membership binding (its policies
match any source), `bn-health` has no binding at all — its match key is a static port
list, not membership — and `bn-publisher`'s port is pinned from the chart values at install,
so it guards the publish port even before any publisher is reported.

### What it reports

Every owned set lands in exactly one of `applied`, `skipped` and `unchanged`. `cleared` is
not a fourth bucket — it is the subset of `applied` that went to empty.

```
applied:   bn-publisher, bn-restricted
skipped:   (none)
unchanged: bn-backfill, bn-partner-out, bn-partner-out_ports, bn-public-out_ports, bn-subscriber-in_ports
cleared:   bn-restricted
digest:    3f9a…
```

| Line | Meaning |
|---|---|
| `applied` | Differed from statusz, rewritten |
| `skipped` | Differed, but an operator command held the apply lock — still out of sync |
| `unchanged` | Not rewritten: already in the desired state, or withheld because its statusz call reported nothing |
| `cleared` | The `applied` sets that went to empty: statusz reported no usable endpoint for them this tick |

The three inbound sets and all four `_ports` sets ride on `/statusz/inbound`, `bn-backfill` on
`/statusz/outbound` — see
[what an empty statusz response does](network/policy.md#what-an-empty-statusz-response-does).

On a daemon tick a clear is logged at `WARN`:

```bash
journalctl -u solo-provisioner-daemon -g TrafficShaperMembershipCleared
```

`--check --output json` reports the desired state and writes nothing: `desired-digest`,
`desired` (elements per policy), `desired-ports`, and `withheld`, the owned policies whose
statusz call reported nothing. Apply leaves a withheld set as it is, and empties a policy whose
`desired` list is empty. The daemon logs these counts on every tick; see
[Monitoring the traffic shaper](../traffic-shaper-monitoring.md#the-tick-line).

> **Privilege:** `--check` needs none. The apply path reads and writes live
> `inet weaver-workload-policy` sets and must run as root. The daemon invokes it via sudo.

---

## `tc-attach` — attach ingress shaping to a pod veth

Installs the ingress HTB hierarchy (classes `1:10` / `1:20` / `1:30`, default
`reserve-ingress`, `fq_codel` leaves, no tc filters) on a block node pod's host-side veth,
using the per-class ingress budgets recorded by `network shape`.

The daemon's pod-lifecycle watcher runs this on every block node pod create, passing the veth
it resolved. Run it by hand only to debug.

```bash
# Attach
sudo solo-provisioner block node tc-attach --veth lxc1a2b3c

# Detach (best-effort; the kernel also removes it when the pod's veth disappears)
sudo solo-provisioner block node tc-attach --veth lxc1a2b3c --detach
```

| Flag | What it does | Default |
|---|---|---|
| `--veth` | Host-side veth interface, e.g. `lxc1a2b3c`. **Required** | — |
| `--detach` | Tear the hierarchy down instead of installing it | `false` |

> **Privilege:** always root — it mutates live kernel tc state. Unlike `reconcile-shaper`
> there is no unprivileged `--check` mode. It needs the ingress shape to have been recorded
> first, which `block node install` does via `network shape`.

Find a pod's veth with `ip link` or `tc qdisc show`.

---

## Out-of-band changes

`install`, `reconfigure` and `upgrade` check the components they manage for changes made
outside solo-provisioner before they run, and list them as warnings. The run then goes ahead.
For the host firewall, one more line points to the repair steps and warns that any change to
the table drops entries that are only live. What is compared and how to repair it is in
[network firewall](network/firewall.md#changes-made-outside-solo-provisioner-are-reported).

| Command | Host firewall read | What the run then does with the firewall |
|---|---|---|
| `install` | Yes, once the host has a state file | Creates the table if the firewall is enabled and it is missing; keeps an existing table as it is |
| `reconfigure` | Yes, once the host has a state file | Re-renders the table from the resolved settings, or removes it when they resolve to disabled. The settings hold IPv4 addresses, single ports and one pod CIDR, so IPv6 addresses, port ranges and a second pod CIDR in the management, blocked and in-cluster sets are dropped |
| `upgrade` | Yes, once the host has a state file | As `install` |
| `reset`, `uninstall` | No | Nothing |

The warning describes the host as the run found it. With traffic shaping on, `install` and
`upgrade` can restart the nft unit, which reloads the table from its rendered file, so a raw
`nft` edit does not survive the run even where the table is otherwise kept.

## See also

- [Network commands](network/) — the firewall, policy and shape commands in full
- [Daemon service](README.md#daemon-service) — installing and checking the daemon
- [Workflows](../workflows.md) — end-to-end deploy, upgrade and teardown recipes
- [Traffic shaper internals](../dev/traffic-shaper.md) — design notes for developers
