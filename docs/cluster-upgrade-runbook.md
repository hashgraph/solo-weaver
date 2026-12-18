# Cluster upgrade runbook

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

- **Run in `tmux` or `screen`.** If your SSH session drops, the run finishes the step it is on and stops;
  run the command again to go on.
- **Do not run another solo-provisioner command while it runs.** The run holds the state locks, so other
  solo-provisioner commands are refused. kubectl is fine, for example `watch kubectl get pods`: a step
  replaces each binary by renaming a new file over it, and a running kubectl keeps the old file until it
  exits.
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
hand, and says so. Run the command again to see and confirm the remaining steps.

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

When `kubeadm upgrade apply` or `cilium upgrade` fails, the error quotes the last lines of its output. All
of it is in `/opt/solo/weaver/logs/kubeadm-upgrade-apply.log` or `/opt/solo/weaver/logs/cilium-upgrade.log`
(root only). Each run overwrites the file.

- **`Cilium ... is not healthy before the upgrade`, right after a Kubernetes step or a rollback.** Cilium is
  still restarting. Wait until it is ready, then run again:

  ```bash
  sudo kubectl --kubeconfig /etc/kubernetes/admin.conf -n kube-system rollout status ds/cilium
  sudo kubectl --kubeconfig /etc/kubernetes/admin.conf -n kube-system rollout status deploy/cilium-operator
  ```

- **A Kubernetes step failed.** The failure handler starts cri-o and the kubelet again (systemd finishes the
  starts even after the command exits), waits up to 10 minutes for the API server, and lifts the step's
  cordon. On a step to a new minor, cri-o can take several minutes to start, because it removes every pod
  as it starts; the step itself waits up to 15 minutes for it. Whatever the handler could not finish is
  listed under **Resolution**, for example:

  ```text
  Resolution:
    1. Check cri-o and the kubelet: sudo systemctl status crio kubelet
    2. Once the API server answers, if the node is still cordoned for the upgrade: sudo kubectl --kubeconfig /etc/kubernetes/admin.conf uncordon <node>
  ```

  Do what it lists, then run again.

- **A Cilium step failed.** The plan shows `cilium-mismatch` (the chart moved, the agent did not) until
  Cilium is rolled back. Roll it back, wait for it as above, and run again:

  ```bash
  sudo /opt/solo/weaver/sandbox/bin/helm --kubeconfig /etc/kubernetes/admin.conf -n kube-system rollback cilium --wait
  ```

- **A chart step failed.** The plan shows `release-not-deployed` for that release until it is rolled back:

  ```bash
  sudo /opt/solo/weaver/sandbox/bin/helm --kubeconfig /etc/kubernetes/admin.conf -n <namespace> rollback <release> --wait
  ```

## If you stop the run, or it is killed

To stop a run, press Ctrl-C:

- **Once** (or a dropped SSH session): the step that runs finishes and is recorded, and no other step
  starts. An `--all` walk with steps left ends `interrupted` and exits non-zero.
- **Twice** (or `kill`, which sends SIGTERM): the step is stopped. A stopped Kubernetes step starts cri-o
  and the kubelet again and lifts its cordon, which can take minutes.
- **Three times**: the command exits at once.

After any stop or kill, including `kill -9`, run the same command again. Every step checks the live
cluster first and skips what is done, and the next run cleans up after the stopped one:

- **A Kubernetes step that did not finish** is finished first: `--plan` shows `finish an interrupted
  Kubernetes step`. It lifts the cordon that step left. A cordon you set yourself is left alone.
- **The cluster cannot be read** (cri-o and the kubelet were stopped or starting). The plan says what
  systemd reports for them: wait while cri-o is starting, or start them with the command it gives:

  ```bash
  sudo systemctl start crio kubelet
  ```

- **A `kubeadm upgrade apply`, `kubeadm upgrade node` or `cilium upgrade` still runs**, from the stopped
  run or started by hand. The step refuses to start and names its pid. For one from a stopped run it also
  names the file it writes; follow it with `sudo tail -f <file>`. Wait until it ends (`ps -p <pid>` shows
  nothing), then run again. `kubeadm upgrade plan` and `kubeadm upgrade diff` only read, so they do not
  stop the upgrade.

## After the upgrade

- `--plan` says there is nothing to do.
- Other commands (`block node upgrade`, `alloy cluster install`, `eso operator install`) work as before.
