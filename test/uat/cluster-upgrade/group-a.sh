#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Group A: the main path, v0.35 -> Kubernetes 1.36.5 / Cilium 1.20.2, on a cluster from
# `setup.sh full`. Measures how long the block node is unreachable at each step.
. "$(dirname "$0")/lib.sh"
TARGET_LINE="target: Kubernetes 1.36.5, Cilium 1.20.2"
WANT_CHARTS="alloy-1.13.1 block-node-server-0.26.0 cilium-1.20.2 external-secrets-2.13.0 metallb-0.16.1 metrics-server-3.14.0 prometheus-node-exporter-4.59.0 prometheus-operator-crds-32.0.1"
: > "$DOWNTIME"
probe_start || fail "A probe could not start"
trap probe_stop EXIT

step "A1 the plan lists every step and takes no lock"
r a1 $CLI --plan;                                             expect "A1 plan rc" "$RC" 0
expect "A1 steps" "$(plan_steps "$U/a1.log")" 11
grep -q "$TARGET_LINE" "$U/a1.log" && pass "A1 $TARGET_LINE" || fail "A1 target line"
sudo flock -n $ST/.cluster.lock sleep 30 >/dev/null 2>&1 &
sleep 2
r a1-locked $CLI --plan;                                      expect "A1 plan while the cluster lock is held" "$RC" 0
sudo pkill -f "flock -n $ST/.cluster.lock" 2>/dev/null
for _ in $(seq 1 40); do sudo flock -n $ST/.cluster.lock true && break; sleep 1; done

step "A2 a dry run checks the next step and changes nothing"
h=$(history_n); cluster_sig > "$U/a2.before"
r a2 $CLI --dry-run;                                          expect "A2 dry-run rc" "$RC" 0
grep -q "^Next step:" "$U/a2.log" && ! grep -q "\[failed\]" "$U/a2.log" && pass "A2 next step and its checks" || fail "A2 output"
unchanged a2 a2.before "$h"

step "A3/A4 one step per run, through the first minor Kubernetes step"
done_minor=0
for i in 1 2 3 4 5 6 7; do
  h=$(history_n)
  timed a3-$i $CLI --force
  expect "A3.$i rc" "$RC" 0
  [ "$RC" != 0 ] && break
  hop=$(grep -m1 -E '^ +1\. ' "$U/a3-$i.log" | sed 's/^ *1\. *//; s/  */ /g')
  grep -q "1 step applied (applied)" "$U/a3-$i.log" && pass "A3.$i applied one step: $hop" || fail "A3.$i output"
  expect "A3.$i one history entry" "$(( $(history_n) - h ))" 1
  expect "A3.$i outcome" "$(last_outcome)" succeeded
  expect "A3.$i recorded kubelet matches the node" "$(kubelet_rec)" "$(kubelet_live)"
  expect "A3.$i node schedulable" "$(node_unschedulable)" ""
  bn_ok_wait && pass "A3.$i block node serving" || fail "A3.$i block node"
  restarted=$(tail -1 "$DOWNTIME" | grep -o 'bn-restarted=[a-z]*' | cut -d= -f2)
  case "$hop" in
    node-exporter*) expect "A3.$i node-exporter on the community chart" "$(helm_chart node-exporter node-exporter)" "prometheus-node-exporter-4.59.0 deployed" ;;
    external-secrets*) expect "A3.$i ESO migrated" "$(helm_chart external-secrets external-secrets)" "external-secrets-2.13.0 deployed"
                       wait_secret one && pass "A3.$i ExternalSecret still syncs" || fail "A3.$i ExternalSecret" ;;
    [Kk]ubernetes*"-> 1.33.13"*)
      expect "A4 patch hop keeps the block node container" "$restarted" no
      bk=$(sudo find $SB/backup -maxdepth 1 -name 'cri-o-before-*' | head -1)
      [ -n "$bk" ] && pass "A4 cri-o backup at $bk" || fail "A4 no cri-o backup"
      expect "A4 backup keeps no cri-o binary" "$(sudo find "$bk" -type f -path '*/bin/*' 2>/dev/null | wc -l | tr -d ' ')" 0
      [ "$(sudo find "$bk" -type f 2>/dev/null | wc -l | tr -d ' ')" -gt 0 ] && pass "A4 backup keeps the old config files" || fail "A4 backup empty"
      sudo grep -rqi "re-apply any change" $LOGS/ && pass "A4 warned about the config backup" || fail "A4 no backup warning" ;;
    [Kk]ubernetes*"-> 1.34.13"*)
      expect "A3.$i minor hop restarts the block node container" "$restarted" yes
      expect "A3.$i runtime on the new cri-o minor" "$(runtime_live | cut -d/ -f3 | cut -d. -f1-2)" 1.34
      done_minor=1; break ;;
  esac
done
expect "A3 reached the first minor Kubernetes step" "$done_minor" 1

step "A5 --all --to 1.35 stops at Kubernetes 1.35"
h=$(history_n)
timed a5 $CLI --all --to 1.35 --force
expect "A5 rc" "$RC" 0
grep -q "applied (walked)" "$U/a5.log" && pass "A5 walked: $(grep -m1 'applied (walked)' "$U/a5.log" | sed 's/^ *//')" || fail "A5 output"
expect "A5 node Kubernetes" "$(kubelet_live)" 1.35.10
steps=$(grep -cE '^ +[0-9]+\. ' "$U/a5.log"); entries=$(( $(history_n) - h ))
[ "$entries" -ge "$steps" ] && pass "A5 $entries history entries for $steps steps" || fail "A5 entries=$entries steps=$steps"
r a5-next $CLI --plan
grep -E '\[next\]' "$U/a5-next.log" | grep -qi "metallb" && pass "A5 next step is the MetalLB step 1.36 needs" || fail "A5 next step: $(grep -E '\[next\]' "$U/a5-next.log")"

step "A6 --all walks the rest to the target"
h=$(history_n)
timed a6 $CLI --all --force
expect "A6 rc" "$RC" 0
grep -q "The cluster is at the target (Kubernetes 1.36.5, Cilium 1.20.2)" "$U/a6.log" && pass "A6 at the target" || fail "A6 target"
steps=$(grep -cE '^ +[0-9]+\. ' "$U/a6.log"); entries=$(( $(history_n) - h ))
[ "$entries" -ge "$steps" ] && [ "$entries" -le $((steps + 1)) ] && pass "A6 $entries history entries for $steps steps" || fail "A6 entries=$entries steps=$steps"

step "A7 a run at the target changes nothing"
h=$(history_n)
r a7 $CLI --force;                                            expect "A7 rc" "$RC" 0
grep -q "Nothing to do" "$U/a7.log" && pass "A7 nothing to do" || fail "A7 output"
expect "A7 action history" "$(history_n)" "$h"
r a7-json $CLI --force --output json;                         expect "A7 json rc" "$RC" 0
tail -1 "$U/a7-json.log" | python3 -c 'import json,sys;d=json.loads(sys.stdin.read());assert d["type"]=="upgrade" and d["outcome"]=="at-target",d' \
  && pass "A7 JSON ends with the upgrade result" || fail "A7 JSON"

step "A8 the cluster, the host and the records are at the target"
expect "A8 node Kubernetes" "$(kubelet_live)" 1.36.5
expect "A8 runtime" "$(runtime_live)" cri-o://1.36.7
expect "A8 charts" "$(helm_charts)" "$WANT_CHARTS"
for b in kubeadm kubelet kubectl; do expect "A8 $b record" "$(sw_ver $b)" 1.36.5; done
expect "A8 cri-o record" "$(sw_ver crio)" 1.36.7
expect "A8 kubeadm on disk" "$(sudo $BIN/kubeadm version -o short 2>&1)" v1.36.5
expect "A8 kubelet record in cluster.yaml" "$(kubelet_rec)" 1.36.5
for kv in metallb=0.16.1 metrics-server=3.14.0 external-secrets=2.13.0 alloy=1.13.1 prometheus-operator-crds=32.0.1 node-exporter=4.59.0 cilium=1.20.2; do
  expect "A8 cluster.yaml ${kv%%=*}" "$(relver_of "${kv%%=*}")" "${kv#*=}/deployed"
done
expect "A8 node schedulable" "$(node_unschedulable)" ""
fake_store two
wait_secret two && pass "A8 ExternalSecret still syncs" || fail "A8 ExternalSecret"
bn_ok_wait && pass "A8 block node serving" || fail "A8 block node"

step "downtime per step (block node service / API server: total down seconds / longest gap)"
cat "$DOWNTIME"
finish
