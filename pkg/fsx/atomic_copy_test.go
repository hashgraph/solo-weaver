// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package fsx

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/require"
)

// startRunningCopy copies /bin/sleep to path and runs it, so path is a busy executable.
func startRunningCopy(t *testing.T, path string) *exec.Cmd {
	t.Helper()
	in, err := os.Open("/bin/sleep")
	if err != nil {
		t.Skipf("no /bin/sleep to run: %v", err)
	}
	defer Close(in)
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	require.NoError(t, err)
	_, err = io.Copy(out, in)
	require.NoError(t, err)
	require.NoError(t, out.Close())

	cmd := exec.Command(path, "30")
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd
}

func writeFile(t *testing.T, path, content string, perm fs.FileMode) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), perm))
	require.NoError(t, os.Chmod(path, perm))
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(got)
}

func TestAtomicCopyFile_ReplacesARunningBinary(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "kubectl")
	cmd := startRunningCopy(t, dst)
	src := filepath.Join(dir, "new")
	writeFile(t, src, "new-binary", 0o644)

	require.NoError(t, AtomicCopyFile(src, dst, 0o755))

	require.Equal(t, "new-binary", readFile(t, dst))
	require.NoError(t, cmd.Process.Signal(syscall.Signal(0)), "the running copy keeps running")
}

// The control for the test above: writing the running binary in place is what
// fails with "text file busy".
func TestAtomicCopyFile_InPlaceWriteOfARunningBinaryFails(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("text file busy is Linux behaviour")
	}
	dst := filepath.Join(t.TempDir(), "kubectl")
	startRunningCopy(t, dst)

	f, err := os.OpenFile(dst, os.O_WRONLY, 0)
	if err == nil {
		_ = f.Close()
		t.Skip("this kernel allows writing a running binary")
	}
	require.True(t, errors.Is(err, syscall.ETXTBSY), "got %v", err)
}

func TestAtomicCopyFile_SetsPermOverTheOldMode(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	dst := filepath.Join(dir, "dst")
	writeFile(t, src, "new", 0o600)
	writeFile(t, dst, "old", 0o700)

	require.NoError(t, AtomicCopyFile(src, dst, 0o755))

	info, err := os.Stat(dst)
	require.NoError(t, err)
	require.Equal(t, fs.FileMode(0o755), info.Mode().Perm())
	require.Equal(t, "new", readFile(t, dst))
}

func TestAtomicCopyFile_SyncsTheDirectory(t *testing.T) {
	ctrl := gomock.NewController(t)
	assert, manager := setupTest(t, setupMockPrincipalManager(t, ctrl))
	synced := recordDirSyncs(manager, nil)
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	writeFile(t, src, "new", 0o644)
	dst := filepath.Join(dir, "bin", "dst")
	assert.NoError(os.Mkdir(filepath.Dir(dst), 0o755))

	assert.NoError(manager.AtomicCopyFile(src, dst, 0o755))

	assert.Equal([]string{filepath.Dir(dst)}, *synced)
}

func TestAtomicCopyFile_DirectorySyncFailureLeavesTheNewFileInPlace(t *testing.T) {
	ctrl := gomock.NewController(t)
	assert, manager := setupTest(t, setupMockPrincipalManager(t, ctrl))
	recordDirSyncs(manager, FileSyncError.New("disk gone"))
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	dst := filepath.Join(dir, "dst")
	writeFile(t, src, "new", 0o644)
	writeFile(t, dst, "old", 0o755)

	err := manager.AtomicCopyFile(src, dst, 0o755)

	assert.True(errorx.IsOfType(err, FileSyncError), "got %v", err)
	assert.Equal("new", readFile(t, dst))
}

func TestAtomicCopyFile_FailedCopyLeavesTheOldFileAndNoTemp(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dst := filepath.Join(dir, "dst")
	writeFile(t, dst, "old", 0o755)

	err := AtomicCopyFile(filepath.Join(dir, "missing"), dst, 0o755)

	require.True(t, errorx.IsOfType(err, FileNotFound), "got %v", err)
	require.Equal(t, "old", readFile(t, dst))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "only dst is left")
}

func TestAtomicCopyFile_RejectsInvalidInput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	writeFile(t, src, "new", 0o644)
	dst := filepath.Join(dir, "dst")
	subdir := filepath.Join(dir, "subdir")
	require.NoError(t, os.Mkdir(subdir, 0o755))

	tests := []struct {
		name     string
		src, dst string
		perm     fs.FileMode
		want     *errorx.Type
	}{
		{"empty source", "", dst, 0o755, errorx.IllegalArgument},
		{"empty destination", src, "", 0o755, errorx.IllegalArgument},
		{"bits outside the permission bits", src, dst, 0o755 | fs.ModeSetuid, errorx.IllegalArgument},
		{"missing source", filepath.Join(dir, "missing"), dst, 0o755, FileNotFound},
		{"source is a directory", subdir, dst, 0o755, errorx.IllegalArgument},
		{"destination is a directory", src, subdir, 0o755, errorx.IllegalArgument},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := AtomicCopyFile(tt.src, tt.dst, tt.perm)
			require.True(t, errorx.IsOfType(err, tt.want), "got %v", err)
		})
	}
	_, err := os.Lstat(dst)
	require.True(t, os.IsNotExist(err), "no rejected call created dst")
}

func TestAtomicCopyFile_SameFileIsANoOp(t *testing.T) {
	t.Parallel()
	dst := filepath.Join(t.TempDir(), "dst")
	writeFile(t, dst, "same", 0o700)

	require.NoError(t, AtomicCopyFile(dst, dst, 0o755))

	info, err := os.Stat(dst)
	require.NoError(t, err)
	require.Equal(t, fs.FileMode(0o700), info.Mode().Perm(), "a no-op leaves the mode too")
	require.Equal(t, "same", readFile(t, dst))
}

func TestAtomicCopyFile_ReplacesASymlinkNotItsTarget(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	target := filepath.Join(dir, "target")
	dst := filepath.Join(dir, "dst")
	writeFile(t, src, "new", 0o644)
	writeFile(t, target, "target", 0o755)
	require.NoError(t, os.Symlink(target, dst))

	require.NoError(t, AtomicCopyFile(src, dst, 0o755))

	info, err := os.Lstat(dst)
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular(), "dst is a regular file now")
	require.Equal(t, "new", readFile(t, dst))
	require.Equal(t, "target", readFile(t, target))
}

func TestAtomicCopyFile_RemovesStaleTempFilesForDst(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	dst := filepath.Join(dir, "kubectl")
	writeFile(t, src, "new", 0o644)
	stale := filepath.Join(dir, ".kubectl.tmp.123")
	kept := []string{
		filepath.Join(dir, ".kubectl.tmp.abc"),  // not a name CreateTemp makes
		filepath.Join(dir, ".kubeadm.tmp.456"),  // another file's temp
		filepath.Join(dir, "kubectl.tmp.789"),   // no leading dot
		filepath.Join(dir, ".kubectl.tmp.12.x"), // digits then more
	}
	for _, p := range append([]string{stale}, kept...) {
		writeFile(t, p, "junk", 0o600)
	}

	require.NoError(t, AtomicCopyFile(src, dst, 0o755))

	_, err := os.Lstat(stale)
	require.True(t, os.IsNotExist(err), "the stale temp file is removed")
	for _, p := range kept {
		_, err := os.Lstat(p)
		require.NoError(t, err, "%s is kept", p)
	}
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 2+len(kept), "src, dst and the kept files; no new temp file")
}

// A temp file left in a CNI config dir must not look like a config: CNI loads
// only *.conf, *.conflist and *.json.
func TestAtomicReplace_TempNameEndsInDigits(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "10-crio-bridge.conflist")
	var tmpName string

	require.NoError(t, atomicReplace(path, 0o644, SyncDir, func(tmp *os.File) error {
		tmpName = filepath.Base(tmp.Name())
		return nil
	}))

	suffix, ok := strings.CutPrefix(tmpName, ".10-crio-bridge.conflist.tmp.")
	require.True(t, ok, "got %s", tmpName)
	require.True(t, isDigits(suffix), "got %s", tmpName)
}
