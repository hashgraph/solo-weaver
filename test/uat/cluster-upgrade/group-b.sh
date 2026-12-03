#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Group B: different starting clusters.
#   SCENARIO=multi  B2, B6, B3 in turn on a cluster from `setup.sh full`
#   SCENARIO=B1     a cluster with no block node, ESO or Alloy (`setup.sh bare`) to the target
#   SCENARIO=B4     stop part way (--to 1.34), then a later run continues (`setup.sh full`)
#   SCENARIO=B5     a cluster installed by v0.24, outside the ladder (no setup; needs $U/v024)
. "$(dirname "$0")/lib.sh"
SCENARIO=${SCENARIO:?SCENARIO=multi|B1|B4|B5}

case "$SCENARIO" in
multi)
  step "B2 a node-exporter swap that stopped after its uninstall is finished"
  rec=$(relver_of node-exporter); echo "recorded node-exporter: $rec"
  [ -n "$rec" ] && pass "B2 node-exporter is recorded ($rec)" || fail "B2 node-exporter not recorded"
  $HELM -n node-exporter uninstall node-exporter --wait >"$U/b2-uninstall.log" 2>&1; expect "B2 Bitnami node-exporter removed by hand" "$?" 0
  next_step | grep -qiE "^node-exporter .*${rec%%/*}.*chart replacement" && pass "B2 plan finishes the swap: $(next_step)" || fail "B2 next step: $(next_step)"
  r b2 $CLI --force;                                          expect "B2 rc" "$RC" 0
  expect "B2 community chart deployed" "$(helm_chart node-exporter node-exporter)" "prometheus-node-exporter-4.59.0 deployed"

  step "B6 a failed Helm release blocks the plan until it is rolled back"
  tgz=$(sudo find /opt/solo/weaver -name 'metrics-server-3.13.0.tgz' 2>/dev/null | head -1)
  src="$tgz"; [ -n "$tgz" ] || src="metrics-server --repo https://kubernetes-sigs.github.io/metrics-server/ --version 3.13.0"
  if false; then :; else
    $HELM -n kube-system upgrade metrics-server $src --reuse-values --set image.tag=does-not-exist --wait --timeout 25s >"$U/b6-break.log" 2>&1
    expect "B6 release failed" "$(helm_chart kube-system metrics-server)" "metrics-server-3.13.0 failed"
    r b6-plan $CLI --plan
    [ "$RC" != 0 ] && grep -q "release-not-deployed" "$U/b6-plan.log" && pass "B6 plan blocked: release-not-deployed" || fail "B6 plan rc=$RC"
    h=$(history_n)
    r b6-apply $CLI --force
    [ "$RC" != 0 ] && grep -q "blocked" "$U/b6-apply.log" && pass "B6 apply refused as blocked" || fail "B6 apply rc=$RC"
    expect "B6 nothing recorded" "$(history_n)" "$h"
    $HELM -n kube-system rollback metrics-server --wait --timeout 3m >"$U/b6-rollback.log" 2>&1; expect "B6 rollback rc" "$?" 0
    r b6-plan2 $CLI --plan;                                   expect "B6 plan clear after the rollback" "$RC" 0
  fi

  step "B3 an operator's own cordon stays through a Kubernetes step"
  walk_until '^kubernetes' || fail "B3 walk"
  node=$($KC get nodes -o jsonpath='{.items[0].metadata.name}')
  $KC cordon "$node" >/dev/null
  r b3 $CLI --force;                                          expect "B3 rc" "$RC" 0
  expect "B3 kubelet" "$(kubelet_live)" 1.33.13
  expect "B3 node still cordoned" "$(node_unschedulable)" true
  expect "B3 no upgrade cordon mark" "$(upgrade_cordon)" ""
  $KC uncordon "$node" >/dev/null ;;
B1)
  step "B1 a cluster with no block node, ESO or Alloy walks to the target"
  r b1-plan $CLI --plan;                                      expect "B1 plan rc" "$RC" 0
  grep -qiE "node-exporter|external-secrets|alloy" "$U/b1-plan.log" && fail "B1 plan names a chart the cluster does not run" || pass "B1 no step for charts the cluster does not run"
  grep -q "target: Kubernetes 1.36.5, Cilium 1.20.2" "$U/b1-plan.log" && pass "B1 target" || fail "B1 target"
  r b1-all $CLI --all --force;                                expect "B1 --all rc" "$RC" 0
  expect "B1 node Kubernetes" "$(kubelet_live)" 1.36.5
  expect "B1 runtime" "$(runtime_live)" cri-o://1.36.7
  echo "B1 charts: $(helm_charts)"
  helm_charts | grep -qE "alloy|external-secrets|node-exporter" && fail "B1 the upgrade installed a chart" || pass "B1 no chart installed by the upgrade"
  expect "B1 node schedulable" "$(node_unschedulable)" "" ;;
B4)
  step "B4 a walk stopped at 1.34 continues in a later run"
  r b4-to $CLI --all --to 1.34 --force;                       expect "B4 --to 1.34 rc" "$RC" 0
  expect "B4 node Kubernetes" "$(kubelet_live)" 1.34.13
  r b4-again $CLI --all --to 1.34 --force;                    expect "B4 the same run again rc" "$RC" 0
  grep -qiE "nothing to do|at the target" "$U/b4-again.log" && pass "B4 the same run again changes nothing" || fail "B4 again: $(grep -m1 -E 'applied|Nothing' "$U/b4-again.log")"
  r b4-plan $CLI --plan;                                      expect "B4 plan rc" "$RC" 0
  echo "B4 next step: $(next_step)"
  r b4-all $CLI --all --force
  if [ "$RC" != 0 ] && grep -q "is not healthy before the upgrade" "$U/b4-all.log"; then
    # Right after a minor step every pod restarts, Cilium's agent included, and the
    # next Cilium step refuses until it is back. A later run goes on.
    fail "B4 --all refused right after the minor step: $(grep -m1 -o 'Cilium [0-9.]* is not healthy[^{]*' "$U/b4-all.log")"
    $KC -n kube-system rollout status ds/cilium --timeout=5m >/dev/null 2>&1
    r b4-all2 $CLI --all --force
  fi
  expect "B4 --all rc" "$RC" 0
  expect "B4 node Kubernetes" "$(kubelet_live)" 1.36.5
  bn_ok_wait && pass "B4 block node serving" || fail "B4 block node" ;;
B5)
  step "B5 a cluster installed by v0.24 is outside the ladder"
  [ -x "$U/v024" ] || { fail "B5 needs $U/v024"; finish; exit; }
  install_build "$U/v024"
  kube_install b5-kube;                                       expect "B5 v0.24 kube install" "$RC" 0
  echo "B5 installed Kubernetes $(kubelet_live)"
  install_build "${NEW:-$U/sp}"
  r b5-version $SP version;                                   expect "B5 this build runs" "$RC" 0
  r b5-plan $CLI --plan
  echo "B5 plan rc=$RC: $(grep -iE 'blocked|blocker|not on|outside|cannot|ladder|next' "$U/b5-plan.log" | head -3 | tr '\n' ' ')"
  if [ "$RC" = 0 ]; then
    echo "B5 the plan accepts this cluster: $(next_step)"
    pass "B5 plan made (first step: $(next_step))"
  else
    grep -qiE "blocked|blocker" "$U/b5-plan.log" && pass "B5 refused with a blocker" || fail "B5 refused without a named blocker"
  fi
  h=$(history_n); r b5-dry $CLI --dry-run
  expect "B5 a dry run records nothing" "$(history_n)" "$h" ;;
*) echo "unknown SCENARIO $SCENARIO"; exit 2 ;;
esac
finish
