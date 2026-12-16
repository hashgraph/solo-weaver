# Cluster upgrade UAT

Scenarios that check `kube cluster upgrade` on real VMs, starting from a cluster that an older release
installed. Each scenario says how to set it up, how to cause the failure, and what to expect. How the plan
is built and what each step does is in [cluster-upgrade.md](cluster-upgrade.md).

## The starting cluster

Two starting points, each on a fresh VM:

- `full`: v0.35.0 installs the cluster, a block node (chart 0.26.0), ESO and Alloy. Then the build under test
  self-installs, runs once (its startup migrations run), and runs `alloy cluster install` again, which
  records the cluster.
- `bare`: v0.35.0 installs the cluster only, then the build under test self-installs.

```bash
sudo ./solo-provisioner-v0.35.0 install
sudo solo-provisioner kube cluster install --profile local --node-type block -c test/config/config.yaml

# full only
sudo solo-provisioner block node install -p local -c bn-config.yaml   # chart version 0.26.0
sudo solo-provisioner eso operator install
sudo solo-provisioner alloy cluster install --cluster-name=uat \
  --add-prometheus-remote=name=local,url=http://<node-ip>:9090/api/v1/write,username=admin \
  --add-loki-remote=name=local,url=http://<node-ip>:3100/loki/api/v1/push,username=admin

sudo ./solo-provisioner-<build> install
sudo solo-provisioner version                 # runs the startup migrations
sudo solo-provisioner alloy cluster install ...  # the same flags; records the cluster
```

- **Alloy refuses remotes that do not answer.** Stand in for Prometheus and Loki on the node, and create
  the `grafana-alloy-secrets` secret (`PROMETHEUS_PASSWORD_LOCAL`, `LOKI_PASSWORD_LOCAL`) first:

  ```bash
  for p in 9090 3100; do sudo systemd-run --unit=uat-fake-remote-$p python3 -m http.server $p --directory /tmp; done
  ```

- **Check ESO through the walk** with an ExternalSecret over a fake store. Change `value` to check that a
  new value still syncs:

  ```yaml
  apiVersion: external-secrets.io/v1
  kind: SecretStore
  metadata: {name: fake, namespace: uat}
  spec:
    provider:
      fake:
        data:
        - {key: db-pass, value: one}
  ---
  apiVersion: external-secrets.io/v1
  kind: ExternalSecret
  metadata: {name: db, namespace: uat}
  spec:
    refreshInterval: 10s
    secretStoreRef: {name: fake, kind: SecretStore}
    target: {name: db}
    data:
    - {secretKey: password, remoteRef: {key: db-pass}}
  ```

v0.35.0 installs Kubernetes 1.33.4, cri-o 1.33.4 and Cilium 1.18.1. From a `full` cluster the plan has 11
steps:

| Kind | Steps |
|---|---|
| Structural | node-exporter 4.5.19 -> 4.59.0 (chart replacement), ESO 0.20.2 -> 2.13.0 |
| Cilium | 1.18.1 -> 1.18.16 -> 1.19.10, and later 1.19.10 -> 1.20.2 |
| Kubernetes | 1.33.4 -> 1.33.13 (patch), -> 1.34.13, -> 1.35.10, -> 1.36.5 |
| Charts | MetalLB 0.15.2 -> 0.16.1 (needed by 1.36); the refresh: Alloy 1.4.0 -> 1.13.1, metrics-server 3.13.0 -> 3.14.0, prometheus-operator-crds 24.0.1 -> 32.0.1 |

## Running the scenarios

Use a fresh VM for each scenario: most of them leave the cluster changed. Scenarios that share a VM say so.
The commands below use:

```bash
SP="sudo solo-provisioner --skip-hardware-checks --non-interactive"
CLI="$SP kube cluster upgrade --experimental"
KC="sudo kubectl --kubeconfig /etc/kubernetes/admin.conf"
HELM="sudo /opt/solo/weaver/sandbox/bin/helm --kubeconfig /etc/kubernetes/admin.conf"
```

After a step, a correct node has:

- one new entry in `/opt/solo/weaver/state/action_history.yaml`;
- the kubelet it runs recorded in `cluster.yaml` (`kubeletVersion`), and kubeadm, kubelet, kubectl and
  cri-o recorded in `system.yaml`, matching the binaries on disk;
- the node schedulable, without the `solo-provisioner/cordoned-for-upgrade` annotation;
- cri-o and the kubelet active, the API server answering `/readyz`, and the block node serving.

### Several VMs at once on a Mac

- **Clone the golden image, not a VM with a cluster.** A cluster's certificates and etcd are bound to the
  node IP, and a clone gets a new IP. Build the starting cluster on each clone.
- **Give each clone its own MAC.** A clone keeps the golden's MAC, so two running clones fight over one DHCP
  lease. UTM's AppleScript `update configuration` changes it while UTM runs; an edit to `config.plist` is
  lost while UTM is open.
- **De-conflict DHCP.** The clones also share a DHCP client ID. `scripts/network/provision-peers.sh`
  switches dhcpcd to a client ID from the MAC, installs the SSH key and checks passwordless sudo.
- **Size.** Three or four clones (3 vCPU, 4 GiB each) run side by side on a 64 GB Mac.
- **Keep the Mac awake** (`caffeinate -is`). Idle sleep pauses the VMs, and the measured step times then
  include the pause.

## Causing failures

Everything is done from outside the provisioner.

**A webhook that rejects a change.** The API server must call the webhook, which does not answer, so it
rejects the change. Remove it to undo the failure:

```yaml
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingWebhookConfiguration
metadata: {name: uat-deny}
webhooks:
  - name: uat-deny.uat.invalid
    admissionReviewVersions: [v1]
    sideEffects: None
    failurePolicy: Fail
    timeoutSeconds: 2
    clientConfig: {url: "https://127.0.0.1:1/deny"}
    namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: <namespace>}}
    objectSelector: {matchLabels: {<label>: <value>}}   # optional
    rules:
      - {operations: [<UPDATE|CREATE>], apiGroups: ["*"], apiVersions: ["*"], resources: [<daemonsets>]}
```

**Kill the run at a step.** Run the step in the background with its output in a file, wait until the
output shows the step, then send the signal:

```bash
$CLI --force > run.log 2>&1 &
until sed 's/\x1b\[[0-9;]*m//g' run.log | grep -qE 'step_id=kubeadm-upgrade-apply'; do sleep 1; done
sleep 30; sudo pkill -KILL -f '^solo-provisioner .*kube cluster upgrade'
```

- The output is coloured: strip the colour codes first, or `step_id=` and its value never match.
- Under `nohup`, SIGHUP is ignored by every child. Start the CLI with `env --default-signal=HUP` to test
  SIGHUP.

**A terminal.** The confirmation and Ctrl-C need a real terminal. Use tmux. `script` does not work: the
screen asks the terminal for its colour and waits for the answer, which tmux gives.

```bash
tmux new-session -d -s t -x 200 -y 50 'sudo solo-provisioner --skip-hardware-checks kube cluster upgrade --experimental; echo EXIT=$?; sleep 3600'
tmux send-keys -t t y; sleep 2; tmux send-keys -t t Enter   # answer the confirmation
tmux send-keys -t t C-c                                     # one Ctrl-C
tmux capture-pane -p -J -S -3000 -t t                       # what the screen shows
```

**Make cri-o slow to start.** A drop-in for `crio.service` delays its start; remove it and run
`systemctl daemon-reload` afterwards. To have the API server down while cri-o starts, as on a real new
minor, stop kube-apiserver first:

```ini
# /etc/systemd/system/crio.service.d/uat-slow.conf
[Service]
TimeoutStartSec=0
ExecStartPre=/bin/sh -c "pkill -x kube-apiserver; sleep 1200"
```

**Measure downtime.** Once a second, open a TCP connection to the block node service (its ClusterIP and
port, read once before the step) and run `kubectl get --raw /readyz` with a 2-second timeout. Use the
sandbox kubectl: a step replaces it by rename while it runs, so the walk also checks that. To see whether
the block node restarted, compare its container's `startedAt` before and after the step.

## A. The main path

On a `full` cluster, one VM, about an hour. Measure downtime through the whole walk.

| ID | What it does | Expected |
|---|---|---|
| A1 | `--plan`, also while another process holds the cluster lock | 11 steps, `target: Kubernetes 1.36.5, Cilium 1.20.2`; the plan takes no lock |
| A2 | `--dry-run` | The next step and its checks; the releases, the kubelet and the action history are unchanged |
| A3 | One step per run, through the first minor Kubernetes step | Each run applies one step and leaves the node correct. node-exporter ends on the community chart; ESO on 2.13.0 with the ExternalSecret still syncing |
| A4 | The patch step (1.33.4 -> 1.33.13), checked within A3 | The block node container does not restart. cri-o's previous config files are in `sandbox/backup/cri-o-before-<version>`, with no binaries, and a warning says so |
| A3 (minor) | 1.33.13 -> 1.34.13 | The block node container restarts: cri-o removes every pod when it starts on a new minor. The node runs cri-o 1.34 |
| A5 | `--all --to 1.35` | Stops at Kubernetes 1.35.10 (`walked`), one entry per step; the next step is the MetalLB step 1.36 needs |
| A6 | `--all` | Walks the rest; `The cluster is at the target (Kubernetes 1.36.5, Cilium 1.20.2)` |
| A7 | A run at the target, then `--output json` | `Nothing to do`, no new entry; the last JSON object is `{"type": "upgrade", "outcome": "at-target", ...}` |
| A8 | The final state | Kubernetes 1.36.5 on cri-o 1.36.7; the eight charts at their targets; `system.yaml` records kubeadm, kubelet and kubectl 1.36.5 and cri-o 1.36.7, and kubeadm on disk says the same; `cluster.yaml` records every release `deployed` at its target; the ExternalSecret syncs a new value; the block node serves |
| A9 | A patch and a minor Kubernetes step, each with the sandbox kubectl in a tight loop: `while :; do sudo /opt/solo/weaver/sandbox/bin/kubectl --kubeconfig /etc/kubernetes/admin.conf get --raw /readyz; done` | Both steps pass, with no `text file busy`; the sandbox kubectl ends at the target version |

## B. Starting points

B2, B6 and B3 share one `full` cluster, in that order. B1, B4 and B5 have a VM each.

| ID | Start | What it does | Expected |
|---|---|---|---|
| B2 | `full` | `$HELM -n node-exporter uninstall node-exporter --wait`, as a swap stopped after its uninstall would | The plan finishes the swap from the recorded version; one run puts the community chart in place |
| B6 | `full` | Breaks the metrics-server release: `helm upgrade` with `--reuse-values --set image.tag=does-not-exist --wait --timeout 25s` | `--plan` is blocked with `release-not-deployed`; an apply is refused and records nothing; after `helm rollback` the plan is clear |
| B3 | `full` | `kubectl cordon` the node by hand, then run the patch Kubernetes step | The step works; the node is still cordoned afterwards and carries no upgrade cordon mark |
| B1 | `bare` | `--plan`, then `--all` | No step for a chart the cluster does not run; the walk reaches 1.36.5 and installs no chart |
| B4 | `full` | `--all --to 1.34`, the same run again, then `--all` | Stops at 1.34.13; the second run changes nothing; the last run continues to 1.36.5 |
| B5 | v0.24 installs the cluster, then the build under test | `--plan` and `--dry-run` | v0.24 also installs Kubernetes 1.33.4 and Cilium 1.18.1, so the plan is made, starting with the Cilium patch step; a dry run records nothing |

## C. The gate, the lock and refused input

C1, C2, C4, C5 and C6 share one `full` cluster. Only C4 changes it, so it runs last. C3 and C7 need a
terminal and run on their own `full` cluster, before E1 (see the tmux recipe).

| ID | What it does | Expected |
|---|---|---|
| C1 | `--plan` without an opt-in; with `SOLO_PROVISIONER_ENABLE_KUBE_CLUSTER_UPGRADE=1`; with the variable set to `0` and `--experimental` | Refused, naming the variable; allowed; refused (the variable wins) |
| C5 | `--rollback-on-error`, `--continue-on-error`; `--plan`, `--dry-run` and `--all` combined; `--to 1.40` | Each is refused |
| C2 | A run while `sudo flock -n /opt/solo/weaver/state/.cluster.lock sleep 60` holds the lock | Refused at once, naming the holder's pid |
| C6 | The API server stopped: move `/etc/kubernetes/manifests/kube-apiserver.yaml` away, and back afterwards | `--plan` is blocked with `not-observed` and reads nothing else; an apply is refused |
| C4 | `--output json` on a terminal (`script -qfec "<command>" /dev/null`) without `--force`; a run with `--non-interactive` and no `--force` | The first is refused and asks for `--force`; the second applies one step without asking |
| C3 | On a terminal, answer `n` at the confirmation | `Not confirmed; nothing was changed.`, exit 1; the cluster and the action history are unchanged |
| C7 | On a terminal, an `--all` walk answered `y`. Once the first step's entry is written, move metrics-server by hand: `$HELM -n kube-system upgrade metrics-server metrics-server --repo https://kubernetes-sigs.github.io/metrics-server/ --version 3.14.0 --reuse-values` | The walk stops after the step in progress, exits non-zero and says on screen that the plan changed after it was confirmed, with the hint to run again; two entries; the new plan leaves metrics-server out |

Only a walk the operator confirmed is checked against the steps confirmed. With `--force` nothing was
confirmed, and the walk follows the new plan.

## D. A step fails

Each on its own `full` cluster. Cause the failure, check what is left, remove the cause, and check that a
re-run recovers. After a failed Kubernetes step the node must be correct as listed above.

| ID | Step | How the failure is caused | Expected |
|---|---|---|---|
| D1 | Kubernetes | `127.0.0.1 dl.k8s.io` in `/etc/hosts`, so the target binaries cannot be downloaded | The step fails before it changes anything: the releases, the kubelet and kubeadm are untouched. With the line removed, a re-run reaches 1.33.13 |
| D2 | Kubernetes | Save `kubeadm-config`'s `ClusterConfiguration`, then merge-patch it to `kubernetesVersion: not-a-version` | `kubeadm upgrade apply` fails and the error names kubeadm; the node keeps 1.33.4 and is never cordoned. Restore it with a merge patch (a `replace` hits a stale resourceVersion), and a re-run reaches 1.33.13 |
| D3 | Kubernetes | cri-o fails to install after its previous release was moved aside | Nothing outside the provisioner can cause it. Unit tests cover the move back: `TestKubernetesHop_FailedCrioInstallPutsTheReleaseBack` and `TestMoveCrioReleaseAside_RestorePutsTheReleaseBack` |
| D4 | Kubernetes | Once the output shows `step_id=cordon-node` or `stop-node-services`, create a `kube-proxy` DaemonSet in `kube-system` (one `registry.k8s.io/pause` container); the health gate allows none | The health gate times out and names the DaemonSet; the failure handler starts cri-o and the kubelet and lifts the cordon; `system.yaml` records the kubelet on disk. With the DaemonSet removed a re-run goes on |
| D5 | Cilium | A webhook rejects `UPDATE` of `daemonsets` in `kube-system`, objects labelled `k8s-app=cilium` | `cilium upgrade` fails with a hint on how to go back. The chart moved but the agent did not, so the plan is blocked with `cilium-mismatch` until `helm rollback`. Once the Cilium DaemonSet and operator have rolled out again, a re-run applies the step |
| D6 | Structural | A webhook rejects `CREATE` of `daemonsets` in `node-exporter`; the step removes the old release first | The step fails. A failed new release blocks the plan until it is uninstalled; then the plan finishes the swap and a re-run installs the community chart |
| D7 | Charts | After `--all --to 1.35`, a webhook rejects `UPDATE` of `deployments,daemonsets` in `metallb-system` | The MetalLB step fails; a failed release blocks the plan until `helm rollback`; the plan offers the step again and a re-run installs 0.16.1 |
| D8 | Any | `sudo chattr +i /opt/solo/weaver/state/cluster.yaml` | The step works and warns that the record failed; the entry has `notPersisted: true`. After `chattr -i`, the next run records the step |
| D9 | Kubernetes, minor | cri-o is slow to start: the drop-in recipe, with 7, 20 or 30 minutes; for 20 and 30, the drop-in also stops kube-apiserver first | 7 min: the step waits for cri-o (up to 15 minutes) and succeeds. 20 min: the step gives up at 15 minutes; the failure handler waits for the API server and lifts the cordon, and the failure has no hints. 30 min: the handler's 10 minutes run out; the failure's Resolution lists `systemctl status crio kubelet` and the uncordon command, and the upgrade mark stays until a re-run finishes the step |

## E. The process is killed part way

E2, E3 and E4 kill successive Kubernetes steps on one `full` cluster; the others have their own. After
each stop or kill, look at the node, run again, and check the run converges. When the cluster cannot be
read, do what the blocker says (wait for cri-o, or start cri-o and the kubelet) and run again. E1, E1C,
E1X and E1L need a terminal.

| ID | Step | Kill | Expected |
|---|---|---|---|
| E1 | 1.33.4 -> 1.33.13 | On a terminal, one Ctrl-C 10 s into `kubeadm upgrade apply` | kubeadm is not killed. The step finishes and is recorded, and the run ends `applied` with its result line on screen: the one step asked for is done |
| E1C | Cilium | On a terminal, one Ctrl-C during `cilium upgrade` | `cilium upgrade` is not killed; the step finishes and is recorded, and the run ends `applied` with its result line on screen |
| E1X | 1.33.4 -> 1.33.13 | On a terminal, Ctrl-C three times during `kubeadm upgrade apply` | The CLI exits 130 at once. kubeadm keeps running; a re-run while it runs refuses and names its pid; once it ends, a re-run finishes the step |
| E1N | 1.33.4 -> 1.33.13 | One Ctrl-C on a terminal during `kubeadm upgrade apply`, with `--non-interactive` | As E1: kubeadm is not killed, and the step finishes and is recorded |
| E1L | Cilium, then Kubernetes | An `--all` walk on a terminal; one Ctrl-C during the second step's `kubeadm upgrade apply` | The second step draws on screen and gets the key as Ctrl-C; it finishes and is recorded; the walk stops with two entries, ends `interrupted` and exits non-zero |
| E2 | 1.33.4 -> 1.33.13 | SIGTERM 2 s into `download-kubernetes-binaries` | The step stops before it changes anything and is recorded as failed. The failure handler only reads the cluster and leaves no upgrade mark. A re-run does the step |
| E3 | -> 1.34.13 | SIGKILL 30 s into `kubeadm-upgrade-apply` | kubeadm can keep running; a re-run while it runs refuses and names its pid. Once it ends, a re-run resumes and reaches 1.34.13, schedulable |
| E4 | -> 1.35.10 | SIGKILL 3 s after `stop-node-services` (cri-o is then starting and removing every pod) | The re-run is blocked with `not-observed`, and the blocker says what systemd reports for cri-o and the kubelet: wait while cri-o is starting, or the command to start them. Once the cluster answers, the next run first finishes the interrupted Kubernetes step, which lifts the cordon, and the walk goes on |
| E5 | -> 1.36.5 | SIGKILL 5 s into `wait-kubernetes-healthy` | The kubelet is at 1.36.5 and the node keeps the upgrade mark. `--plan` starts with `finish an interrupted Kubernetes step` (1.36.5 -> 1.36.5); it lifts the cordon, then the charts refresh runs |
| E6 | 1.33.4 -> 1.33.13 | SIGHUP 20 s into `kubeadm-upgrade-apply`, as when an SSH session drops | Counts as one Ctrl-C: the step finishes and is recorded. A re-run goes on with the next step |
| E7 | -> 1.35.10 | SIGTERM after `stop-node-services` | The step is stopped; the failure handler starts cri-o and the kubelet and lifts the cordon; the failure is recorded. A re-run does the step |
| E8 | 1.33.4 -> 1.33.13 | Before the step, a temp file such as a killed install leaves: create `/opt/solo/weaver/sandbox/bin/.kubectl.tmp.999` | The step removes it; no `.<name>.tmp.<digits>` file is left in the bin, `libexec/crio` or CNI dirs |

## F. Other commands after the upgrade

On a `full` cluster walked to the target with `--all`. Reboot the node from outside the VM between F2 and
F4.

| ID | What it does | Expected |
|---|---|---|
| F1 | `block node upgrade -p local` with the chart version it runs, then the same with `--force` | Refused without `--force` (`already at chart version`); with `--force` it re-applies and the block node serves |
| F2 | `alloy cluster install` and `eso operator install` again | Alloy 1.13.1 and ESO 2.13.0, deployed; the ExternalSecret syncs; the plan still has nothing to do |
| F4 | A reboot | The node comes back Ready at 1.36.5 on cri-o 1.36.7; the block node serves; the plan has nothing to do |
| F5 | `kube cluster uninstall`, then `kube cluster install` with the build under test | A fresh cluster at 1.36.5 on cri-o 1.36.7, with nothing to plan |
| F6 | `solo-provisioner install` of a new build while the installed copy runs in a loop (for example `solo-provisioner version`) | The install succeeds while the old copy keeps running; the installed binary is the new build, and no temp file is left |
