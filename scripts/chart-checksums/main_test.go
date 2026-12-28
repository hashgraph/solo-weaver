// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestWriteChecksums verifies the in-place rewrite targets exactly the right
// (chart, version) checksum line, leaves other charts untouched, and preserves
// surrounding structure (comments, ordering, quoting).
func TestWriteChecksums(t *testing.T) {
	catalog := strings.Join([]string{
		"cluster:",
		"- name: alloy",
		"  type: classic",
		"  versions:",
		"    1.4.0:",
		"      algorithm: 'sha256'",
		"      checksum: 'OLD_ALLOY'",
		"- name: solo-operator",
		"  type: oci",
		"  # keep this comment",
		"  versions:",
		"    0.6.0:",
		"      algorithm: 'sha256'",
		"      checksum: 'OLD_OP'",
		"",
	}, "\n")

	p := filepath.Join(t.TempDir(), "catalog.yaml")
	if err := os.WriteFile(p, []byte(catalog), 0o644); err != nil {
		t.Fatal(err)
	}

	// Only solo-operator's digest changes; alloy is intentionally absent.
	digests := map[string]map[string]string{
		"solo-operator": {"0.6.0": "NEWDIGEST"},
	}
	changed, err := writeChecksums(p, digests)
	if err != nil {
		t.Fatalf("writeChecksums: %v", err)
	}
	if !changed {
		t.Error("writeChecksums reported no change after updating a checksum")
	}

	out, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)

	if !strings.Contains(s, "checksum: 'NEWDIGEST'") {
		t.Errorf("solo-operator checksum was not updated:\n%s", s)
	}
	if strings.Contains(s, "OLD_OP") {
		t.Errorf("stale solo-operator checksum still present:\n%s", s)
	}
	if !strings.Contains(s, "checksum: 'OLD_ALLOY'") {
		t.Errorf("alloy checksum (not in digests) must be untouched:\n%s", s)
	}
	if !strings.Contains(s, "# keep this comment") {
		t.Errorf("comments must be preserved:\n%s", s)
	}
}

// TestWriteChecksums_UnchangedFileNotRewritten covers a file holding none of the
// charts in digests, such as a host-binary catalog file.
func TestWriteChecksums_UnchangedFileNotRewritten(t *testing.T) {
	catalog := "host:\n- name: helm\n  versions:\n    3.22.1:\n      checksum: 'HOST'\n"
	p := filepath.Join(t.TempDir(), "host-tools.yaml")
	if err := os.WriteFile(p, []byte(catalog), 0o644); err != nil {
		t.Fatal(err)
	}

	changed, err := writeChecksums(p, map[string]map[string]string{"alloy": {"1.4.0": "NEW"}})
	if err != nil {
		t.Fatalf("writeChecksums: %v", err)
	}
	if changed {
		t.Error("writeChecksums reported a change for a file holding none of the charts")
	}
}

func TestParseFlags(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want options
	}{
		{"none", nil, options{}},
		{"write", []string{"-write"}, options{write: true}},
		{"one version", []string{"-name", "metallb", "-version", "0.16.2"}, options{name: "metallb", version: "0.16.2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseFlags(tt.args)
			if err != nil {
				t.Fatalf("parseFlags(%q): %v", tt.args, err)
			}
			if got != tt.want {
				t.Errorf("parseFlags(%q) = %+v, want %+v", tt.args, got, tt.want)
			}
		})
	}
}

func TestParseFlags_Rejects(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"name without version", []string{"-name", "metallb"}, "-name and -version go together"},
		{"version without name", []string{"-version", "0.16.2"}, "-name and -version go together"},
		{"write with name", []string{"-write", "-name", "metallb", "-version", "0.16.2"}, "does not take -name"},
		{"v prefix", []string{"-name", "metallb", "-version", "v0.16.2"}, "is not MAJOR.MINOR.PATCH"},
		{"pre-release", []string{"-name", "cilium", "-version", "1.21.0-pre.5"}, "is not MAJOR.MINOR.PATCH"},
		{"minor only", []string{"-name", "metallb", "-version", "0.16"}, "is not MAJOR.MINOR.PATCH"},
		{"leading zero", []string{"-name", "metallb", "-version", "0.016.2"}, "is not MAJOR.MINOR.PATCH"},
		{"argument", []string{"metallb"}, "unexpected arguments"},
		{"unknown flag", []string{"-all"}, "flag provided but not defined"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseFlags(tt.args)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("parseFlags(%q) error = %v, want one containing %q", tt.args, err, tt.want)
			}
		})
	}
}
