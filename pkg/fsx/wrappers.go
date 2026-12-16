// SPDX-License-Identifier: Apache-2.0

package fsx

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/joomcode/errorx"
)

// Close closes the file and logs an error if it fails.
// It's a wrapper of file.Close without the need for the caller to handle the error.
func Close(f *os.File) {
	if f == nil {
		return
	}

	err := f.Close()
	if err != nil {
		// Prefer errors.Is over string matching. Treat already-closed / bad-fd as non-errors.
		if errors.Is(err, os.ErrClosed) || errors.Is(err, syscall.EBADF) {
			return
		}

		fmt.Printf("ERROR: %+v\n", errorx.Decorate(err, "failed to close file %q", f.Name()))
	}
}

// Remove removes the file at the given path and logs an error if it fails.
// It's a wrapper of os.Remove without the need for the caller to handle the error.
func Remove(path string) {
	if path == "" {
		return
	}

	err := os.Remove(path)
	if err != nil && !os.IsNotExist(err) {
		fmt.Printf("ERROR: %+v\n", errorx.Decorate(err, "failed to remove file %q", path))
	}
}

// RemoveAll removes the path and its contents and logs an error if it fails.
// It's a wrapper of os.RemoveAll without the need for the caller to handle the error.
func RemoveAll(path string) {
	if path == "" {
		return
	}

	err := os.RemoveAll(path)
	if err != nil && !os.IsNotExist(err) {
		fmt.Printf("ERROR: %+v\n", errorx.Decorate(err, "failed to remove all at path %q", path))
	}
}

// AtomicWriteFile writes payload to path using a write-to-temp-then-rename strategy,
// ensuring readers never observe a partially-written file. The temp file is created in
// the same directory as path (guaranteeing a same-filesystem rename). perm is applied
// to the temp file before the rename so the final file is never visible with incorrect
// permissions. The temp file is fsynced before the rename and path's directory after
// it; the directory's parent is not, so a directory the caller has just created is not
// made durable. A FileSyncError means payload was written to path but may not survive
// a power cut; any other error removes the temp file and leaves path unchanged.
func AtomicWriteFile(path string, payload []byte, perm fs.FileMode) error {
	return atomicWriteFile(path, payload, perm, SyncDir)
}

// atomicWriteFile is AtomicWriteFile with the directory sync passed in, so the
// manager can use its own.
func atomicWriteFile(path string, payload []byte, perm fs.FileMode, syncDir func(dir string) error) error {
	return atomicReplace(path, perm, syncDir, func(tmp *os.File) error {
		n, err := tmp.Write(payload)
		if err != nil {
			return FileWriteError.New("failed to write temp file %s", tmp.Name()).WithUnderlyingErrors(err)
		}
		if n != len(payload) {
			return FileWriteError.New("short write to temp file %s: wrote %d of %d bytes", tmp.Name(), n, len(payload))
		}
		return nil
	})
}

// AtomicCopyFile installs a copy of src at dst by copying it into a temp file in
// dst's directory and renaming that over dst, with the same guarantees and error
// contract as AtomicWriteFile. Use it to replace an executable: Linux refuses to
// open a running binary for writing (text file busy), but a rename works, and the
// running process keeps the old file until it restarts.
//
// dst's directory must exist. A symlink at dst is replaced by a regular file; its
// target is not touched. src and dst being the same file is a no-op. Temp files
// that an earlier, killed copy to dst left behind are removed first.
func AtomicCopyFile(src, dst string, perm fs.FileMode) error {
	return atomicCopyFile(src, dst, perm, SyncDir)
}

func atomicCopyFile(src, dst string, perm fs.FileMode, syncDir func(dir string) error) error {
	if src == "" || dst == "" {
		return errorx.IllegalArgument.New("source and destination paths must not be empty: src=%q dst=%q", src, dst)
	}
	if perm&^fs.ModePerm != 0 {
		return errorx.IllegalArgument.New("permissions %v for %s have bits outside %v", perm, dst, fs.ModePerm)
	}

	sfi, err := os.Stat(src)
	if os.IsNotExist(err) {
		return FileNotFound.New("source file %s not found", src)
	}
	if err != nil {
		return FileSystemError.New("failed to stat source file %s", src).WithUnderlyingErrors(err)
	}
	if !sfi.Mode().IsRegular() {
		return errorx.IllegalArgument.New("source path is not a regular file: %s", src)
	}

	dfi, err := os.Lstat(dst)
	switch {
	case err == nil && dfi.IsDir():
		return errorx.IllegalArgument.New("destination path is a directory: %s", dst)
	case err == nil && os.SameFile(sfi, dfi):
		return nil
	case err != nil && !os.IsNotExist(err):
		return FileSystemError.New("failed to stat destination path %s", dst).WithUnderlyingErrors(err)
	}

	removeStaleTemps(filepath.Dir(dst), filepath.Base(dst))

	in, err := os.Open(src) //nolint:gosec
	if err != nil {
		return FileReadError.New("failed to open source file %s", src).WithUnderlyingErrors(err)
	}
	defer Close(in)

	return atomicReplace(dst, perm, syncDir, func(tmp *os.File) error {
		if _, err := io.Copy(tmp, in); err != nil {
			return FileWriteError.New("failed to copy %s to temp file %s", src, tmp.Name()).WithUnderlyingErrors(err)
		}
		return nil
	})
}

// tempPrefix is the name prefix of the temp files atomicReplace creates for
// base. os.CreateTemp appends only digits, so a temp file never ends in an
// extension a loader looks for (.conf, .conflist, .json).
func tempPrefix(base string) string {
	return "." + base + ".tmp."
}

// removeStaleTemps removes temp files for base in dir that a killed copy left
// behind. Best effort: a leftover file is junk, not a reason to fail. Only
// AtomicCopyFile calls it: AtomicWriteFile also runs in the daemon alongside a
// CLI, where it could delete another process's temp file before its rename.
func removeStaleTemps(dir, base string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	prefix := tempPrefix(base)
	for _, e := range entries {
		suffix, ok := strings.CutPrefix(e.Name(), prefix)
		if !ok || e.IsDir() || !isDigits(suffix) {
			continue
		}
		_ = os.Remove(filepath.Join(dir, e.Name()))
	}
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// atomicReplace creates a temp file next to path, lets fill write it, then
// fsyncs it, sets perm, renames it over path and syncs path's directory.
func atomicReplace(path string, perm fs.FileMode, syncDir func(dir string) error, fill func(tmp *os.File) error) error {
	dir := filepath.Dir(path)
	base := filepath.Base(path)

	tmp, err := os.CreateTemp(dir, tempPrefix(base)+"*")
	if err != nil {
		return FileWriteError.New("failed to create temp file in %s", dir).WithUnderlyingErrors(err)
	}
	tmpPath := tmp.Name()
	success := false
	defer func() {
		_ = tmp.Close()
		if !success {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := fill(tmp); err != nil {
		return err
	}

	if err := tmp.Sync(); err != nil {
		return FileWriteError.New("failed to sync temp file %s", tmpPath).WithUnderlyingErrors(err)
	}

	if err := tmp.Close(); err != nil {
		return FileWriteError.New("failed to close temp file %s", tmpPath).WithUnderlyingErrors(err)
	}

	if err := os.Chmod(tmpPath, perm); err != nil {
		return FileWriteError.New("failed to set permissions on temp file %s", tmpPath).WithUnderlyingErrors(err)
	}

	if err := os.Rename(tmpPath, path); err != nil {
		return FileWriteError.New("failed to rename %s to %s", tmpPath, path).WithUnderlyingErrors(err)
	}

	success = true
	return syncDir(dir)
}

// SyncDir fsyncs the directory dir, so that entries created, renamed or removed
// in it survive a power cut. Syncing a file does not sync its directory entry.
// Any error is a FileSyncError.
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return FileSyncError.New("failed to open directory %s for fsync", dir).WithUnderlyingErrors(err)
	}
	defer Close(d)

	if err := d.Sync(); err != nil {
		return FileSyncError.New("failed to fsync directory %s", dir).WithUnderlyingErrors(err)
	}
	return nil
}
