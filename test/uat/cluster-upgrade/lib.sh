# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash disable=SC2034  # the variables are for the scripts that source this file
#
# Shared helpers for the cluster upgrade UAT scripts. Sourced on the VM; see
# docs/dev/cluster-upgrade-uat.md. Each check prints one PASS or FAIL line, and every
# command's full output goes to $U/<label>.log.
set -u

U=${UAT_DIR:-/tmp/uat}
mkdir -p "$U"
CFG=/mnt/solo-weaver/test/config/config.yaml
SB=/opt/solo/weaver/sandbox
BIN=$SB/bin
ST=/opt/solo/weaver/state
LOGS=/opt/solo/weaver/logs
SP="sudo solo-provisioner --skip-hardware-checks --non-interactive"
CLI="$SP kube cluster upgrade --experimental"
KC="sudo /usr/local/bin/kubectl --kubeconfig /etc/kubernetes/admin.conf"
HELM="sudo $BIN/helm --kubeconfig /etc/kubernetes/admin.conf"
FAILS=0

# ---- results ----
step() { echo; echo "=== $* ==="; }
pass() { echo "PASS $*"; }
fail() { echo "FAIL $*"; FAILS=$((FAILS + 1)); }
expect() { [ "$2" = "$3" ] && pass "$1 = $3" || fail "$1: want '$3', got '$2'"; }  # label got want
# r <label> <cmd...>: runs the command, logs to $U/<label>.log, sets RC
r() {
  local label=$1; shift
  local t0; t0=$(date +%s)
  "$@" >"$U/$label.log" 2>&1; RC=$?
  echo "[$label] rc=$RC ($(( $(date +%s) - t0 ))s)"
}
finish() { echo; echo "FAILS=$FAILS"; [ "$FAILS" = 0 ]; }

# ---- installs ----
install_build() {  # $1 = provisioner binary on the VM
  sudo groupadd -g 2500 weaver 2>/dev/null || true
  sudo useradd -r -u 2500 -g 2500 -m -d /home/weaver -s /usr/sbin/nologin weaver 2>/dev/null || true
  # shellcheck disable=SC2024  # the log belongs to the user running the UAT
  sudo "$1" install >"$U/self-install-$(basename "$1").log" 2>&1; echo "self-install $(basename "$1") rc=$?"
  solo-provisioner version 2>&1 | head -1
}
node_ip() { $KC get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}'; }
kube_install() { r "$1" $SP kube cluster install --profile local --node-type block -c "$CFG"; }
BNCFG=$U/bn-config.yaml
write_bn_config() {
  sudo mkdir -p /mnt/fast-storage
  cat > "$BNCFG" <<EOF
blockNode:
  namespace: "block-node"
  release: "block-node"
  chart: "oci://ghcr.io/hiero-ledger/hiero-block-node/block-node-server"
  version: "0.26.0"
  storage:
    basePath: "/mnt/fast-storage"
EOF
}
# Alloy refuses remotes that do not answer; stand in for Prometheus and Loki on the node.
fake_remotes() {
  local p
  for p in 9090 3100; do
    ss -ltn | grep -q ":$p " || sudo systemd-run --quiet --unit="uat-fake-remote-$p" python3 -m http.server "$p" --bind 0.0.0.0 --directory /tmp >/dev/null 2>&1
  done
  sleep 1
}
alloy_install() {  # $1 = label
  fake_remotes
  $KC create ns grafana-alloy --dry-run=client -o yaml | $KC apply -f - >/dev/null
  $KC -n grafana-alloy create secret generic grafana-alloy-secrets \
    --from-literal=PROMETHEUS_PASSWORD_LOCAL=dev --from-literal=LOKI_PASSWORD_LOCAL=dev \
    --dry-run=client -o yaml | $KC apply -f - >/dev/null
  local ip; ip=$(node_ip)
  r "$1" $SP alloy cluster install \
    --add-prometheus-remote=name=local,url=http://$ip:9090/api/v1/write,username=admin \
    --add-loki-remote=name=local,url=http://$ip:3100/loki/api/v1/push,username=admin --cluster-name=uat
}
# An ExternalSecret over a fake store, so ESO can be checked without a vault.
fake_store() {  # $1 = the secret value
  cat <<EOF | $KC apply -f - >/dev/null
apiVersion: v1
kind: Namespace
metadata: {name: uat}
---
apiVersion: external-secrets.io/v1
kind: SecretStore
metadata: {name: fake, namespace: uat}
spec:
  provider:
    fake:
      data:
      - key: db-pass
        value: "$1"
---
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata: {name: db, namespace: uat}
spec:
  refreshInterval: 10s
  secretStoreRef: {name: fake, kind: SecretStore}
  target: {name: db}
  data:
  - secretKey: password
    remoteRef: {key: db-pass}
EOF
}
es_ready() { $KC -n uat get externalsecret db -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null; }
secret_val() { $KC -n uat get secret db -o jsonpath='{.data.password}' 2>/dev/null | base64 -d 2>/dev/null; }
wait_secret() { local i; for i in $(seq 1 40); do [ "$(secret_val)" = "$1" ] && return 0; sleep 3; done; return 1; }

# ---- cluster facts ----
kubelet_live() { $KC get nodes -o jsonpath='{.items[0].status.nodeInfo.kubeletVersion}' | tr -d v; }
kubelet_rec() { sudo awk '$1=="kubeletVersion:"{print $2; exit}' $ST/cluster.yaml | tr -d '"'; }
runtime_live() { $KC get nodes -o jsonpath='{.items[0].status.nodeInfo.containerRuntimeVersion}'; }
node_unschedulable() { $KC get nodes -o jsonpath='{.items[0].spec.unschedulable}'; }
helm_chart() { $HELM -n "$1" list -o json 2>/dev/null | python3 -c "import json,sys;[print(r['chart']+' '+r['status']) for r in json.load(sys.stdin) if r['name']=='$2']"; }
helm_charts() { $HELM list -A -o json 2>/dev/null | python3 -c 'import json,sys;print(" ".join(sorted(r["chart"] for r in json.load(sys.stdin))))'; }
cluster_sig() {  # releases and kubelet, to show a run changed nothing
  $HELM list -A -o json 2>/dev/null | python3 -c 'import json,sys;[print(r["namespace"],r["name"],r["chart"],r["revision"],r["status"]) for r in sorted(json.load(sys.stdin),key=lambda r:(r["namespace"],r["name"]))]'
  $KC get nodes -o jsonpath='{.items[0].status.nodeInfo.kubeletVersion} {.items[0].spec.unschedulable}{"\n"}'
}
sw_ver() { sudo awk -v k="$1" '$1==k":"{f=1;next} f&&$1=="version:"{print $2;exit}' $ST/system.yaml | tr -d '"'; }
history_n() { sudo grep -c 'timestamp:' $ST/action_history.yaml 2>/dev/null || echo 0; }
last_entry() { sudo awk 'BEGIN{RS="---\n"} {last=$0} END{print last}' $ST/action_history.yaml; }
last_outcome() { last_entry | awk '$1=="outcome:"{print $2}' | head -1; }
unchanged() {  # unchanged <label> <before-file> <history count before>
  cluster_sig > "$U/$1.after" 2>&1
  diff "$U/$2" "$U/$1.after" >/dev/null && pass "$1 cluster unchanged" || { fail "$1 changed"; diff "$U/$2" "$U/$1.after" | head -8; }
  expect "$1 action history" "$(history_n)" "$3"
}
plan_steps() { grep -cE '^ +(\[next\] +)?[0-9]+\. ' "$1"; }

# ---- the block node ----
bn_ok() {
  local phase ip ports p bad=0
  phase=$($KC -n block-node get pods -o jsonpath='{.items[0].status.phase}' 2>/dev/null)
  ip=$($KC -n block-node get svc -o jsonpath='{.items[0].spec.clusterIP}' 2>/dev/null)
  ports=$($KC -n block-node get svc -o jsonpath='{.items[0].spec.ports[*].port}' 2>/dev/null)
  for p in $ports; do timeout 3 bash -c "</dev/tcp/$ip/$p" 2>/dev/null || bad=$((bad+1)); done
  [ "$phase" = Running ] && [ -n "$ports" ] && [ "$bad" = 0 ]
}
bn_ok_wait() { local i; for i in $(seq 1 60); do bn_ok && return 0; sleep 5; done; return 1; }
# bn_diag <label>: what the block node looks like, for a check that failed
bn_diag() {
  { $KC -n block-node get pods,svc,endpoints -o wide; $KC -n block-node describe pods | tail -40
    $KC -n block-node logs --all-containers --tail=60 -l app.kubernetes.io/instance=block-node; } > "$U/$1-bn-diag.log" 2>&1
  echo "$1 block node diagnostics in $1-bn-diag.log"
}
bn_started() { $KC -n block-node get pods -o jsonpath='{.items[0].status.containerStatuses[0].state.running.startedAt}' 2>/dev/null; }

# ---- downtime probe ----
# Once a second: can a TCP connection reach the block node service, and does the API
# server answer? One line per second in $U/probe.log: <epoch> <bn 0|1> <api 0|1>.
# The service address is read once, so the probe needs no API server while it runs.
# It runs its own copy of kubectl: a running binary cannot be replaced, and a Kubernetes
# step replaces the sandbox kubectl.
probe_start() {
  local ip port
  sudo cp $BIN/kubectl "$U/kubectl-probe"
  ip=$($KC -n block-node get svc -o jsonpath='{.items[0].spec.clusterIP}' 2>/dev/null)
  port=$($KC -n block-node get svc -o jsonpath='{.items[0].spec.ports[0].port}' 2>/dev/null)
  [ -n "$ip" ] && [ -n "$port" ] || { echo "probe: no block node service"; return 1; }
  : > "$U/probe.log"
  (
    while :; do
      t=$(date +%s)
      timeout 1 bash -c "</dev/tcp/$ip/$port" 2>/dev/null && b=1 || b=0
      timeout 2 sudo "$U/kubectl-probe" --kubeconfig /etc/kubernetes/admin.conf get --raw /readyz >/dev/null 2>&1 && a=1 || a=0
      echo "$t $b $a" >> "$U/probe.log"
      sleep 1
    done
  ) &
  PROBE_PID=$!
  echo "probe on $ip:$port (pid $PROBE_PID)"
}
probe_stop() { [ -n "${PROBE_PID:-}" ] && kill "$PROBE_PID" 2>/dev/null; PROBE_PID=; }
# probe_gap <from-epoch> <to-epoch>: "bn=<down seconds>/<longest gap> api=<down seconds>/<longest gap>"
probe_gap() {
  awk -v f="$1" -v t="$2" '
    $1>=f && $1<=t {
      if ($2==0) { bd++; bc++; if (bc>bm) bm=bc } else bc=0
      if ($3==0) { ad++; ac++; if (ac>am) am=ac } else ac=0
    }
    END { printf "bn=%ds/%ds api=%ds/%ds\n", bd, bm, ad, am }' "$U/probe.log"
}
DOWNTIME=$U/downtime.txt
# timed <label> <cmd...>: like r, and appends the step's downtime and whether the
# block node container restarted to $DOWNTIME
timed() {
  local label=$1; shift
  local s0 t0 t1 s1
  s0=$(bn_started); t0=$(date +%s)
  r "$label" "$@"
  bn_ok_wait >/dev/null; t1=$(date +%s); s1=$(bn_started)
  local hop; hop=$(grep -m1 -E '^ +1\. ' "$U/$label.log" | sed 's/^ *1\. *//; s/  */ /g')
  local restarted=no; [ "$s0" != "$s1" ] && restarted=yes
  printf "%-6s %-55s %5ss  %s  bn-restarted=%s\n" "$label" "${hop:-(see log)}" $((t1 - t0)) "$(probe_gap "$t0" "$t1")" "$restarted" | tee -a "$DOWNTIME"
}

# ---- cluster.yaml releases ----
# relvers: <key>=<chart version>/<status> for every release recorded in cluster.yaml
relvers() {
  sudo test -f $ST/cluster.yaml || return 0
  sudo awk '
    /^ *releases:/ { ind=match($0,/[^ ]/); inrel=1; next }
    inrel { i=match($0,/[^ ]/); if (i<=ind) { inrel=0; next }
            if (i==ind+4) { sub(/^ */,""); sub(/:$/,""); k=$0; next }
            if ($1=="version:") v[k]=$2; if ($1=="status:") s[k]=$2 }
    END { for (k in v) print k"="v[k]"/"s[k] }' $ST/cluster.yaml | tr -d '"' | sort
}
relver_of() { relvers | awk -F= -v n="$1" '$1==n{print $2}'; }

# ---- walking and injecting failures ----
next_step() { $CLI --plan 2>/dev/null | grep -E '\[next\]' | sed 's/.*\] *[0-9]*\. *//; s/  */ /g'; }
# walk_until <regex>: applies steps one at a time until the next step matches
walk_until() {
  local n
  for n in $(seq 1 14); do
    next_step | grep -qiE "$1" && { echo "next step: $(next_step)"; return 0; }
    r walk-$n $CLI --force
    [ "$RC" = 0 ] || { echo "walk stopped at step $n (rc=$RC)"; return 1; }
  done
  return 1
}
# deny_webhook <name> <operation> <resource> <namespace> [label=value]: the API server
# rejects that change, because the webhook it must call does not answer
deny_webhook() {
  local sel=""
  [ -n "${5:-}" ] && sel="    objectSelector: {matchLabels: {${5%%=*}: ${5#*=}}}"
  {
    echo "apiVersion: admissionregistration.k8s.io/v1"
    echo "kind: ValidatingWebhookConfiguration"
    echo "metadata: {name: $1}"
    echo "webhooks:"
    echo "  - name: $1.uat.invalid"
    echo "    admissionReviewVersions: [v1]"
    echo "    sideEffects: None"
    echo "    failurePolicy: Fail"
    echo "    timeoutSeconds: 2"
    echo "    clientConfig: {url: \"https://127.0.0.1:1/deny\"}"
    echo "    namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: $4}}"
    [ -n "$sel" ] && echo "$sel"
    echo "    rules:"
    echo "      - {operations: [$2], apiGroups: [\"*\"], apiVersions: [\"*\"], resources: [$3]}"
  } | $KC apply -f - >/dev/null
}
remove_webhook() { $KC delete validatingwebhookconfiguration "$1" --ignore-not-found >/dev/null; }
# bg <label> <cmd...>: runs the command in the background, logging to $U/<label>.log
bg() { local label=$1; shift; "$@" >"$U/$label.log" 2>&1 & BG=$!; }
bg_wait() { wait "$BG"; RC=$?; echo "[$1] rc=$RC"; }
# wait_log <label> <regex> <seconds>: waits until the background run's log matches
# (the log is coloured; strip the colour codes before matching)
wait_log() { local i; for i in $(seq 1 "$3"); do sed 's/\x1b\[[0-9;]*m//g' "$U/$1.log" 2>/dev/null | grep -qE "$2" && return 0; sleep 1; done; return 1; }
cli_kill() { sudo pkill "-$1" -f '^solo-provisioner .*kube cluster upgrade'; }
services_active() { echo "crio=$(systemctl is-active crio) kubelet=$(systemctl is-active kubelet)"; }
upgrade_cordon() { $KC get nodes -o jsonpath='{.items[0].metadata.annotations.solo-provisioner/cordoned-for-upgrade}'; }
api_ok() { $KC get --raw /readyz >/dev/null 2>&1; }
api_wait() { local i; for i in $(seq 1 60); do api_ok && return 0; sleep 5; done; return 1; }
