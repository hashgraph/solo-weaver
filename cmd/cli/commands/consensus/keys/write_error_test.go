// SPDX-License-Identifier: Apache-2.0

package keys

import (
	"testing"

	"github.com/automa-saga/errx"
	"github.com/hashgraph/solo-weaver/pkg/fsx"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteKeysError(t *testing.T) {
	t.Parallel()
	const dir = "/opt/solo/weaver/consensus/keys"
	notImported := "The keys were not imported; once the disk is checked, run 'solo-provisioner consensus keys import --experimental --keys-dir " + dir + " --namespace hedera --node-id 0'"

	tests := []struct {
		name      string
		err       error
		syncHints []string
		wantHints []string
		wantSync  bool
	}{
		{
			name: "written but not synced",
			err:  errorx.Decorate(fsx.FileSyncError.New("failed to fsync directory %s", dir), "write %q", dir+"/s-private.pem"),
			wantHints: []string{
				`The key files in "` + dir + `" were written but not synced to disk; check the disk (dmesg | tail), then run 'sudo sync ` + dir + `'. A re-run finds the files and does not sync them`,
				"Check the set with 'solo-provisioner consensus keys verify --experimental --keys-dir " + dir + "' and the same key-type flags as this run; 'solo-provisioner consensus keys inspect --experimental --keys-dir " + dir + "' shows the gRPC certificate hash",
			},
			wantSync: true,
		},
		{
			name:      "written but not synced, with a caller hint",
			err:       fsx.FileSyncError.New("failed to fsync directory %s", dir),
			syncHints: []string{notImported},
			wantHints: []string{
				`The key files in "` + dir + `" were written but not synced to disk; check the disk (dmesg | tail), then run 'sudo sync ` + dir + `'. A re-run finds the files and does not sync them`,
				"Check the set with 'solo-provisioner consensus keys verify --experimental --keys-dir " + dir + "' and the same key-type flags as this run; 'solo-provisioner consensus keys inspect --experimental --keys-dir " + dir + "' shows the gRPC certificate hash",
				notImported,
			},
			wantSync: true,
		},
		{
			name:      "not written",
			err:       errorx.ExternalError.New("no space left on device"),
			syncHints: []string{notImported},
			wantHints: []string{`ensure "` + dir + `" is writable and has enough space`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := writeKeysError(tt.err, dir, tt.syncHints...)

			reason, ok := errx.ReasonOf(got)
			require.True(t, ok)
			assert.Equal(t, reasons.Internal, reason)
			hints, _ := errx.Hints(got)
			assert.Equal(t, tt.wantHints, hints)
			assert.Equal(t, tt.wantSync, errorx.IsOfType(got, fsx.FileSyncError))
		})
	}
}
