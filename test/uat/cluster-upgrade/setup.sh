#!/bin/bash
# SPDX-License-Identifier: Apache-2.0
#
# Builds the starting cluster for a scenario: a fresh VM installed by an old release,
# then this build self-installed over it.
#   setup.sh full   v0.35 cluster + block node + ESO + Alloy (the default start)
#   setup.sh bare   v0.35 cluster only
# Needs the old release at $OLD (default $U/v035) and this build at $NEW (default $U/sp).
. "$(dirname "$0")/lib.sh"
PROFILE=${1:-full}
OLD=${OLD:-$U/v035}
NEW=${NEW:-$U/sp}
[ -x "$OLD" ] && [ -x "$NEW" ] || { echo "setup: need $OLD and $NEW"; exit 2; }

step "setup ($PROFILE): installed by $(basename "$OLD"), then this build"
install_build "$OLD"
kube_install s-kube;                                          expect "setup old kube install" "$RC" 0
if [ "$PROFILE" = full ]; then
  write_bn_config
  r s-bn $SP block node install -p local -c "$BNCFG";         expect "setup old block node install" "$RC" 0
  r s-eso $SP eso operator install;                           expect "setup old eso install" "$RC" 0
  alloy_install s-alloy;                                      expect "setup old alloy install" "$RC" 0
fi
install_build "$NEW"
r s-version $SP version;                                      expect "setup this build runs (startup migrations)" "$RC" 0
if [ "$PROFILE" = full ]; then
  alloy_install s-record;                                     expect "setup alloy re-run with this build records the cluster" "$RC" 0
  fake_store one
  wait_secret one && pass "setup ExternalSecret synced" || fail "setup ExternalSecret"
  bn_ok_wait && pass "setup block node serving" || fail "setup block node"
fi
expect "setup node Kubernetes" "$(kubelet_live)" 1.33.4
finish
