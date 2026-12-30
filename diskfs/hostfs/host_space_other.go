//go:build !linux && !darwin && !windows

package hostfs

import (
	"os"

	"go.one-one.info/emulation/diskfs"
)

func hostSpace(*os.File, bool) (uint64, error) {
	return 0, diskfs.ErrNotSupported
}
