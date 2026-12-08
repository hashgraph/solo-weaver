// SPDX-License-Identifier: Apache-2.0

package keys

import (
	"fmt"

	"github.com/automa-saga/errx"
	"github.com/hashgraph/solo-weaver/pkg/fsx"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
)

// writeKeysError decorates a failed write of key files into dir (WriteToDir or
// Export). A FileSyncError means every key file was written but may not survive
// a power cut; syncHints are added for that case only.
func writeKeysError(err error, dir string, syncHints ...string) error {
	if errorx.IsOfType(err, fsx.FileSyncError) {
		hints := append([]string{
			fmt.Sprintf("The key files in %q were written but not synced to disk; check the disk (dmesg | tail), then run 'sudo sync %s'. A re-run finds the files and does not sync them", dir, dir),
			fmt.Sprintf("Check the set with 'solo-provisioner consensus keys verify --experimental --keys-dir %s' and the same key-type flags as this run; 'solo-provisioner consensus keys inspect --experimental --keys-dir %s' shows the gRPC certificate hash", dir, dir),
		}, syncHints...)
		return errx.Decorate(err, reasons.Internal, hints...)
	}
	return errx.Decorate(err, reasons.Internal,
		fmt.Sprintf("ensure %q is writable and has enough space", dir))
}
