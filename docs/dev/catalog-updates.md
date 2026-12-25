# Catalog updates

How to add and drop versions in the infrastructure catalog, `pkg/software/catalog/`.
The file format and the rules the loader checks are in
[`pkg/software/catalog/README.md`](../../pkg/software/catalog/README.md).

## Adding and dropping versions

- **A new Kubernetes minor or patch:** run `task bump:kubernetes -- <minor>` (see
  [Bumping Kubernetes](#bumping-kubernetes)). By hand: add `host-k8s-<minor>.yaml`
  with its `kubernetes:` entry (see
  [Finding a minor's chart minimums](#finding-a-minors-chart-minimums)), and check
  each Cilium version's range. To make it the default for new installs, also update
  `defaults.yaml`.
- **A new chart version:** run `task bump:chart -- <chart> <version>` (see
  [Bumping a chart](#bumping-a-chart)). It does not change the default.
- **A new Cilium version:** run `task bump:cilium -- <version>` (see
  [Bumping Cilium](#bumping-cilium)).
- **A new version of a host tool:** add it under the component's `versions:`.
  A new version does not change the default.
- **Host checksums:** write the new block with empty checksums and run
  `task host-checksums -- -write`. See [host-checksums.md](host-checksums.md).
- **Chart checksums:** see [chart-checksums.md](chart-checksums.md).
- **Dropping a version:** delete its entry, or the whole `host-k8s-<minor>.yaml`
  file for a minor. Hosts installed with that version can no longer verify their
  binaries against the catalog, so drop a version only once no supported host
  runs it. `pkg/software/catalog_history_test.go` lists the versions that must
  stay.

## Bumping Kubernetes

Run from the repository root, with the minor:

```bash
task bump:kubernetes -- 1.37
```

It needs the network. For that minor it:

1. Reads the latest Kubernetes patch from `https://dl.k8s.io/release/stable-<minor>.txt`
   and the latest cri-o patch from `https://storage.googleapis.com/cri-o/latest-<minor>.txt`.
   A pre-release, a patch older than the catalog's, or a missing file stops it before it
   writes anything.
2. For a minor in the catalog, adds a block for each of `cri-o`, `kubelet`, `kubeadm`
   and `kubectl` whose upstream patch is newer, copied from its newest block. Older
   patches stay. For the minor after the highest one, writes `host-k8s-<minor>.yaml`
   from the previous minor's file, with one block per component and the previous
   minor's `charts:` minimums. Any other minor is refused, because the upgrade ladder
   cannot skip a minor.
3. Fills every empty checksum in the minor's file with `task host-checksums`.
4. Runs the chart checks on the minor, and suggests chart minimums from the results.
5. Moves each host default that is on this minor to the minor's newest patch, once every
   checksum is filled and the chart checks pass. The upgrade planner needs the default
   Kubernetes version to be the newest patch of its minor, so until then the report lists
   that as a problem and says what to fix before a re-run moves the defaults. A new minor
   leaves `defaults.yaml` alone. Then it runs the checks of `task catalog:check`.
6. Prints a report: what changed, the chart results, the problems, and the steps left
   for a person. It also lists the other catalog minors that have a newer patch upstream.

It exits non-zero when the report lists a problem, such as no Cilium version that
supports both the previous and the new minor. The files it wrote stay. Fix the problem
and run it again: a re-run with nothing new changes nothing, and fills any checksum a
stopped run left empty.

It does not write chart minimums, the defaults for a new minor, or a Cilium version,
and it does not read release notes. The report lists these steps with exact versions.

## Bumping a chart

Run from the repository root, with a chart in `cluster.yaml` and the version:

```bash
task bump:chart -- metallb 0.16.2
```

It needs the network and `helm` on PATH. It:

1. Refuses a version that is not `MAJOR.MINOR.PATCH` (so no pre-release), a name that is
   not a catalog chart, `cilium` (use `task bump:cilium`), `solo-operator` (use
   `task bump:solo-operator`), and any chart whose versions record a `kubernetes:` range.
2. Gets the version's digest with `go run ./scripts/chart-checksums -name <chart> -version <version>`.
   A private OCI chart needs `task registry:login:ghcr` first.
3. Adds the version to the file that lists the chart, after the highest version below it.
   A version already listed with the same digest changes nothing; with another digest it
   is an error, and the file is not touched.
4. Runs the checks of `task catalog:check`, and the chart checks of `-charts` for this
   chart on every catalog minor. The chart checks pull the version again and verify the
   written digest.
5. Prints a report: each minor's results for the chart, the minors the new version works
   on, the minimums the results suggest, and the steps left for a person.

It does not change `defaults.yaml` or a minor's `charts:` minimums. When the version is
above the default, the report gives the line to set and lists the release notes to
read. It exits non-zero when the report lists a problem; the file it wrote stays, and a
re-run carries on.

## Bumping Cilium

Run from the repository root, with the version:

```bash
task bump:cilium -- 1.21.0
```

It works like `task bump:chart` on the `cilium` chart in `cilium.yaml`, and also:

- reads the version's tested Kubernetes minors from
  `Documentation/network/kubernetes/requirements.rst` at tag `v<version>`, and writes
  them as `kubernetes: {min, max}`. The list must go up one minor at a time; anything
  else stops the bump before it writes, and the range is then a person's call. A version
  already listed with another range is an error;
- moves the Cilium default in `defaults.yaml` when the newest patch of the default's
  minor is newer than the default and passes the chart checks. The upgrade planner
  takes the newest Cilium of each minor as its rung, so a newer patch left beside the
  default would send upgrades to it while new installs stay on the default. A patch
  that fails stays out of the default, and the report says to fix or drop it;
- for a Cilium minor new to the catalog, lists the steps to check the cilium CLI that
  `kube cluster upgrade` runs (`host-tools.yaml`), read the upgrade notes, and make it
  the default. A new minor never becomes the default on its own.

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

Rendering does not catch what only the API server rejects, such as a CRD whose
validation fails on a newer minor: a real-cluster install still has to. A
private OCI chart needs `task registry:login:ghcr` first.

PR Checks runs `task catalog:check -- -charts` when `pkg/software/`, `pkg/helm/`,
the upgrade planner, the workflow steps (which hold the charts hop's values),
Alloy's values or the tool changes. A swagger.json download is tried up to
three times on a network error, a 429 or a 5xx.

## Finding a minor's chart minimums

`task bump:kubernetes` runs steps 1 and 2 below on the new minor and suggests the
minimums. Steps 3 and 4 stay with a person.

Check every chart in `cluster.yaml` against the new minor. Cilium, in
`cilium.yaml`, is not checked this way: each version's `kubernetes` range already
records its support.

1. **Declared support.** Read `kubeVersion` in each catalog version's
   `Chart.yaml`, and the chart's compatibility notes or release notes. Helm
   refuses to install or upgrade a chart whose `kubeVersion` excludes the cluster.
2. **Removed APIs.** Render each catalog version for the new minor with
   `helm template <chart> --version <version> --kube-version <minor>.0`. Check the
   rendered `apiVersion`s against the APIs that minor removes.
3. **A real cluster.** Install and upgrade each catalog version on a cluster of
   the new minor. Some breaks show only there: MetalLB 0.15 renders cleanly, but
   its CRDs fail validation on the 1.36 API server.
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
minor. If none does, add a newer Cilium with `task bump:cilium` first.
