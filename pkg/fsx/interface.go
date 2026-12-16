// SPDX-License-Identifier: Apache-2.0

package fsx

import (
	"io/fs"
	"os"

	"github.com/hashgraph/solo-weaver/pkg/security/principal"
)

// Manager provides an operating system independent interface for managing files and directories.
type Manager interface {
	// PathExists determines if the source path exists. This method does not follow symlinks.
	PathExists(path string) (os.FileInfo, bool, error)
	// IsRegularFile returns true if the path is a regular file; otherwise, false is returned.
	IsRegularFile(path string) bool
	// IsRegularFileByFileInfo returns true if the file info is a regular file; otherwise, false is returned.
	IsRegularFileByFileInfo(fi os.FileInfo) bool
	// IsDirectory returns true if the path is a regular file; otherwise, false is returned.
	IsDirectory(path string) bool
	// IsDirectoryByFileInfo returns true if the file info is a directory; otherwise, false is returned.
	IsDirectoryByFileInfo(fi os.FileInfo) bool
	// IsHardLink returns true if the path is a hard link; otherwise, false is returned.
	IsHardLink(path string) bool
	// IsHardLinkByFileInfo returns true if the file info is a hard link; otherwise, false is returned.
	IsHardLinkByFileInfo(fi os.FileInfo) bool
	// IsSymbolicLink returns true if the path is a symbolic link; otherwise, false is returned.
	IsSymbolicLink(path string) bool
	// IsSymbolicLinkByFileInfo returns true if the file info is a symbolic link; otherwise, false is returned.
	IsSymbolicLinkByFileInfo(fi os.FileInfo) bool
	// CreateDirectory creates a directory at the path specified by the path argument.
	// If the path argument refers to an existing directory, then no action is taken and no error is returned.
	// If the path argument refers to an existing file, then an error is returned.
	// If the path argument refers to a non-existent parent path, then an error is returned unless
	// the recursive argument is true.
	CreateDirectory(path string, recursive bool) error
	// CopyFile copies a single file.
	// The src argument must reference an existing file. The dst argument may reference either a file or directory.
	//
	// If the dst argument refers to an existing directory, then the file will be copied into the directory with same
	// name as the original file.
	//
	// If the dst argument refers to an existing file, then the existing file will be replaced if the overwrite
	// argument is true; otherwise, an error will be returned.
	//
	// If the dst argument refers to a non-existent path (one which is not a file, directory, or link), then the
	// last element of the path will be used as the file name. The file will be rooted in the parent directory of the
	// last path element. If the parent directory does not exist, then an error will be returned.
	CopyFile(src string, dst string, overwrite bool) error
	// CreateSymbolicLink creates a symbolic link at the path specified by the dst argument which points to the file
	// or directory referenced by the src argument.
	//
	// If the src argument refers to a path which does not exist, then an error is returned. If the dst argument refers
	// to an existing file, directory, or link, then it will be deleted if the overwrite argument is true; otherwise, an
	// error will be returned.
	//
	// An error will be returned if the operating system or the destination file system does not support symbolic links.
	CreateSymbolicLink(src string, dst string, overwrite bool) error
	// RemoveSymbolicLinkIfTarget removes the symbolic link at path only if it points exactly at target.
	//
	// It returns true if the link was removed. A missing path, a path that is not a symbolic link (for example a
	// regular file placed by the operator) and a link pointing elsewhere are all left untouched and return false
	// with a nil error.
	RemoveSymbolicLinkIfTarget(path string, target string) (bool, error)
	// CreateHardLink creates a hard link at the path specified by the dst argument which points to the file
	// or directory referenced by the src argument.
	//
	// If the src argument refers to a path which does not exist, then an error is returned. If the dst argument refers
	// to an existing file, directory, or link, then it will be deleted if the overwrite argument is true; otherwise, an
	// error will be returned.
	//
	// An error will be returned if the operating system or the destination file system does not support hard links.
	CreateHardLink(src string, dst string, overwrite bool) error
	// ReadOwner returns the owner and group of the file at the given path.
	ReadOwner(path string) (principal.User, principal.Group, error)
	// ReadPermissions returns the permissions of the file at the given path.
	ReadPermissions(path string) (fs.FileMode, error)
	// WriteOwner sets the owner and group of path.
	// If path is a symbolic link, the link itself is re-owned via Lchown (not the target).
	WriteOwner(path string, user principal.User, group principal.Group, recursive bool) error
	// WriteOwnerByName looks up the user and group by name and sets ownership of the file at path.
	WriteOwnerByName(path string, userName string, groupName string, recursive bool) error
	// WritePermissions sets the permissions of the file at the given path.
	WritePermissions(path string, perms fs.FileMode, recursive bool) error
	// ReadFile reads whole file as long as it's size is less than the maxFileSize argument.
	// This helper method ensures we avoid reading a very large file accidentally.
	// A negative maxFileSize will disable the file size check.
	ReadFile(path string, maxFileSize int64) ([]byte, error)
	// WriteFile writes payload to a file.
	// After writing the file it also updates the permissions as required.
	// If a file exists at the path, it overwrites it with new contents.
	//
	// Caller should ensure payload is not too big such that ReadFile cannot read it because of the file size limit.
	WriteFile(path string, payload []byte) error

	// AtomicWriteFile writes payload to path using a write-to-temp-then-rename strategy,
	// ensuring readers never observe a partially-written file. The temp file is created
	// in the same directory as path (guaranteeing a same-filesystem rename). perm is
	// applied to the temp file before the rename so the final file is never visible with
	// incorrect permissions. The temp file is fsynced before the rename and path's
	// directory after it; the directory's parent is not, so a directory the caller has
	// just created is not made durable. A FileSyncError means payload was written to
	// path but may not survive a power cut; any other error leaves path unchanged.
	AtomicWriteFile(path string, payload []byte, perm fs.FileMode) error

	// AtomicCopyFile installs a copy of src at dst through a temp file in dst's
	// directory and a rename, with AtomicWriteFile's guarantees. It works while dst
	// is a running executable. dst's directory must exist; a symlink at dst is
	// replaced, not followed; temp files a killed earlier copy left are removed.
	AtomicCopyFile(src, dst string, perm fs.FileMode) error

	// AppendToFile appends payload to a file. If the file does not exist, it will be created.
	// The file and then its directory are fsynced after the write. A FileSyncError
	// means payload was appended but may not survive a power cut.
	AppendToFile(path string, payload []byte) error

	// RemoveAll removes the path and its contents
	// It is a wrapper of os.RemoveAll. This interface exists to help us mock the functionality during tests.
	RemoveAll(path string) error

	// RemoveContents removes all files and subdirectories inside a directory but preserves the directory itself.
	// Returns an error if the path does not exist or is not a directory.
	RemoveContents(path string) error

	// ExcludeFromPath trims the path by removing the first occurrence, closest to the filesystem root,
	// matching any excluded element from the path, and it's all children.
	// For example, for a location "/a/b/c/d/f" and exclusions = ["d", "e", "f"] it returns "/a/b/c"
	ExcludeFromPath(fullPath string, exclusions []string) (string, error)

	// FindParentPath returns full path to the parent directory given the full path of a work(child) directory
	// Here parentDirName can be any parent in the path.
	//
	// For example, for childDir = "/a/b/c/d/e" and parentDirName="c", it will return "/a/b/c"
	// If the input is already the parent, it will return as it is
	FindParentPath(childDir string, parentDirName string) (string, error)
}
