#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Group F: other commands on a cluster that group A took to the target.
#   SCENARIO=pre   F1, F2
#   SCENARIO=post  F4, after the node was rebooted, then F5 (uninstall and install again)
. "$(dirname "$0")/lib.sh"
SCENARIO=${SCENARIO:?SCENARIO=pre|post}

case "$SCENARIO" in
pre)
  if [ "$(kubelet_live)" != 1.36.5 ]; then
    r f-walk $CLI --all --force;                              expect "F walk to the target rc" "$RC" 0
  fi
  expect "F starts at the target" "$(kubelet_live)" 1.36.5
  bn_ok_wait && pass "F block node serving at the target" || { fail "F block node at the target"; bn_diag f0; }
  step "F1 block node upgrade on the upgraded cluster"
  write_bn_config
  # same chart version, so --force re-applies it; a plain run refuses as already there
  r f1-same $SP block node upgrade -p local -c "$BNCFG"
  [ "$RC" != 0 ] && grep -q "already at chart version" "$U/f1-same.log" && pass "F1 the same version is refused without --force" || fail "F1 same version rc=$RC"
  r f1 $SP block node upgrade -p local -c "$BNCFG" --force;                    expect "F1 rc" "$RC" 0
  bn_ok_wait && pass "F1 block node serving" || { fail "F1 block node"; bn_diag f1; }

  step "F2 Alloy and ESO install again at their target versions"
  alloy_install f2-alloy;                                     expect "F2 alloy install rc" "$RC" 0
  expect "F2 alloy chart" "$(helm_chart grafana-alloy grafana-alloy | cut -d' ' -f1)" alloy-1.13.1
  r f2-eso $SP eso operator install;                          expect "F2 eso install rc" "$RC" 0
  expect "F2 eso chart" "$(helm_chart external-secrets external-secrets)" "external-secrets-2.13.0 deployed"
  fake_store three
  wait_secret three && pass "F2 ExternalSecret syncs" || fail "F2 ExternalSecret"
  r f2-plan $CLI --plan;                                      expect "F2 still at the target" "$RC" 0
  grep -qi "nothing to do" "$U/f2-plan.log" && pass "F2 plan has nothing to do" || fail "F2 plan"
  bn_started > "$U/f-started-before-reboot.txt" ;;
post)
  step "F4 the cluster comes back after a reboot"
  api_wait && pass "F4 API server answers" || fail "F4 API server"
  for _ in $(seq 1 60); do [ "$($KC get nodes -o jsonpath='{.items[0].status.conditions[?(@.type=="Ready")].status}')" = True ] && break; sleep 5; done
  expect "F4 node Ready" "$($KC get nodes -o jsonpath='{.items[0].status.conditions[?(@.type=="Ready")].status}')" True
  expect "F4 node Kubernetes" "$(kubelet_live)" 1.36.5
  expect "F4 runtime" "$(runtime_live)" cri-o://1.36.7
  bn_ok_wait && pass "F4 block node serving" || { fail "F4 block node"; bn_diag f4; }
  wait_secret three && pass "F4 ExternalSecret syncs" || fail "F4 ExternalSecret"
  r f4-plan $CLI --plan;                                      expect "F4 plan rc" "$RC" 0
  grep -qi "nothing to do" "$U/f4-plan.log" && pass "F4 still at the target" || fail "F4 plan"
  echo "F4 pods not Running: $($KC get pods -A --no-headers | grep -vcE 'Running|Completed')"

  step "F5 uninstall, then install again with this build"
  r f5-un $SP kube cluster uninstall --force;                 expect "F5 uninstall rc" "$RC" 0
  kube_install f5-kube;                                       expect "F5 install rc" "$RC" 0
  expect "F5 node Kubernetes" "$(kubelet_live)" 1.36.5
  expect "F5 runtime" "$(runtime_live)" cri-o://1.36.7
  r f5-plan $CLI --plan;                                      expect "F5 plan rc" "$RC" 0
  grep -qi "nothing to do" "$U/f5-plan.log" && pass "F5 a fresh install is at the target" || fail "F5 plan: $(grep -m2 -E 'next|steps' "$U/f5-plan.log")" ;;
*) echo "unknown SCENARIO $SCENARIO"; exit 2 ;;
esac
finish
