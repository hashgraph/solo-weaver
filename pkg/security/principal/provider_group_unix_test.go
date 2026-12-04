// SPDX-License-Identifier: Apache-2.0

//go:build !darwin && !windows

package principal

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// recordDirSyncs replaces syncDir with one that records each directory it is
// asked to sync and returns err. Tests that call it must not run in parallel.
func recordDirSyncs(t *testing.T, err error) *[]string {
	t.Helper()
	synced := &[]string{}
	orig := syncDir
	t.Cleanup(func() { syncDir = orig })
	syncDir = func(dir string) error {
		*synced = append(*synced, dir)
		return err
	}
	return synced
}

func TestReplaceGroupFile_SyncsItsDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "group")
	require.NoError(t, os.WriteFile(path, []byte("root:x:0:\n"), 0o644))
	synced := recordDirSyncs(t, nil)

	require.NoError(t, replaceGroupFile(path, []string{"root:x:0:", "weaver:x:2500:svc"}, 0o644))

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "root:x:0:\nweaver:x:2500:svc\n", string(got))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o644), info.Mode().Perm())
	require.Equal(t, []string{dir}, *synced)
}

func TestReplaceGroupFile_SyncFailureLeavesTheNewFileInPlace(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "group")
	require.NoError(t, os.WriteFile(path, []byte("root:x:0:\n"), 0o644))
	syncErr := errors.New("disk gone")
	recordDirSyncs(t, syncErr)

	err := replaceGroupFile(path, []string{"root:x:0:svc"}, 0o644)

	require.ErrorIs(t, err, syncErr)
	got, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	require.Equal(t, "root:x:0:svc\n", string(got))
	entries, readErr := os.ReadDir(dir)
	require.NoError(t, readErr)
	require.Len(t, entries, 1, "no temp file is left next to %s", path)
}

func TestSyncDirectory(t *testing.T) {
	require.NoError(t, syncDirectory(t.TempDir()))
	require.Error(t, syncDirectory(filepath.Join(t.TempDir(), "missing")))
}

// useGroupFile points groupFile at a temp copy of content with mode 0o640, so a
// mode that is not carried over shows up. Tests that call it must not run in
// parallel.
func useGroupFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "group")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o640))
	require.NoError(t, os.Chmod(path, 0o640))
	orig := groupFile
	t.Cleanup(func() { groupFile = orig })
	groupFile = path
	return path
}

func TestAddMemberToGroup_ReplacesTheGroupFileAndSyncsIt(t *testing.T) {
	path := useGroupFile(t, "root:x:0:\nhedera:x:2500:\n")
	synced := recordDirSyncs(t, nil)

	require.NoError(t, (&unixProvider{}).AddMemberToGroup("hedera", "weaver"))

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "root:x:0:\nhedera:x:2500:weaver\n", string(got))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o640), info.Mode().Perm(), "the replacement keeps the file's mode")
	require.Equal(t, []string{filepath.Dir(path)}, *synced)
}

func TestAddMemberToGroup_ExistingMemberWritesNothing(t *testing.T) {
	path := useGroupFile(t, "hedera:x:2500:svc,weaver\n")
	synced := recordDirSyncs(t, nil)

	require.NoError(t, (&unixProvider{}).AddMemberToGroup("hedera", "weaver"))

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "hedera:x:2500:svc,weaver\n", string(got))
	require.Empty(t, *synced)
}
