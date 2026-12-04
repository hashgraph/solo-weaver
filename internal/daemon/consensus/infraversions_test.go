// SPDX-License-Identifier: Apache-2.0

//go:build !integration

package consensus

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/automa-saga/errx"
	"github.com/hashgraph/solo-weaver/pkg/fsx"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeInfraVersions writes manifests/infrastructure-versions.yaml into a package.
func writeInfraVersions(t *testing.T, pkgDir, content string) {
	t.Helper()
	dir := filepath.Join(pkgDir, "manifests")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "infrastructure-versions.yaml"), []byte(content), 0o644))
}

func TestPlaceInfraVersions_CopiesAndOverwrites(t *testing.T) {
	pkg := t.TempDir()
	writeInfraVersions(t, pkg, "schemaVersion: 1\n")
	dest := filepath.Join(t.TempDir(), "config", "infrastructure-versions.yaml")
	// A stale copy already at the trusted location must be overwritten (it is a
	// destination, not a human-owned override).
	require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0o755))
	require.NoError(t, os.WriteFile(dest, []byte("stale content"), 0o644))

	require.NoError(t, placeInfraVersions(pkg, dest))

	got, err := os.ReadFile(dest)
	require.NoError(t, err)
	assert.Equal(t, "schemaVersion: 1\n", string(got))
}

func TestPlaceInfraVersions_CreatesDestDir(t *testing.T) {
	pkg := t.TempDir()
	writeInfraVersions(t, pkg, "x: 1\n")
	dest := filepath.Join(t.TempDir(), "nested", "config", "infrastructure-versions.yaml")

	require.NoError(t, placeInfraVersions(pkg, dest))
	got, err := os.ReadFile(dest)
	require.NoError(t, err)
	assert.Equal(t, "x: 1\n", string(got))
}

func TestPlaceInfraVersions_BacksUpPreviousOnChange(t *testing.T) {
	pkg := t.TempDir()
	writeInfraVersions(t, pkg, "version: 2\n")
	dest := filepath.Join(t.TempDir(), "infrastructure-versions.yaml")
	require.NoError(t, os.WriteFile(dest, []byte("version: 1\n"), 0o644))

	require.NoError(t, placeInfraVersions(pkg, dest))

	got, _ := os.ReadFile(dest)
	assert.Equal(t, "version: 2\n", string(got), "new content placed")
	bak, err := os.ReadFile(dest + infraVersionsBackupSuffix)
	require.NoError(t, err, "previous file should be backed up")
	assert.Equal(t, "version: 1\n", string(bak))
}

func TestPlaceInfraVersions_NoBackupWhenFreshOrUnchanged(t *testing.T) {
	pkg := t.TempDir()
	writeInfraVersions(t, pkg, "version: 1\n")
	dest := filepath.Join(t.TempDir(), "infrastructure-versions.yaml")

	// Fresh destination: nothing to back up.
	require.NoError(t, placeInfraVersions(pkg, dest))
	_, err := os.Stat(dest + infraVersionsBackupSuffix)
	assert.True(t, os.IsNotExist(err), "no prior file ⇒ no backup")

	// Unchanged re-run: idempotent skip, still no backup.
	require.NoError(t, placeInfraVersions(pkg, dest))
	_, err = os.Stat(dest + infraVersionsBackupSuffix)
	assert.True(t, os.IsNotExist(err), "identical re-run ⇒ no backup churn")
}

func TestPlaceInfraVersions_AbsentIsNoop(t *testing.T) {
	pkg := t.TempDir() // no manifests/ dir
	dest := filepath.Join(t.TempDir(), "infrastructure-versions.yaml")

	require.NoError(t, placeInfraVersions(pkg, dest))
	_, err := os.Stat(dest)
	assert.True(t, os.IsNotExist(err), "no package manifest ⇒ nothing placed, no constraint")
}

func TestPlaceInfraVersions_Idempotent(t *testing.T) {
	pkg := t.TempDir()
	writeInfraVersions(t, pkg, "x: 1\n")
	dest := filepath.Join(t.TempDir(), "infrastructure-versions.yaml")

	require.NoError(t, placeInfraVersions(pkg, dest))
	require.NoError(t, placeInfraVersions(pkg, dest), "re-running must be a no-op, not an error")
	got, _ := os.ReadFile(dest)
	assert.Equal(t, "x: 1\n", string(got))
}

func TestPlaceInfraVersions_SymlinkSourceIsFatal(t *testing.T) {
	pkg := t.TempDir()
	mdir := filepath.Join(pkg, "manifests")
	require.NoError(t, os.MkdirAll(mdir, 0o755))
	target := filepath.Join(pkg, "real.yaml")
	require.NoError(t, os.WriteFile(target, []byte("x: 1\n"), 0o600))
	require.NoError(t, os.Symlink(target, filepath.Join(mdir, "infrastructure-versions.yaml")))
	dest := filepath.Join(t.TempDir(), "infrastructure-versions.yaml")

	err := placeInfraVersions(pkg, dest)
	require.Error(t, err)
	assert.False(t, errorx.IsTemporary(err), "a symlinked manifest is fatal, not retried")
	r, _ := errx.ReasonOf(err)
	assert.Equal(t, ReasonConfigFileSymlink, r)
}

// failDirSyncs replaces syncDir with one that records each directory it is asked
// to sync and fails for the directories in failFor.
func failDirSyncs(t *testing.T, failFor ...string) *[]string {
	t.Helper()
	synced := &[]string{}
	orig := syncDir
	t.Cleanup(func() { syncDir = orig })
	syncDir = func(dir string) error {
		*synced = append(*synced, dir)
		for _, f := range failFor {
			if dir == f {
				return fsx.FileSyncError.New("failed to fsync directory %s", dir)
			}
		}
		return nil
	}
	return synced
}

func TestPlaceInfraVersions_UnchangedResyncsDirectory(t *testing.T) {
	pkg := t.TempDir()
	writeInfraVersions(t, pkg, "x: 1\n")
	dest := filepath.Join(t.TempDir(), "infrastructure-versions.yaml")
	require.NoError(t, placeInfraVersions(pkg, dest))

	// A retry after a failed sync finds identical bytes; it must still sync,
	// and report a failure as retryable.
	synced := failDirSyncs(t, filepath.Dir(dest))
	err := placeInfraVersions(pkg, dest)

	require.Error(t, err)
	assert.True(t, errorx.IsOfType(err, ErrInfraVersionsPlace), "got %v", err)
	assert.True(t, errorx.IsTemporary(err), "a failed sync is retried until the deadline")
	assert.Equal(t, []string{filepath.Dir(dest)}, *synced)
}

func TestPlaceInfraVersions_ParentSyncFailureIsBestEffort(t *testing.T) {
	pkg := t.TempDir()
	writeInfraVersions(t, pkg, "x: 1\n")
	dest := filepath.Join(t.TempDir(), "config", "infrastructure-versions.yaml")
	parent := filepath.Dir(filepath.Dir(dest))
	synced := failDirSyncs(t, parent)

	require.NoError(t, placeInfraVersions(pkg, dest), "a failed parent sync only logs")

	got, err := os.ReadFile(dest)
	require.NoError(t, err)
	assert.Equal(t, "x: 1\n", string(got))
	assert.Contains(t, *synced, parent)
}

func TestPlaceInfraVersions_WriteFailureIsTemporary(t *testing.T) {
	pkg := t.TempDir()
	writeInfraVersions(t, pkg, "x: 1\n")
	// A non-empty directory at the destination makes the rename fail, as root too.
	dest := filepath.Join(t.TempDir(), "infrastructure-versions.yaml")
	require.NoError(t, os.MkdirAll(filepath.Join(dest, "blocker"), 0o755))

	err := placeInfraVersions(pkg, dest)

	require.Error(t, err)
	assert.True(t, errorx.IsOfType(err, ErrInfraVersionsPlace), "got %v", err)
	assert.True(t, errorx.IsTemporary(err), "a failed write is retried until the deadline")
	reason, ok := errx.ReasonOf(err)
	assert.True(t, ok)
	assert.Equal(t, ReasonInfraVersionsPlaceFailed, reason)
}

func TestPlaceInfraVersions_FailedWriteStillSyncsTheParent(t *testing.T) {
	pkg := t.TempDir()
	writeInfraVersions(t, pkg, "x: 1\n")
	// MkdirAll creates config/; the write then fails. A retry that finds
	// identical bytes syncs only config/, so the parent must be synced now.
	dest := filepath.Join(t.TempDir(), "config", "infrastructure-versions.yaml")
	require.NoError(t, os.MkdirAll(filepath.Join(dest, "blocker"), 0o755))
	synced := failDirSyncs(t)

	require.Error(t, placeInfraVersions(pkg, dest))
	assert.Contains(t, *synced, filepath.Dir(filepath.Dir(dest)))
}
