// SPDX-License-Identifier: Apache-2.0

package steps

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/hashgraph/solo-weaver/pkg/fsx"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/stretchr/testify/require"
)

func TestInstallWeaver_CreatesExecutable(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()

	// Build and execute the installation step
	step, err := InstallWeaver(tmp).Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.NoError(t, report.Error)

	dest := filepath.Join(tmp, weaverBinaryName)
	info, err := os.Stat(dest)
	require.NoError(t, err, "installed binary should exist")

	require.True(t, info.Mode().IsRegular(), "installed path should be a regular file")
	require.NotZero(t, info.Mode()&0111, "installed binary should be executable")
}

func TestUninstallWeaver_RemovesExecutable(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	dest := filepath.Join(tmp, weaverBinaryName)

	// Create a dummy executable file to uninstall
	err := os.WriteFile(dest, []byte("dummy"), 0o755)
	require.NoError(t, err)

	step, err := UninstallWeaver(tmp).Build()
	require.NoError(t, err)

	report := step.Execute(context.Background())
	require.NoError(t, report.Error)

	_, err = os.Stat(dest)
	require.True(t, os.IsNotExist(err), "binary should be removed after uninstall")
}

// failDirSyncs replaces syncDir with one that records each directory it is asked
// to sync and fails for the directories in failFor. atomicCopyFile syncs dst's
// directory inside fsx, so it is replaced too, to go through the fake after the
// real copy. Tests that call it must not run in parallel.
func failDirSyncs(t *testing.T, failFor ...string) *[]string {
	t.Helper()
	synced := &[]string{}
	orig, origCopy := syncDir, atomicCopyFile
	t.Cleanup(func() { syncDir, atomicCopyFile = orig, origCopy })
	atomicCopyFile = func(src, dst string, perm os.FileMode) error {
		if err := fsx.AtomicCopyFile(src, dst, perm); err != nil {
			return err
		}
		return syncDir(filepath.Dir(dst))
	}
	syncDir = func(dir string) error {
		*synced = append(*synced, dir)
		if slices.Contains(failFor, dir) {
			return fsx.FileSyncError.New("failed to fsync directory %s", dir)
		}
		return nil
	}
	return synced
}

func TestInstallWeaver_SyncsBinDirAndItsParent(t *testing.T) {
	binDir := filepath.Join(t.TempDir(), "bin")
	synced := failDirSyncs(t)

	step, err := InstallWeaver(binDir).Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())

	require.NoError(t, report.Error)
	require.Equal(t, []string{binDir, filepath.Dir(binDir)}, *synced)
	require.Empty(t, report.Metadata[models.ReportMetaWarning])
}

func TestInstallWeaver_SyncFailureWarnsWithTheBinaryInPlace(t *testing.T) {
	binDir := filepath.Join(t.TempDir(), "bin")
	failDirSyncs(t, binDir)

	step, err := InstallWeaver(binDir).Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())

	require.NoError(t, report.Error, "the binary is in place, so the install goes on")
	_, err = os.Stat(filepath.Join(binDir, weaverBinaryName))
	require.NoError(t, err)
	require.Equal(t,
		"solo-provisioner was installed in "+binDir+" but not synced to disk; see the log for the error. Check the disk (dmesg | tail), then re-run 'sudo solo-provisioner install'.",
		report.Metadata[models.ReportMetaWarning], "only the binary's warning: the parent synced")
}

func TestInstallWeaver_ParentSyncFailureWarns(t *testing.T) {
	binDir := filepath.Join(t.TempDir(), "bin")
	parent := filepath.Dir(binDir)
	failDirSyncs(t, parent)

	step, err := InstallWeaver(binDir).Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())

	require.NoError(t, report.Error)
	require.Equal(t,
		"Could not sync "+parent+" after installing to "+binDir+"; see the log for the error, then re-run 'sudo solo-provisioner install'.",
		report.Metadata[models.ReportMetaWarning])
}

// useWriteSudoersEntry replaces writeSudoersEntry with write. Tests that call it
// must not run in parallel.
func useWriteSudoersEntry(t *testing.T, write func(string, []byte) error) {
	t.Helper()
	orig := writeSudoersEntry
	t.Cleanup(func() { writeSudoersEntry = orig })
	writeSudoersEntry = write
}

func TestInstallSudoers_SyncFailureWarnsWithTheEntryInPlace(t *testing.T) {
	useWriteSudoersEntry(t, func(dst string, _ []byte) error {
		return fsx.FileSyncError.New("failed to fsync directory %s", filepath.Dir(dst))
	})

	step, err := InstallSudoersStep().Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())

	require.NoError(t, report.Error, "the entry is in place, so the install goes on")
	require.Equal(t,
		"The sudoers entry was installed in /etc/sudoers.d but not synced to disk; see the log for the error. Check the disk (dmesg | tail), then re-run 'sudo solo-provisioner install'.",
		report.Metadata[models.ReportMetaWarning])
}

func TestInstallSudoers_WriteFailureFails(t *testing.T) {
	useWriteSudoersEntry(t, func(string, []byte) error {
		return fsx.FileWriteError.New("no space left on device")
	})

	step, err := InstallSudoersStep().Build()
	require.NoError(t, err)
	report := step.Execute(context.Background())

	require.Error(t, report.Error)
	require.Empty(t, report.Metadata[models.ReportMetaWarning])
}
