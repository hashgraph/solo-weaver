#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Group C: the feature gate, the lock, confirmation and refused input, on a cluster from
# `setup.sh full`. Only C4 changes the cluster, and it runs last. Declining the
# confirmation is checked by hand: under `script` the prompt waits for a terminal reply.
. "$(dirname "$0")/lib.sh"
RAW="sudo solo-provisioner --skip-hardware-checks"
ENVVAR=SOLO_PROVISIONER_ENABLE_KUBE_CLUSTER_UPGRADE
h0=$(history_n); cluster_sig > "$U/c.before"

step "C1 the feature gate"
r c1-off $RAW --non-interactive kube cluster upgrade --plan
[ "$RC" != 0 ] && grep -qi "experimental feature" "$U/c1-off.log" && pass "C1 refused without an opt-in" || fail "C1 without opt-in rc=$RC"
grep -q "$ENVVAR" "$U/c1-off.log" && pass "C1 the refusal names $ENVVAR" || fail "C1 refusal text"
r c1-env sudo env $ENVVAR=1 solo-provisioner --skip-hardware-checks --non-interactive kube cluster upgrade --plan
expect "C1 the env var opts in" "$RC" 0
r c1-kill sudo env $ENVVAR=0 solo-provisioner --skip-hardware-checks --non-interactive kube cluster upgrade --plan --experimental
[ "$RC" != 0 ] && pass "C1 $ENVVAR=0 wins over --experimental" || fail "C1 kill switch rc=$RC"

step "C5 refused flags and combinations"
for f in rollback continue; do
  r c5-$f $CLI --force --$f-on-error
  [ "$RC" != 0 ] && grep -q "supports only --stop-on-error" "$U/c5-$f.log" && pass "C5 --$f-on-error refused" || fail "C5 --$f-on-error rc=$RC"
done
for combo in "--plan --all" "--plan --dry-run" "--dry-run --all"; do
  label=c5-$(echo "$combo" | tr -d ' -')
  r "$label" $CLI $combo
  [ "$RC" != 0 ] && pass "C5 $combo refused" || fail "C5 $combo rc=$RC"
done
r c5-to $CLI --plan --to 1.40
[ "$RC" != 0 ] && pass "C5 --to beyond the catalog refused" || fail "C5 --to 1.40 rc=$RC"

step "C2 a held cluster lock refuses the run at once"
sudo flock -n $ST/.cluster.lock sleep 60 >/dev/null 2>&1 &
sleep 2
r c2 $CLI --force
sudo pkill -f "flock -n $ST/.cluster.lock" 2>/dev/null
for _ in $(seq 1 70); do sudo flock -n $ST/.cluster.lock true && break; sleep 1; done
[ "$RC" != 0 ] && grep -qiE "held by pid|being modified" "$U/c2.log" && pass "C2 refused, naming the holder" || fail "C2 rc=$RC"

step "C6 an API server that does not answer: one blocker, nothing read"
sudo mv /etc/kubernetes/manifests/kube-apiserver.yaml /tmp/uat/kube-apiserver.yaml
for _ in $(seq 1 60); do api_ok || break; sleep 2; done
api_ok && fail "C6 the API server is still up" || pass "C6 the API server is down"
r c6 $CLI --plan
[ "$RC" != 0 ] && grep -q "not-observed" "$U/c6.log" && pass "C6 plan blocked: not-observed" || fail "C6 rc=$RC"
r c6-apply $CLI --force
[ "$RC" != 0 ] && pass "C6 apply refused" || fail "C6 apply rc=$RC"
sudo mv /tmp/uat/kube-apiserver.yaml /etc/kubernetes/manifests/kube-apiserver.yaml
api_wait && pass "C6 the API server is back" || fail "C6 API server did not come back"

step "C4 JSON on a terminal needs --force; without a terminal the run applies"
script -qfec "$RAW kube cluster upgrade --experimental --output json" /dev/null > "$U/c4-json.log" 2>&1 < /dev/null; RC=$?
[ "$RC" != 0 ] && grep -q -- "--force" "$U/c4-json.log" && pass "C4 JSON on a terminal refused without --force" || fail "C4 json rc=$RC"
unchanged c-nochange c.before "$h0"
r c4 $RAW --non-interactive kube cluster upgrade --experimental
expect "C4 rc" "$RC" 0
grep -q "1 step applied (applied)" "$U/c4.log" && pass "C4 applied one step without asking" || fail "C4 output"
finish
