# Catalog updates

How to add and drop versions in the infrastructure catalog, `pkg/software/catalog/`.
The file format and the rules the loader checks are in
[`pkg/software/catalog/README.md`](../../pkg/software/catalog/README.md).

## Adding and dropping versions

- **A new Kubernetes minor:** add `host-k8s-<minor>.yaml` with its `kubernetes:`
  entry (see [Finding a minor's chart minimums](#finding-a-minors-chart-minimums)),
  and check each Cilium version's range. To make it the default for new installs,
  also update `defaults.yaml`.
- **A new version of any other component:** add it under the component's
  `versions:`. A new version does not change the default.
- **Host checksums:** write the new block with empty checksums and run
  `task host-checksums -- -write`. See [host-checksums.md](host-checksums.md).
- **Chart checksums:** see [chart-checksums.md](chart-checksums.md).
- **Dropping a version:** delete its entry, or the whole `host-k8s-<minor>.yaml`
  file for a minor. Hosts installed with that version can no longer verify their
  binaries against the catalog, so drop a version only once no supported host
  runs it. `pkg/software/catalog_history_test.go` lists the versions that must
  stay.

## Checking the catalog

Run this after any change to the catalog files:

```bash
task catalog:check
```

It reads the files on disk and changes nothing. It fails on:

- anything the catalog loader rejects, such as a minor with a `kubelet` version
  but no `kubernetes:` entry, or an empty chart checksum;
- an empty or missing host checksum, or a host algorithm other than `md5`,
  `sha256` or `sha512`;
- a `kubeadm` or `kubectl` version list or default that differs from
  `kubelet`'s;
- a `kubelet` minor with no `cri-o` version, or a `cri-o` default on another
  minor than the `kubelet` default;
- an upgrade step between two catalog minors that no Cilium version covers,
  including steps above the default minor.

Add `-charts` to also check every chart version on every Kubernetes minor
that allows it. This needs the network and takes about 30 seconds:

```bash
task catalog:check -- -charts
```

For each `kubernetes:` minor, it takes the newest catalog `kubelet` of that
minor and each chart version at or above the minor's minimum. A version whose
catalog `kubernetes:` range leaves out the minor is skipped. It pulls the
chart, checks its digest, and fails on:

- a `kubeVersion` in `Chart.yaml` that excludes any catalog `kubelet` version
  of the minor;
- a chart that does not render as an upgrade with the values a charts hop
  gives it, or that is missing a subchart it depends on;
- a rendered object whose built-in API the newest `kubelet` of the minor does
  not serve by default. The served APIs come from
  `api/openapi-spec/swagger.json` at the Kubernetes release tag, without alpha
  and beta versions, which a default API server turns off. Templates see that
  list as `.Capabilities.APIVersions`. The items of a `List` are checked one
  by one.

The output adds a `note:` line for each chart the check covers only in part:

- a chart with no values recipe in
  `internal/workflows/steps/step_chart_hop.go` (`cilium`,
  `teleport-cluster-agent`, `solo-operator`) gets the `kubeVersion` check only;
- `alloy` is rendered with its version's values only, because an upgrade keeps
  the values the release was installed with, which are not saved anywhere.

Rendering does not catch what only a real cluster shows: an object the API
server rejects, or pods that never become ready.
[Installing on kind](#installing-on-kind) does. A private OCI chart needs
`task registry:login:ghcr` first.

PR Checks runs `task catalog:check -- -charts` when `pkg/software/`, `pkg/helm/`,
the upgrade planner, the workflow steps (which hold the charts hop's values),
Alloy's values or the tool changes. A swagger.json download is tried up to
three times on a network error, a 429 or a 5xx.

## Installing on kind

`task catalog:kind` installs the charts on a real API server, one Kubernetes
minor at a time:

```bash
task catalog:kind:install          # the kind version the tool pins
task catalog:kind -- -minor 1.36
```

It needs Docker and the network, and takes about 15 minutes. It builds a kind
node image at the minor's newest catalog `kubelet`, then:

- **Cilium.** For each Cilium version that allows the minor, a new cluster
  with kind's CNI and kube-proxy off, as on a weaver host. It installs the
  version with the values in `internal/templates/files/cilium/cilium-config.yaml`
  and upgrades it the way `kube cluster upgrade` does: an older patch to the
  newest patch of its minor, and a minor's newest patch to the next minor's
  newest patch. The last cluster keeps the newest Cilium for the other charts.
  Hosts install Cilium with `cilium-cli`; this uses the Helm SDK with the same
  chart and values, plus the `operator.replicas=1` that `cilium-cli` adds.
- **Every other chart with a values recipe.** Each allowed version on a fresh
  install, and an upgrade from each allowed version to each higher one, with
  the values a charts hop gives it. CRD charts go first and keep their newest
  version. After each case it uninstalls the chart and deletes the CRDs and
  namespaces the chart left behind.

An install or upgrade passes when Helm's wait passes, the node is Ready, and
every pod in the chart's namespace is ready. Helm's wait alone counts a
DaemonSet as ready with no pod running on a one-node cluster.

The allowed versions are the ones `-charts` checks on the minor. Charts with no
values recipe are skipped with a `note:` line. A failed install or upgrade
prints the chart's pods that are not ready, its warning events and the last
log lines of any restarted container; the other charts still run, and the task
fails at the end. A Cilium failure stops the minor.

Each cluster is deleted when the task ends; `-keep` keeps the last one. kind
writes its kubeconfig to a temp dir, so `~/.kube/config` is not changed. A
re-run deletes a cluster left by a stopped run and reuses the node image.
Cluster names start with `-cluster-prefix` (default `catalog`); CI adds its run
ID, so two runs on one Docker host never share a cluster. kind needs a release
that supports the minor: if it cannot build the image, raise `kindVersion` in
`scripts/catalog/kind.go`.

PR Checks runs it for every catalog minor, one job each, when
`pkg/software/catalog/`, the kind code in `scripts/catalog/` (which holds the
kind version), the Cilium values or the workflow changes.
`task catalog:kind:matrix` prints the minors. A change to a charts hop's values
recipe, or to the rest of `scripts/catalog/`, does not start it; run the task
by hand for one.

## Finding a minor's chart minimums

Check every chart in `cluster.yaml` against the new minor. Cilium, in
`cilium.yaml`, is not checked this way: each version's `kubernetes` range already
records its support.

1. **Declared support.** Read `kubeVersion` in each catalog version's
   `Chart.yaml`, and the chart's compatibility notes or release notes. Helm
   refuses to install or upgrade a chart whose `kubeVersion` excludes the cluster.
2. **Removed APIs.** Render each catalog version for the new minor with
   `helm template <chart> --version <version> --kube-version <minor>.0`. Check the
   rendered `apiVersion`s against the APIs that minor removes.
3. **A real cluster.** `task catalog:kind -- -minor <minor>` installs and
   upgrades each version on kind (see [Installing on kind](#installing-on-kind));
   PR Checks runs it too. It installs charts only, so an object a chart's CRD
   rejects still needs a person to check. MetalLB 0.15, for example, installs on
   1.36, but 1.36 rejects its BGPPeer and FRRConfiguration objects: their ASN
   maximum is not an int32.
4. **Upgrade notes.** For any newer version you add, read its upgrade notes for
   new defaults our values must override. MetalLB 0.16, for example, deploys
   frr-k8s unless `frrk8s.enabled=false`.

When every catalog version of a chart passes, leave the chart out: `charts: {}`
is the usual entry. Otherwise name the lowest version that passes. That version
must be listed under the chart's `versions:` (see
[chart-checksums.md](chart-checksums.md)). If the new minor becomes the default,
raise the chart's default to at least that version. Clusters being upgraded move
the chart to its minimum just before they move to that minor.

Upgrades also need a Cilium version whose range covers both the old and the new
minor. If none does, add a newer Cilium to `cilium.yaml` first.
