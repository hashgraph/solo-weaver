#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Group D: a step fails part way. SCENARIO=D1|D2|D4|D5|D6|D7|D8 on a cluster from
# `setup.sh full`. Each scenario causes the failure from outside the provisioner, checks
# what is left behind, removes the cause and checks a re-run recovers.
. "$(dirname "$0")/lib.sh"
SCENARIO=${SCENARIO:?SCENARIO=D1..D8}

# after_failure <id>: what every failed Kubernetes step must leave behind
after_failure() {
  expect "$1 node schedulable" "$(node_unschedulable)" ""
  expect "$1 upgrade cordon mark" "$(upgrade_cordon)" ""
  expect "$1 services" "$(services_active)" "crio=active kubelet=active"
  api_wait && pass "$1 API server answers" || fail "$1 API server"
  bn_ok_wait && pass "$1 block node serving" || fail "$1 block node"
  expect "$1 kubeadm record matches the disk" "v$(sw_ver kubeadm)" "$(sudo $BIN/kubeadm version -o short 2>&1)"
}

case "$SCENARIO" in
D1)
  step "D1 the target binaries cannot be downloaded: refused before any change"
  walk_until '^kubernetes' || fail "D1 walk"
  cluster_sig > "$U/d1.before"; kube0=$(sudo $BIN/kubeadm version -o short 2>&1)
  echo "127.0.0.1 dl.k8s.io" | sudo tee -a /etc/hosts >/dev/null
  r d1 $CLI --force
  [ "$RC" != 0 ] && pass "D1 the step failed (rc=$RC)" || fail "D1 rc=0"
  expect "D1 outcome" "$(last_outcome)" failed
  diff "$U/d1.before" <(cluster_sig) >/dev/null && pass "D1 cluster unchanged" || fail "D1 cluster changed"
  expect "D1 kubeadm untouched" "$(sudo $BIN/kubeadm version -o short 2>&1)" "$kube0"
  after_failure D1
  sudo sed -i '/127.0.0.1 dl.k8s.io/d' /etc/hosts
  r d1-rerun $CLI --force;                                    expect "D1 re-run rc" "$RC" 0
  expect "D1 re-run reaches 1.33.13" "$(kubelet_live)" 1.33.13 ;;
D2)
  step "D2 kubeadm upgrade apply fails: the node keeps its version and is not cordoned"
  walk_until '^kubernetes' || fail "D2 walk"
  $KC -n kube-system get cm kubeadm-config -o jsonpath='{.data.ClusterConfiguration}' > "$U/kubeadm-clusterconfig.yaml"
  $KC -n kube-system patch cm kubeadm-config --type merge -p '{"data":{"ClusterConfiguration":"apiVersion: kubeadm.k8s.io/v1beta4\nkind: ClusterConfiguration\nkubernetesVersion: not-a-version\n"}}' >/dev/null
  r d2 $CLI --force
  [ "$RC" != 0 ] && pass "D2 the step failed (rc=$RC)" || fail "D2 rc=0"
  grep -qi "kubeadm" "$U/d2.log" && pass "D2 the error names kubeadm" || fail "D2 error text"
  expect "D2 outcome" "$(last_outcome)" failed
  expect "D2 kubelet kept" "$(kubelet_live)" 1.33.4
  after_failure D2
  $KC -n kube-system patch cm kubeadm-config --type merge \
    -p "$(python3 -c 'import json,sys;print(json.dumps({"data":{"ClusterConfiguration":open(sys.argv[1]).read()}}))' "$U/kubeadm-clusterconfig.yaml")" >/dev/null
  expect "D2 kubeadm-config restored" "$($KC -n kube-system get cm kubeadm-config -o jsonpath='{.data.ClusterConfiguration}' | awk '/^kubernetesVersion/{print $2}')" v1.33.4
  sudo grep -iE "not-a-version|kubernetesVersion" $LOGS/*.log 2>/dev/null | tail -2 | cut -c1-200
  r d2-rerun $CLI --force;                                    expect "D2 re-run rc" "$RC" 0
  expect "D2 re-run reaches 1.33.13" "$(kubelet_live)" 1.33.13 ;;
D4)
  step "D4 the node is not healthy after the swap: the failure handler restores it"
  walk_until '^kubernetes' || fail "D4 walk"
  bg d4 $CLI --force
  # The health gate needs no kube-proxy DaemonSet. Create one once the step is past its
  # pre-check, so the gate times out and the failure handler runs.
  wait_log d4 'step_id=(cordon-node|stop-node-services)' 900 && pass "D4 the step reached the node swap" || fail "D4 never reached the swap"
  { echo "apiVersion: apps/v1"; echo "kind: DaemonSet"; echo "metadata: {name: kube-proxy, namespace: kube-system}"
    echo "spec:"; echo "  selector: {matchLabels: {app: uat-fake-kube-proxy}}"
    echo "  template:"; echo "    metadata: {labels: {app: uat-fake-kube-proxy}}"
    echo "    spec: {containers: [{name: pause, image: registry.k8s.io/pause:3.10}]}"; } > "$U/fake-kube-proxy.yaml"
  for _ in $(seq 1 60); do $KC apply -f "$U/fake-kube-proxy.yaml" >/dev/null 2>&1 && break; sleep 5; done
  bg_wait d4
  [ "$RC" != 0 ] && pass "D4 the step failed (rc=$RC)" || fail "D4 rc=0"
  grep -q "kube-proxy DaemonSet exists" "$U/d4.log" && pass "D4 the error names the kube-proxy DaemonSet" || fail "D4 error text"
  expect "D4 outcome" "$(last_outcome)" failed
  after_failure D4
  expect "D4 kubelet record matches the disk" "$(sw_ver kubelet)" "$(sudo $BIN/kubelet --version 2>&1 | awk '{print $2}' | tr -d v)"
  $KC -n kube-system delete ds kube-proxy --wait=false >/dev/null
  r d4-rerun $CLI --force;                                    expect "D4 re-run rc" "$RC" 0
  echo "D4 re-run: $(grep -m1 -E 'applied|Nothing to do' "$U/d4-rerun.log" | sed 's/^ *//'); next step: $(next_step)" ;;
D5)
  step "D5 cilium upgrade fails: the hint says how to go back"
  walk_until '^cilium' || fail "D5 walk"
  deny_webhook uat-deny-cilium UPDATE daemonsets kube-system k8s-app=cilium
  r d5 $CLI --force
  [ "$RC" != 0 ] && pass "D5 the step failed (rc=$RC)" || fail "D5 rc=0"
  grep -qiE "cilium upgrade|go back|rollback" "$U/d5.log" && pass "D5 the hint gives the way back" || fail "D5 hint"
  expect "D5 outcome" "$(last_outcome)" failed
  remove_webhook uat-deny-cilium
  echo "D5 cilium release: $(helm_chart kube-system cilium)"
  if helm_chart kube-system cilium | grep -q failed; then
    # The chart moved but the agent did not: the plan names the mismatch.
    r d5-plan $CLI --plan
    [ "$RC" != 0 ] && grep -q "cilium-mismatch" "$U/d5-plan.log" && pass "D5 plan blocked: cilium-mismatch" || fail "D5 plan rc=$RC"
    $HELM -n kube-system rollback cilium --wait --timeout 5m >"$U/d5-rollback.log" 2>&1; expect "D5 rollback rc" "$?" 0
  fi
  # The Cilium pre-check refuses while the operator or agents roll out; wait first.
  $KC -n kube-system rollout status ds/cilium --timeout=5m >/dev/null 2>&1
  $KC -n kube-system rollout status deploy/cilium-operator --timeout=5m >/dev/null 2>&1
  api_wait && pass "D5 API server answers" || fail "D5 API server"
  bn_ok_wait && pass "D5 block node serving" || fail "D5 block node"
  r d5-rerun $CLI --force;                                    expect "D5 re-run rc" "$RC" 0
  grep -q "1 step applied (applied)" "$U/d5-rerun.log" && pass "D5 re-run applied the Cilium step" || fail "D5 re-run output" ;;
D6)
  step "D6 the new node-exporter chart fails to install after the old one is removed"
  next_step | grep -qi '^node-exporter' && pass "D6 next step is the node-exporter swap" || fail "D6 next step: $(next_step)"
  deny_webhook uat-deny-ne CREATE daemonsets node-exporter
  r d6 $CLI --force
  [ "$RC" != 0 ] && pass "D6 the step failed (rc=$RC)" || fail "D6 rc=0"
  expect "D6 outcome" "$(last_outcome)" failed
  remove_webhook uat-deny-ne
  grep -iE "then run|hint|helm" "$U/d6.log" | head -3
  echo "D6 node-exporter release: $(helm_chart node-exporter node-exporter)"
  if helm_chart node-exporter node-exporter | grep -q failed; then
    r d6-plan $CLI --plan
    [ "$RC" != 0 ] && grep -q "release-not-deployed" "$U/d6-plan.log" && pass "D6 plan blocked: release-not-deployed" || fail "D6 plan rc=$RC"
    $HELM -n node-exporter uninstall node-exporter --wait >"$U/d6-uninstall.log" 2>&1; expect "D6 failed release removed" "$?" 0
  fi
  next_step | grep -qiE '^node-exporter .*chart replacement' && pass "D6 the next plan finishes the swap: $(next_step)" || fail "D6 next step: $(next_step)"
  r d6-rerun $CLI --force;                                    expect "D6 re-run rc" "$RC" 0
  expect "D6 community chart deployed" "$(helm_chart node-exporter node-exporter)" "prometheus-node-exporter-4.59.0 deployed" ;;
D7)
  step "D7 a chart upgrade fails: the failed release blocks the plan until rolled back"
  r d7-walk $CLI --all --to 1.35 --force;                     expect "D7 walk to 1.35 rc" "$RC" 0
  next_step | grep -qi '^metallb' && pass "D7 next step is MetalLB" || fail "D7 next step: $(next_step)"
  deny_webhook uat-deny-metallb UPDATE deployments,daemonsets metallb-system
  r d7 $CLI --force
  [ "$RC" != 0 ] && pass "D7 the step failed (rc=$RC)" || fail "D7 rc=0"
  remove_webhook uat-deny-metallb
  echo "D7 metallb release: $(helm_chart metallb-system metallb)"
  r d7-plan $CLI --plan
  if helm_chart metallb-system metallb | grep -q failed; then
    [ "$RC" != 0 ] && grep -q "release-not-deployed" "$U/d7-plan.log" && pass "D7 plan blocked: release-not-deployed" || fail "D7 plan rc=$RC"
    $HELM -n metallb-system rollback metallb --wait --timeout 3m >"$U/d7-rollback.log" 2>&1; expect "D7 rollback rc" "$?" 0
  else
    pass "D7 release left deployed; the plan offers the step again"
  fi
  next_step | grep -qi '^metallb' && pass "D7 plan offers the MetalLB step again" || fail "D7 next step: $(next_step)"
  r d7-rerun $CLI --force;                                    expect "D7 re-run rc" "$RC" 0
  expect "D7 MetalLB upgraded" "$(helm_chart metallb-system metallb)" "metallb-0.16.1 deployed" ;;
D8)
  step "D8 the state record cannot be written: the step works and says so"
  next_step | grep -qi '^node-exporter' || fail "D8 next step: $(next_step)"
  sudo chattr +i $ST/cluster.yaml
  r d8 $CLI --force
  sudo chattr -i $ST/cluster.yaml
  expect "D8 rc" "$RC" 0
  grep -qiE "not (recorded|persisted|written)|could not (record|write)" "$U/d8.log" && pass "D8 the output warns the record failed" || fail "D8 no warning"
  last_entry | grep -q "notPersisted: true" && pass "D8 entry marked not persisted" || fail "D8 entry: $(last_entry | grep -iE 'persist' | head -2)"
  expect "D8 node-exporter swapped" "$(helm_chart node-exporter node-exporter)" "prometheus-node-exporter-4.59.0 deployed"
  r d8-next $CLI --force;                                     expect "D8 next run rc" "$RC" 0
  expect "D8 next run records node-exporter" "$(relver_of node-exporter)" "4.59.0/deployed" ;;
*) echo "unknown SCENARIO $SCENARIO"; exit 2 ;;
esac
bn_ok_wait && pass "$SCENARIO block node serving at the end" || fail "$SCENARIO block node at the end"
finish
