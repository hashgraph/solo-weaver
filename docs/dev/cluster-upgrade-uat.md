# Cluster upgrade UAT

Scenarios that check `kube cluster upgrade` on real VMs, starting from a cluster that an older release
installed. Each scenario is a script in `test/uat/cluster-upgrade/` that prints one `PASS` or `FAIL` line
per check, ends with `FAILS=<n>`, and keeps every command's output in `/tmp/uat/<label>.log`. How the plan
is built and what each step does is in [cluster-upgrade.md](cluster-upgrade.md).

## The starting cluster

`setup.sh` builds it on a fresh VM:

- `full`: v0.35.0 installs the cluster, a block node (chart 0.26.0), ESO and Alloy. Then this build
  self-installs, runs once (its startup migrations) and runs `alloy cluster install` again, which records the
  cluster. An ExternalSecret over a fake store checks ESO through the walk.
- `bare`: v0.35.0 installs the cluster only.

v0.35.0 installs Kubernetes 1.33.4, cri-o 1.33.4 and Cilium 1.18.1. From a `full` cluster the plan has 11
steps:

| Kind | Steps |
|---|---|
| Structural | node-exporter 4.5.19 -> 4.59.0 (chart replacement), ESO 0.20.2 -> 2.13.0 |
| Cilium | 1.18.1 -> 1.18.16 -> 1.19.10, and later 1.19.10 -> 1.20.2 |
| Kubernetes | 1.33.4 -> 1.33.13 (patch), -> 1.34.13, -> 1.35.10, -> 1.36.5 |
| Charts | MetalLB 0.15.2 -> 0.16.1 (needed by 1.36); the refresh: Alloy 1.4.0 -> 1.13.1, metrics-server 3.13.0 -> 3.14.0, prometheus-operator-crds 24.0.1 -> 32.0.1 |

Alloy refuses remotes that do not answer, so the scripts run stand-in Prometheus and Loki endpoints on the
node (ports 9090 and 3100).

## Running a scenario

Inside a VM that has the repository at `/mnt/solo-weaver`:

```bash
mkdir -p /tmp/uat
cp <the v0.35.0 binary> /tmp/uat/v035
cp <the build under test> /tmp/uat/sp
bash /mnt/solo-weaver/test/uat/cluster-upgrade/setup.sh full
SCENARIO=D1 bash /mnt/solo-weaver/test/uat/cluster-upgrade/group-d.sh
```

Use a fresh VM for each scenario: most of them leave the cluster changed. Scenarios that share a VM say so.

### Several VMs at once on a Mac

- **Clone the golden image, not a VM with a cluster.** A cluster's certificates and etcd are bound to the
  node IP, and a clone gets a new IP. Run `setup.sh` on each clone.
- **Give each clone its own MAC.** A clone keeps the golden's MAC, so two running clones fight over one DHCP
  lease. UTM's AppleScript `update configuration` changes it while UTM runs; an edit to `config.plist` is
  lost while UTM is open.
- **De-conflict DHCP.** The clones also share a DHCP client ID. `scripts/network/provision-peers.sh`
  switches dhcpcd to a client ID from the MAC, installs the SSH key and checks passwordless sudo.
- **Size.** Three or four clones (3 vCPU, 4 GiB each) run side by side on a 64 GB Mac.
- **Keep the Mac awake** (`caffeinate -is`). Idle sleep pauses the VMs, and the measured step times then
  include the pause.

## A. The main path

`group-a.sh` on a `full` cluster, about 2.5 hours. A probe connects to the block node service and asks the
API server `/readyz` once a second, and the script compares the block node container's start time before and
after each step. It prints, per step: how long it took, the seconds the block node service and the API
server did not answer (total and longest gap), and whether the block node container restarted. The probe
runs its own copy of kubectl: a running binary cannot be replaced, and a Kubernetes step replaces the
sandbox kubectl.

| ID | What it does | Expected |
|---|---|---|
| A1 | `--plan`, also while another process holds the cluster lock | 11 steps, `target: Kubernetes 1.36.5, Cilium 1.20.2`; the plan takes no lock |
| A2 | `--dry-run` | The next step and its checks; the releases, the kubelet and the action history are unchanged |
| A3 | One step per run, through the first minor Kubernetes step | Each run applies one step, adds one `succeeded` entry, records the kubelet the node runs, and leaves the node schedulable and the block node serving. node-exporter ends on the community chart; ESO on 2.13.0 with the ExternalSecret still syncing |
| A4 | The patch step (1.33.4 -> 1.33.13), checked within A3 | The block node container does not restart. cri-o's previous config files are in `sandbox/backup/cri-o-before-<version>`, with no binaries, and a warning says so |
| A3 (minor) | 1.33.13 -> 1.34.13 | The block node container restarts: cri-o removes every pod when it starts on a new minor. The node runs cri-o 1.34 |
| A5 | `--all --to 1.35` | Stops at Kubernetes 1.35.10 (`walked`), one entry per step; the next step is the MetalLB step 1.36 needs |
| A6 | `--all` | Walks the rest; `The cluster is at the target (Kubernetes 1.36.5, Cilium 1.20.2)` |
| A7 | A run at the target, then `--output json` | `Nothing to do`, no new entry; the last JSON object is `{"type": "upgrade", "outcome": "at-target", ...}` |
| A8 | The final state | Kubernetes 1.36.5 on cri-o 1.36.7; the eight charts at their targets; `system.yaml` records kubeadm, kubelet and kubectl 1.36.5 and cri-o 1.36.7, and kubeadm on disk says the same; `cluster.yaml` records every release `deployed` at its target; the ExternalSecret syncs a new value; the block node serves |

## B. Starting points

`group-b.sh`, `SCENARIO=multi|B1|B4|B5`.

| ID | Start | What it does | Expected |
|---|---|---|---|
| B2 | `full` (`multi`, first) | Removes the Bitnami node-exporter release by hand, as a swap stopped after its uninstall would | The plan finishes the swap from the recorded version; one run puts the community chart in place |
| B6 | `full` (`multi`, second) | Breaks the metrics-server release (`helm upgrade` with an image that does not exist) | `--plan` is blocked with `release-not-deployed`; an apply is refused and records nothing; after `helm rollback` the plan is clear |
| B3 | `full` (`multi`, third) | Cordons the node by hand, then runs the patch Kubernetes step | The step works; the node is still cordoned afterwards and carries no upgrade cordon mark |
| B1 | `bare` | `--plan`, then `--all` | No step for a chart the cluster does not run; the walk reaches 1.36.5 and installs no chart |
| B4 | `full` | `--all --to 1.34`, the same run again, then `--all` | Stops at 1.34.13; the second run changes nothing; the last run continues to 1.36.5 |
| B5 | v0.24 installs the cluster, then this build | `--plan` and `--dry-run` | v0.24 also installs Kubernetes 1.33.4 and Cilium 1.18.1, so the plan is made, starting with the Cilium patch step; a dry run records nothing |

## C. The gate, the lock and refused input

`group-c.sh` on a `full` cluster, one VM. Only C4 changes the cluster, and it runs last.

| ID | What it does | Expected |
|---|---|---|
| C1 | `--plan` without an opt-in; with `SOLO_PROVISIONER_ENABLE_KUBE_CLUSTER_UPGRADE=1`; with the variable set to `0` and `--experimental` | Refused, naming the variable; allowed; refused (the variable wins) |
| C5 | `--rollback-on-error`, `--continue-on-error`; `--plan`, `--dry-run` and `--all` combined; `--to 1.40` | Each is refused |
| C2 | A run while another process holds the cluster lock | Refused at once, naming the holder's pid |
| C6 | The API server stopped (its static pod manifest moved away) | `--plan` is blocked with `not-observed` and reads nothing else; an apply is refused |
| C4 | `--output json` on a terminal (under `script`) without `--force`; a run with `--non-interactive` and no `--force` | The first is refused and asks for `--force`; the second applies one step without asking |

C3 and C7 need a terminal: they are in [Scenarios on a terminal](#scenarios-on-a-terminal).

## D. A step fails

`group-d.sh`, `SCENARIO=D1|D2|D4|D5|D6|D7|D8`, each on its own `full` cluster. Each scenario causes the
failure from outside the provisioner, checks what is left, removes the cause and checks that a re-run
recovers. After a failed Kubernetes step the node must be schedulable with no upgrade cordon mark, cri-o and
the kubelet active, the API server answering, the block node serving, and `system.yaml`'s kubeadm matching
the binary on disk.

| ID | Step | How the failure is caused | Expected |
|---|---|---|---|
| D1 | Kubernetes | `dl.k8s.io` points to 127.0.0.1, so the target binaries cannot be downloaded | The step fails before it changes anything: the releases, the kubelet and kubeadm are untouched. After the host is reachable again a re-run reaches 1.33.13 |
| D2 | Kubernetes | `kubeadm-config` gets an invalid `kubernetesVersion` | `kubeadm upgrade apply` fails and the error names kubeadm; the node keeps 1.33.4 and is never cordoned. With the ConfigMap restored a re-run reaches 1.33.13 |
| D4 | Kubernetes | A `kube-proxy` DaemonSet is created once the step is past its pre-check; the health gate allows none | The health gate times out and names the DaemonSet; the failure handler starts cri-o and the kubelet and lifts the cordon; `system.yaml` records the kubelet on disk. With the DaemonSet removed a re-run goes on |
| D5 | Cilium | A webhook that does not answer rejects updates to the Cilium DaemonSet | `cilium upgrade` fails with a hint on how to go back. The chart moved but the agent did not, so the plan is blocked with `cilium-mismatch` until `helm rollback`. Once the Cilium DaemonSet and operator have rolled out again, a re-run applies the step |
| D6 | Structural | A webhook rejects creating DaemonSets in `node-exporter`, after the old release is removed | The step fails. A failed new release blocks the plan until it is uninstalled; then the plan finishes the swap and a re-run installs the community chart |
| D7 | Charts | After `--all --to 1.35`, a webhook rejects updates in `metallb-system` | The MetalLB step fails; a failed release blocks the plan until `helm rollback`; the plan offers the step again and a re-run installs 0.16.1 |
| D8 | Any | `cluster.yaml` is made immutable (`chattr +i`) | The step works and warns that the record failed; the entry has `notPersisted: true`; the next run records the step |

## E. The process is killed part way

`group-e.sh`. `SCENARIO=chain` kills one Kubernetes step at a different point on each step of the ladder,
all on one VM; `SCENARIO=E5` and `SCENARIO=E6` use their own VMs. After each kill the script prints the node's state, re-runs,
and checks the run converges. When the cluster cannot be read after a kill, it starts cri-o and the kubelet
by hand, as the hint says, and re-runs.

| ID | Step | Kill | Expected |
|---|---|---|---|
| E2 | 1.33.4 -> 1.33.13 | SIGTERM while downloading | Nothing changed; a re-run does the step |
| E3 | -> 1.34.13 | SIGKILL 30 s into `kubeadm upgrade apply` | The API server may be down for a moment; a re-run resumes and reaches 1.34.13, schedulable |
| E4 | -> 1.35.10 | SIGKILL 3 s after cri-o and the kubelet stop (cri-o is then starting and removing every pod) | The re-run is blocked with `not-observed` until cri-o and the kubelet are started by hand. Known gap: the node stays cordoned, the next step is a chart step, its pods cannot be scheduled, and it leaves a failed release (reported as FAIL) |
| E5 | -> 1.36.5 | SIGKILL while waiting for the node to be healthy | The kubelet is at 1.36.5. Known gap: the node stays cordoned with the upgrade mark; the re-run plans the charts refresh, which times out on the cordoned node (reported as FAIL) |
| E6 | 1.33.4 -> 1.33.13 | SIGHUP 20 s into `kubeadm upgrade apply`, as when an SSH session drops | Like E3. The script also records whether a kubeadm started by the killed run is still running, and re-runs once it has exited |

`SCENARIO=E5` runs E5 on its own VM, so it does not depend on E4. E1, a single Ctrl-C on a terminal, is in
[Scenarios on a terminal](#scenarios-on-a-terminal).

## F. Other commands after the upgrade

`group-f.sh` on a `full` cluster. `SCENARIO=pre` walks to the target with `--all` if the cluster is not
there yet, then runs F1 and F2. Then reboot the node from outside the VM, so `pre`'s results are collected
first. `SCENARIO=post` runs after the reboot.

| ID | What it does | Expected |
|---|---|---|
| F1 | `block node upgrade` with the chart version it runs, then the same with `--force` | Refused without `--force` (`already at chart version`); with `--force` it re-applies and the block node serves |
| F2 | `alloy cluster install` and `eso operator install` again | Alloy 1.13.1 and ESO 2.13.0, deployed; the ExternalSecret syncs; the plan still has nothing to do |
| F4 | A reboot | The node comes back Ready at 1.36.5 on cri-o 1.36.7; the block node serves; the plan has nothing to do |
| F5 | `kube cluster uninstall`, then `kube cluster install` with this build | A fresh cluster at 1.36.5 on cri-o 1.36.7, with nothing to plan |

## Scenarios on a terminal

`group-tty.sh` on a `full` cluster, one VM, in this order: C3, C7, E1. Each runs the command without
`--force` in a tmux pane and answers with keys. The screen asks the terminal for its colour and waits for
the answer: tmux gives it, `script` does not.

| ID | What it does | Expected |
|---|---|---|
| C3 | Answers `n` at the confirmation | `Not confirmed; nothing was changed.`, exit 1; the cluster and the action history are unchanged |
| C7 | An `--all` walk, answered `y`. Once the first step's entry is written, `helm upgrade` moves metrics-server to 3.14.0 by hand | The walk stops after the step in progress, exits non-zero and says the plan changed after it was confirmed; two entries; the new plan leaves metrics-server out. Known gap: the reason is in the log only, not on the screen (reported as FAIL) |
| E1 | Walks to the patch Kubernetes step, answers `y`, and presses Ctrl-C once, 10 s into `kubeadm upgrade apply` | The CLI ends, at the latest 3 minutes after the step is done, and leaves one entry for the step. A `--force` re-run converges: the kubelet matches the record, the node is schedulable, cri-o and the kubelet are active, the block node serves. Known gap: the step finishes in the background, but the screen stops, the CLI does not end and no entry is written (reported as FAIL) |

Only a walk the operator confirmed is checked against the steps confirmed. With `--force` nothing was
confirmed, and the walk follows the new plan.

## Not scripted

- **D3: cri-o fails to install after its previous release was moved aside.** Nothing outside the provisioner can
  cause it. Unit tests cover the move back: `TestKubernetesHop_FailedCrioInstallPutsTheReleaseBack` and
  `TestMoveCrioReleaseAside_RestorePutsTheReleaseBack`.
