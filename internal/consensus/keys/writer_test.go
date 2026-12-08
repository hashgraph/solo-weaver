// SPDX-License-Identifier: Apache-2.0

package keys

import (
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/hashgraph/solo-weaver/pkg/fsx"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteToDir_SyncFailureStillWritesTheWholeSet(t *testing.T) {
	set, err := Generate(GenerateOptions{MachineID: "m-uuid", Identity: "op-a"})
	require.NoError(t, err)
	dir := t.TempDir()

	// The first file lands but its directory sync fails. Stopping there would
	// leave a private key without its certificates, which a re-run without
	// --overwrite keeps as it is.
	failSyncAfterWriting(t, FileGossipPrivate)

	err = set.WriteToDir(dir)

	require.Error(t, err)
	assert.True(t, errorx.IsOfType(err, fsx.FileSyncError), "got %v", err)
	report, verifyErr := VerifyDir(dir, Selectors{Gossip: true, Grpc: true})
	require.NoError(t, verifyErr)
	assert.True(t, report.OK(), "the whole set is in place and matches: %+v", report.Findings)
}

// failSyncAfterWriting makes atomicWriteFile write every file for real, then
// report a failed directory sync for the file called name. Tests that call it
// must not run in parallel.
func failSyncAfterWriting(t *testing.T, name string) {
	t.Helper()
	orig := atomicWriteFile
	t.Cleanup(func() { atomicWriteFile = orig })
	atomicWriteFile = func(path string, payload []byte, perm fs.FileMode) error {
		if err := orig(path, payload, perm); err != nil {
			return err
		}
		if filepath.Base(path) == name {
			return fsx.FileSyncError.New("failed to fsync directory %s", filepath.Dir(path))
		}
		return nil
	}
}
