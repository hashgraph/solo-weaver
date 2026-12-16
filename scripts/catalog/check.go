// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/joomcode/errorx"

	"github.com/hashgraph/solo-weaver/internal/bll/clusterupgrade"
	"github.com/hashgraph/solo-weaver/pkg/semver"
	"github.com/hashgraph/solo-weaver/pkg/software"
)

// Check names, printed first on each finding line.
const (
	checkLoad         = "load"
	checkHostChecksum = "host-checksum"
	checkKubeTools    = "kubernetes-tools"
	checkLadder       = "upgrade-ladder"
)

// finding is one problem a check found. Check names the check, so each
// independent check reports its own failure.
type finding struct {
	check, subject, message string
}

func (f finding) String() string {
	return fmt.Sprintf("%s: %s: %s", f.check, f.subject, f.message)
}

// checkCatalog runs every check over the catalog files in dir and returns the
// findings in a fixed order. The loader's own rules come first; when the files
// do not load, nothing else can be checked.
func checkCatalog(dir string) []finding {
	cat, err := software.LoadCatalogDir(dir)
	if err != nil {
		return []finding{{checkLoad, dir, err.Error()}}
	}
	var findings []finding
	findings = append(findings, checkHostChecksums(cat)...)
	findings = append(findings, checkKubernetesTools(cat)...)
	findings = append(findings, checkUpgradeLadder(cat)...)
	return findings
}

// checkHostChecksums reports every empty host checksum and every algorithm an
// install cannot verify. The loader accepts empty checksums, so that task
// host-checksums can fill a new block.
func checkHostChecksums(cat *software.InfrastructureCatalog) []finding {
	var findings []finding
	for _, name := range cat.HostNames() {
		artifact, err := cat.GetHostArtifact(name)
		if err != nil {
			findings = append(findings, finding{checkHostChecksum, name, err.Error()})
			continue
		}
		for _, v := range sortedVersions(artifact.Versions) {
			details := artifact.Versions[software.Version(v)]
			subject := name + " " + v
			for _, a := range details.GetArchives() {
				findings = append(findings, emptyPlatformChecksums(subject, "archive "+a.Name, a.PlatformChecksum)...)
			}
			for _, b := range details.GetBinaries() {
				findings = append(findings, emptyPlatformChecksums(subject, "binary "+b.Name, b.PlatformChecksum)...)
			}
			for _, c := range details.GetConfigs() {
				findings = append(findings, badChecksum(subject, "config "+c.Name, c.Algorithm, c.Value)...)
			}
		}
	}
	return findings
}

func emptyPlatformChecksums(subject, item string, sums software.PlatformChecksum) []finding {
	if len(sums) == 0 {
		return []finding{{checkHostChecksum, subject, item + ": no platform checksums"}}
	}
	var findings []finding
	for _, goos := range sortedKeys(sums) {
		for _, arch := range sortedKeys(sums[goos]) {
			sum := sums[goos][arch]
			findings = append(findings, badChecksum(subject, fmt.Sprintf("%s %s/%s", item, goos, arch), sum.Algorithm, sum.Value)...)
		}
	}
	return findings
}

// emptyChecksumHint covers a missing checksum key too: host-checksums fills
// only an existing key.
const emptyChecksumHint = "empty checksum; add checksum: '' if the key is missing, then run task host-checksums -- -write"

func badChecksum(subject, item, algorithm, value string) []finding {
	var findings []finding
	if !software.IsSupportedAlgorithm(algorithm) {
		findings = append(findings, finding{checkHostChecksum, subject, fmt.Sprintf("%s: unsupported algorithm %q", item, algorithm)})
	}
	if value == "" {
		findings = append(findings, finding{checkHostChecksum, subject, item + ": " + emptyChecksumHint})
	}
	return findings
}

// checkKubernetesTools requires kubeadm and kubectl to list exactly the kubelet
// versions and share its default, and cri-o to have a version of every kubelet
// minor and a default on the kubelet default's minor.
func checkKubernetesTools(cat *software.InfrastructureCatalog) []finding {
	kubelet, err := cat.GetHostArtifact(software.KubeletArtifactName)
	if err != nil {
		return []finding{{checkKubeTools, software.KubeletArtifactName, err.Error()}}
	}
	kubeletVersions := sortedVersions(kubelet.Versions)

	var findings []finding
	for _, name := range []string{software.KubeadmBinaryName, software.KubectlBinaryName} {
		artifact, err := cat.GetHostArtifact(name)
		if err != nil {
			findings = append(findings, finding{checkKubeTools, name, err.Error()})
			continue
		}
		if artifact.Default != kubelet.Default {
			findings = append(findings, finding{checkKubeTools, name,
				fmt.Sprintf("default %s differs from the kubelet default %s", artifact.Default, kubelet.Default)})
		}
		versions := sortedVersions(artifact.Versions)
		for _, v := range kubeletVersions {
			if !slices.Contains(versions, v) {
				findings = append(findings, finding{checkKubeTools, name, "no version " + v + ", which kubelet lists"})
			}
		}
		for _, v := range versions {
			if !slices.Contains(kubeletVersions, v) {
				findings = append(findings, finding{checkKubeTools, name, "version " + v + " is not a kubelet version"})
			}
		}
	}

	crio, err := cat.GetHostArtifact(software.CrioArtifactName)
	if err != nil {
		return append(findings, finding{checkKubeTools, software.CrioArtifactName, err.Error()})
	}
	crioMinors, err := minorsOf(sortedVersions(crio.Versions))
	if err != nil {
		return append(findings, finding{checkKubeTools, software.CrioArtifactName, err.Error()})
	}
	kubeletMinors, err := minorsOf(kubeletVersions)
	if err != nil {
		return append(findings, finding{checkKubeTools, software.KubeletArtifactName, err.Error()})
	}
	for _, minor := range kubeletMinors {
		if !slices.Contains(crioMinors, minor) {
			findings = append(findings, finding{checkKubeTools, software.CrioArtifactName, "no " + minor + " version, which kubelet has"})
		}
	}
	defaults, err := minorsOf([]string{string(crio.Default), string(kubelet.Default)})
	if err != nil {
		return append(findings, finding{checkKubeTools, software.CrioArtifactName, err.Error()})
	}
	if len(defaults) != 1 {
		findings = append(findings, finding{checkKubeTools, software.CrioArtifactName,
			fmt.Sprintf("default %s is not on the kubelet default's minor (%s)", crio.Default, kubelet.Default)})
	}
	return findings
}

// checkUpgradeLadder runs the upgrade planner's own matrix check with the
// highest catalog minor as the target. The planner checks the ladder only up
// to the default minor, so a minor added above the default would go unchecked.
func checkUpgradeLadder(cat *software.InfrastructureCatalog) []finding {
	m, err := clusterupgrade.MatrixFromCatalog(cat)
	if err != nil {
		return []finding{{checkLadder, "catalog", err.Error()}}
	}
	if len(m.Kubernetes) == 0 {
		return []finding{{checkLadder, "kubernetes", "no Kubernetes rungs"}}
	}
	m.DefaultKubernetes = m.Kubernetes[len(m.Kubernetes)-1].Version
	if err := m.Validate(); err != nil {
		return []finding{{checkLadder, "up to " + m.DefaultKubernetes, err.Error()}}
	}
	return nil
}

// sortedVersions returns the version keys in ascending semver order.
func sortedVersions[V any](m map[software.Version]V) []string {
	out := make([]string, 0, len(m))
	for v := range m {
		out = append(out, string(v))
	}
	semver.SortStrings(out)
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// minorsOf returns the distinct major.minor of versions, in input order.
func minorsOf(versions []string) ([]string, error) {
	var minors []string
	for _, v := range versions {
		if _, err := semver.NewSemver(v); err != nil {
			return nil, errorx.IllegalFormat.Wrap(err, "version %q", v)
		}
		parts := strings.SplitN(v, ".", 3)
		if len(parts) < 2 {
			return nil, errorx.IllegalFormat.New("version %q has no minor", v)
		}
		minor := parts[0] + "." + parts[1]
		if !slices.Contains(minors, minor) {
			minors = append(minors, minor)
		}
	}
	return minors, nil
}
