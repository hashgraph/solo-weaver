#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Group E: the process is killed part way through a Kubernetes step. On a cluster from
# `setup.sh full`:
#   SCENARIO=chain  E2-E5, one per Kubernetes step of the ladder (1.33.13, 1.34, 1.35, 1.36)
#   SCENARIO=E5     E5 on its own: walk to the 1.36 step, kill it before the uncordon
#   SCENARIO=E6     SIGHUP (an SSH session that drops) during kubeadm upgrade apply
# Each kill is followed by a plain re-run; the script records what the node looks like
# and whether the re-run converges. Kills while the node is between services can leave
# known gaps, which the script reports as FAIL so they stay visible.
. "$(dirname "$0")/lib.sh"
SCENARIO=${SCENARIO:-chain}

# kill_at <id> <signal> <step-id regex> <delay>: runs the next step in the background
# and kills it <delay> seconds after its log shows the step
# The scripts run under nohup, which leaves SIGHUP ignored in every child; the CLI is
# started with SIGHUP back to its default, as in a login shell.
kill_at() {
  bg "$1" env --default-signal=HUP $CLI --force
  if wait_log "$1" "step_id=($3)" 1200; then
    sleep "$4"; cli_kill "$2"; bg_wait "$1"
    pass "$1 killed with SIG$2 at $3 (+${4}s)"
  else
    bg_wait "$1"; fail "$1 never reached $3"
  fi
  echo "$1 after the kill: kubelet=$(kubelet_live) unschedulable=$(node_unschedulable) mark=$(upgrade_cordon) $(services_active) api=$(api_ok && echo up || echo down)"
  echo "$1 left running: $(pgrep -a kubeadm | cut -c1-80 | tr '\n' ';')"
}
# rerun <id>: re-runs until the step is done; at most two runs
rerun() {
  r "$1-rerun" $CLI --force
  echo "$1 re-run rc=$RC: $(grep -m1 -E 'applied|Nothing to do|blocked|failed' "$U/$1-rerun.log" | sed 's/^ *//')"
  if [ "$RC" != 0 ] && grep -qiE "not-observed|cannot be read|unreachable" "$U/$1-rerun.log"; then
    echo "$1 the cluster cannot be read; starting cri-o and the kubelet by hand, as the hint says"
    sudo systemctl start crio kubelet; api_wait
    r "$1-rerun2" $CLI --force
    echo "$1 second re-run rc=$RC"
  fi
}

case "$SCENARIO" in
chain)
  step "E2 SIGTERM while downloading: a re-run does the step again"
  walk_until '^kubernetes .*1\.33\.13' || fail "E2 walk"
  kill_at e2 TERM download-kubernetes-binaries 2
  expect "E2 kubelet untouched" "$(kubelet_live)" 1.33.4
  rerun e2
  expect "E2 re-run reaches 1.33.13" "$(kubelet_live)" 1.33.13
  expect "E2 node schedulable" "$(node_unschedulable)" ""

  step "E3 SIGKILL during kubeadm upgrade apply: a re-run resumes"
  walk_until '^kubernetes .*1\.34' || fail "E3 walk"
  kill_at e3 KILL kubeadm-upgrade-apply 30
  rerun e3
  expect "E3 re-run reaches 1.34.13" "$(kubelet_live)" 1.34.13
  expect "E3 node schedulable" "$(node_unschedulable)" ""

  step "E4 SIGKILL right after the services stop"
  walk_until '^kubernetes .*1\.35' || fail "E4 walk"
  kill_at e4 KILL stop-node-services 3
  rerun e4
  expect "E4 services" "$(services_active)" "crio=active kubelet=active"
  expect "E4 re-run reaches 1.35.10" "$(kubelet_live)" 1.35.10
  expect "E4 node schedulable" "$(node_unschedulable)" ""

  step "E5 SIGKILL while waiting for the node to be healthy, before the uncordon"
  walk_until '^kubernetes .*1\.36' || fail "E5 walk"
  kill_at e5 KILL wait-kubernetes-healthy 5
  rerun e5
  expect "E5 kubelet at 1.36.5" "$(kubelet_live)" 1.36.5
  expect "E5 node schedulable after the re-run" "$(node_unschedulable)" ""
  expect "E5 upgrade cordon mark gone" "$(upgrade_cordon)" ""
  if [ "$(node_unschedulable)" = true ]; then
    $KC uncordon "$($KC get nodes -o jsonpath='{.items[0].metadata.name}')" >/dev/null && echo "E5 uncordoned by hand"
  fi
  r e5-all $CLI --all --force;                                expect "E5 --all to the target rc" "$RC" 0
  expect "E5 target reached" "$(kubelet_live)" 1.36.5 ;;
E5)
  step "E5 SIGKILL while waiting for the node to be healthy, before the uncordon"
  walk_until '^kubernetes .*1\.36' || fail "E5 walk"
  kill_at e5 KILL wait-kubernetes-healthy 5
  rerun e5
  expect "E5 kubelet at 1.36.5" "$(kubelet_live)" 1.36.5
  expect "E5 node schedulable after the re-run" "$(node_unschedulable)" ""
  expect "E5 upgrade cordon mark gone" "$(upgrade_cordon)" ""
  if [ "$(node_unschedulable)" = true ]; then
    $KC uncordon "$($KC get nodes -o jsonpath='{.items[0].metadata.name}')" >/dev/null && echo "E5 uncordoned by hand"
  fi
  r e5-all $CLI --all --force;                                expect "E5 --all to the target rc" "$RC" 0
  expect "E5 target reached" "$(kubelet_live)" 1.36.5 ;;
E6)
  step "E6 SIGHUP during kubeadm upgrade apply (an SSH session that drops)"
  walk_until '^kubernetes' || fail "E6 walk"
  kill_at e6 HUP kubeadm-upgrade-apply 20
  rerun e6
  if [ "$(kubelet_live)" != 1.33.13 ]; then
    # A kubeadm started by the killed run may still be running; wait for it, then run again.
    for i in $(seq 1 120); do pgrep -x kubeadm >/dev/null || break; sleep 5; done
    echo "e6 waited $(( (i - 1) * 5 ))s for a kubeadm left running"
    r e6-rerun2 $CLI --force
    echo "e6 second re-run rc=$RC"
  fi
  expect "E6 re-run reaches 1.33.13" "$(kubelet_live)" 1.33.13
  expect "E6 node schedulable" "$(node_unschedulable)" ""
  expect "E6 services" "$(services_active)" "crio=active kubelet=active" ;;
*) echo "unknown SCENARIO $SCENARIO"; exit 2 ;;
esac
bn_ok_wait && pass "$SCENARIO block node serving at the end" || fail "$SCENARIO block node at the end"
finish
