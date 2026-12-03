#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Scenarios that need a terminal or a change in the middle of a walk, on a cluster from
# `setup.sh full`, in this order:
#   C3  answer n at the confirmation: declined, nothing changes
#   C7  the plan changes during an --all walk: the walk stops and says why
#   E1  a single Ctrl-C during a Kubernetes step: the CLI ends and records the step
# The terminal is a tmux pane, which answers the screen's terminal queries.
. "$(dirname "$0")/lib.sh"
command -v tmux >/dev/null || sudo apt-get install -y -qq tmux >/dev/null 2>&1
command -v tmux >/dev/null && pass "tmux available" || { fail "tmux not available"; finish; exit; }
TT="tmux -L uat"
INTERACTIVE="sudo solo-provisioner --skip-hardware-checks kube cluster upgrade --experimental"

# tty_run <session> <command>: runs the command in a 200x50 tmux pane; the pane prints
# __EXIT=<rc> when it ends
tty_run() { $TT new-session -d -s "$1" -x 200 -y 50 "$2; echo __EXIT=\$?; sleep 3600"; }
pane() { $TT capture-pane -p -J -S -3000 -t "$1" 2>/dev/null | sed 's/\x1b\[[0-9;?]*[a-zA-Z]//g'; }
pane_wait() {  # pane_wait <session> <regex> <seconds>
  local _; for _ in $(seq 1 "$3"); do pane "$1" | grep -qE "$2" && return 0; sleep 1; done; return 1
}
tty_exit() { pane "$1" | grep -o '__EXIT=[0-9]*' | tail -1 | cut -d= -f2; }
cli_alive() { pgrep -f '^solo-provisioner .*kube cluster upgrade' >/dev/null; }

step "C3 answering n at the confirmation changes nothing"
h=$(history_n); cluster_sig > "$U/c3.before"
tty_run c3 "$INTERACTIVE"
if pane_wait c3 "Apply [0-9]+ cluster upgrade step" 180; then
  pass "C3 the confirmation is shown"
  $TT send-keys -t c3 n; sleep 2; $TT send-keys -t c3 Enter
  pane_wait c3 "__EXIT=" 120 && pass "C3 the run ended" || fail "C3 the run did not end"
  pane c3 > "$U/c3-pane.log"
  echo "C3 exit=$(tty_exit c3): $(grep -iE 'declined|applied|steps? applied|Cluster upgrade' "$U/c3-pane.log" | head -2 | tr '\n' ' ')"
  grep -qi "not confirmed; nothing was changed" "$U/c3-pane.log" && pass "C3 the run says it was not confirmed and changed nothing" || fail "C3 output (see c3-pane.log)"
  unchanged c3 c3.before "$h"
else
  pane c3 > "$U/c3-pane.log"; fail "C3 no confirmation shown (see c3-pane.log)"
fi
$TT kill-session -t c3 2>/dev/null

step "C7 the plan changes during an --all walk the operator confirmed"
# Only a confirmed walk is checked against the steps confirmed; --force confirms nothing.
h=$(history_n)
tty_run c7 "$INTERACTIVE --all"
if pane_wait c7 "Apply [0-9]+ cluster upgrade step" 180; then
  $TT send-keys -t c7 y; sleep 2; $TT send-keys -t c7 Enter
  # when the first step's entry is written, the second (the ESO migration) has started:
  # move metrics-server to its refresh target, so the next plan differs from the one confirmed
  for _ in $(seq 1 600); do [ "$(history_n)" -gt "$h" ] && break; sleep 1; done
  $HELM -n kube-system upgrade metrics-server metrics-server --repo https://kubernetes-sigs.github.io/metrics-server/ \
    --version 3.14.0 --reuse-values >"$U/c7-helm.log" 2>&1; expect "C7 metrics-server changed by hand" "$?" 0
  pane_wait c7 "__EXIT=" 1800 && pass "C7 the walk ended" || fail "C7 the walk did not end"
  pane c7 > "$U/c7-pane.log"
  echo "C7 exit=$(tty_exit c7): $(grep -iE 'steps? applied|plan changed|Stopped' "$U/c7-pane.log" | head -3 | tr '\n' ' ')"
  [ "$(tty_exit c7)" != 0 ] && pass "C7 the walk stopped with an error" || fail "C7 exit 0"
  grep -qi "the plan changed after it was confirmed" "$U/c7-pane.log" && pass "C7 the walk says the plan changed after it was confirmed" || fail "C7 no reason given (see c7-pane.log)"
  expect "C7 steps recorded" "$(( $(history_n) - h ))" 2
else
  pane c7 > "$U/c7-pane.log"; fail "C7 no confirmation shown (see c7-pane.log)"
fi
$TT kill-session -t c7 2>/dev/null
r c7-plan $CLI --plan
grep -A4 "Charts refresh" "$U/c7-plan.log" | grep -q metrics-server && fail "C7 the new plan still moves metrics-server" || pass "C7 the new plan leaves metrics-server out"

step "E1 a single Ctrl-C during a Kubernetes step"
walk_until '^kubernetes' || fail "E1 walk"
kube0=$(kubelet_live); h=$(history_n)
to=$(next_step | grep -oE -- '-> [0-9.]+' | head -1 | cut -d' ' -f2)
step_done() {
  [ "$(kubelet_live 2>/dev/null)" = "$to" ] && [ -z "$(node_unschedulable 2>/dev/null)" ] &&
    [ -z "$(upgrade_cordon 2>/dev/null)" ] && [ "$(services_active)" = "crio=active kubelet=active" ]
}
tty_run e1 "$INTERACTIVE"
if pane_wait e1 "Apply [0-9]+ cluster upgrade step" 180; then
  $TT send-keys -t e1 y; sleep 2; $TT send-keys -t e1 Enter
  for _ in $(seq 1 600); do pgrep -f "kubeadm upgrade apply" >/dev/null && break; sleep 1; done
  pgrep -f "kubeadm upgrade apply" >/dev/null && pass "E1 the step reached kubeadm upgrade apply" || fail "E1 never reached the apply"
  sleep 10
  t0=$(date +%s)
  $TT send-keys -t e1 C-c
  sleep 5
  pane e1 > "$U/e1-pane-after.log"
  echo "E1 5 s after Ctrl-C: cli=$(cli_alive && echo running || echo gone) pane_exit=$(tty_exit e1) kubeadm=$(pgrep -f 'kubeadm upgrade apply' >/dev/null && echo running || echo gone)"
  for _ in $(seq 1 240); do if ! cli_alive || step_done; then break; fi; sleep 5; done
  echo "E1 $(( $(date +%s) - t0 )) s after Ctrl-C: cli=$(cli_alive && echo running || echo gone) step_done=$(step_done && echo yes || echo no)"
  # the steps after the uncordon take seconds, so 3 minutes is plenty to exit
  for _ in $(seq 1 180); do cli_alive || break; sleep 1; done
  echo "E1 $(( $(date +%s) - t0 )) s after Ctrl-C: cli=$(cli_alive && echo running || echo gone); kubelet $kube0 -> $(kubelet_live) (recorded $(kubelet_rec)); unschedulable=$(node_unschedulable) mark=$(upgrade_cordon) $(services_active)"
  cli_alive && fail "E1 the CLI still runs 3 min after the step finished" || pass "E1 the CLI ended after Ctrl-C"
  # whether the step finished or was stopped, the run must leave an entry for it
  expect "E1 entries the interrupted run recorded" "$(( $(history_n) - h ))" 1
  pane e1 > "$U/e1-pane.log"
else
  pane e1 > "$U/e1-pane.log"; fail "E1 no confirmation shown (see e1-pane.log)"
fi
$TT kill-session -t e1 2>/dev/null
api_wait && pass "E1 API server answers" || fail "E1 API server"
r e1-rerun $CLI --force
echo "E1 re-run rc=$RC: $(sed 's/\x1b\[[0-9;]*m//g' "$U/e1-rerun.log" | grep -m1 -E 'applied|Nothing to do|blocked|failed' | sed 's/^ *//')"
# the interrupted step may have finished, so the re-run may have applied the next step
expect "E1 kubelet after the re-run matches the record" "$(kubelet_live)" "$(kubelet_rec)"
expect "E1 node schedulable" "$(node_unschedulable)" ""
expect "E1 services" "$(services_active)" "crio=active kubelet=active"
bn_ok_wait && pass "E1 block node serving" || fail "E1 block node"
$TT kill-server 2>/dev/null
finish
