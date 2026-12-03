# Upgrading the Kubernetes cluster

`kube cluster upgrade` moves a single-node cluster to the Kubernetes, cri-o, Cilium and chart versions that
this solo-provisioner release installs, one step at a time. This page covers what to expect and what to do
when a step fails. How the plan is built is in [docs/dev/cluster-upgrade.md](dev/cluster-upgrade.md); the
tests behind this page are in [docs/dev/cluster-upgrade-uat.md](dev/cluster-upgrade-uat.md).

> **Alpha.** The command is hidden and runs only with `--experimental` or
> `SOLO_PROVISIONER_ENABLE_KUBE_CLUSTER_UPGRADE=1`. `sudo` drops the variable, so use the flag.

## Before you start

- **Plan a maintenance window.** The upgrade runs in place on the one node, and nothing is drained. Each
  step to a new Kubernetes minor restarts every pod on the node, the block node included. A cluster that
  v0.35.0 installed (Kubernetes 1.33) has three such steps.
- **Read the plan.** It reads the live cluster and changes nothing:

  ```bash
  sudo solo-provisioner kube cluster upgrade --plan --experimental
  ```

- **Run in `tmux` or `screen`.** If your SSH session drops, the run is killed part way.
- **Do not run kubectl, or another solo-provisioner command, while it runs.** The run holds the state
  locks, so other solo-provisioner commands are refused. A Kubernetes step cannot replace a kubectl that is
  running, and fails.
- **Your own changes to cri-o's config files are not carried over.** The step installs the new release's
  files with solo-provisioner's settings. The previous files stay in
  `/opt/solo/weaver/sandbox/backup/cri-o-before-<version>`.

## Running it

```bash
# what is left, and the checks of the next step; neither changes anything
sudo solo-provisioner kube cluster upgrade --plan --experimental
sudo solo-provisioner kube cluster upgrade --dry-run --experimental

# the next step only
sudo solo-provisioner kube cluster upgrade --experimental

# every step, or every step up to a Kubernetes minor
sudo solo-provisioner kube cluster upgrade --all --experimental
sudo solo-provisioner kube cluster upgrade --all --to 1.35 --experimental
```

A run lists the steps it will apply and asks before it starts. In a script, pass `--force` or
`--non-interactive`. With `--all` the run plans again after each step and stops at the first failure.
Running the same command again continues from where the cluster is.

A confirmed `--all` walk also stops when the plan changes under it, for example after a `helm upgrade` by
hand. On a terminal the screen can end on the last step's `Completed successfully` while the command exits
non-zero. The reason and what to do next are in `/opt/solo/weaver/logs/solo-provisioner.log`.

## What each step does to the node

Measured on a 3 vCPU, 4 GiB VM starting from v0.35.0, with a block node, ESO and Alloy installed. Expect
longer times on a busier node.

| Step | What restarts | Block node unreachable | API server unreachable | Step time |
|---|---|---|---|---|
| node-exporter chart replacement | node-exporter | none | none | 10 s |
| ESO 0.20 -> 2.13 | ESO | none | none | 45 s |
| Cilium (each) | the Cilium agent and operator | none | none | about 1 min |
| Kubernetes patch (1.33.4 -> 1.33.13) | the control plane, cri-o and the kubelet; running pods keep running | none | about 1 min | about 4 min |
| Kubernetes minor (1.33 -> 1.34, 1.34 -> 1.35, 1.35 -> 1.36) | every pod on the node | about 2-3 min | 5-8 min in total, up to about 6 min at a time | 10-13 min |
| MetalLB, the charts refresh | that chart's pods | not measured on its own | not measured on its own | a few minutes |

The whole walk from v0.35.0 to Kubernetes 1.36.5 took about 45 minutes of steps.

## If a step fails

The run stops at the failed step. Steps already done stay done, and nothing is rolled back. Read the
error and its **Resolution** lines, fix the cause, and run the same command again.

- **`Cilium ... is not healthy before the upgrade`, right after a Kubernetes step or a rollback.** Cilium is
  still restarting. Wait until it is ready, then run again:

  ```bash
  sudo kubectl --kubeconfig /etc/kubernetes/admin.conf -n kube-system rollout status ds/cilium
  sudo kubectl --kubeconfig /etc/kubernetes/admin.conf -n kube-system rollout status deploy/cilium-operator
  ```

- **A Kubernetes step failed.** The step starts cri-o and the kubelet again and lifts its own cordon. On a
  step to a new minor, cri-o can take several minutes to start, because it removes every pod as it starts.
  If `--plan` then says the cluster cannot be read, start both and wait for the node:

  ```bash
  sudo systemctl start crio kubelet
  sudo kubectl --kubeconfig /etc/kubernetes/admin.conf get nodes
  ```

- **A Cilium step failed.** The plan shows `cilium-mismatch` (the chart moved, the agent did not) until
  Cilium is rolled back. Roll it back, wait for it as above, and run again:

  ```bash
  sudo /opt/solo/weaver/sandbox/bin/helm --kubeconfig /etc/kubernetes/admin.conf -n kube-system rollback cilium --wait
  ```

- **A chart step failed.** The plan shows `release-not-deployed` for that release until it is rolled back:

  ```bash
  sudo /opt/solo/weaver/sandbox/bin/helm --kubeconfig /etc/kubernetes/admin.conf -n <namespace> rollback <release> --wait
  ```

## If the run was killed

**Do not press Ctrl-C during a step.** On a terminal, one Ctrl-C stops the screen, but the step goes on in
the background, and the command may not end by itself. If you pressed it, wait from another shell until
kubeadm has exited, cri-o and the kubelet are active, and the node is `Ready`:

```bash
pgrep -af 'kubeadm upgrade' || echo "kubeadm has exited"
sudo systemctl is-active crio kubelet
sudo kubectl --kubeconfig /etc/kubernetes/admin.conf get nodes
```

Then close the command's terminal (in tmux, `tmux kill-session`) and check the node as below.

A dropped SSH session, `kill`, or a second Ctrl-C ends the run without its clean-up. Before you run again,
check the node:

1. **The cluster cannot be read** (`--plan` says the API server did not answer). The run was killed while
   cri-o and the kubelet were stopped or starting. Start them and wait until the node answers:

   ```bash
   sudo systemctl start crio kubelet
   sudo kubectl --kubeconfig /etc/kubernetes/admin.conf get nodes
   ```

2. **The node is cordoned** (`SchedulingDisabled` in `kubectl get nodes`). The run was killed after it
   cordoned the node. Lift the cordon **before** you run again. Otherwise the next step can go on while no
   new pod can start, and a chart step then fails and leaves its Helm release `failed`:

   ```bash
   sudo kubectl --kubeconfig /etc/kubernetes/admin.conf uncordon <node>
   ```

3. Run the same command again. Every step checks the live cluster first and skips what is done.

If a chart step already failed this way, the plan names it with `release-not-deployed`. Uncordon the node,
roll the release back, and run again:

```bash
sudo /opt/solo/weaver/sandbox/bin/helm --kubeconfig /etc/kubernetes/admin.conf -n <namespace> rollback <release> --wait
```

## After the upgrade

- `--plan` says there is nothing to do.
- Other commands (`block node upgrade`, `alloy cluster install`, `eso operator install`) work as before.
