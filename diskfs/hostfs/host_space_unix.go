//go:build linux || darwin

package hostfs

import (
	"os"

	"golang.org/x/sys/unix"
)

func hostSpace(directory *os.File, total bool) (uint64, error) {
	var stats unix.Statfs_t
	if err := unix.Fstatfs(int(directory.Fd()), &stats); err != nil {
		return 0, err
	}
	if total {
		return uint64(stats.Blocks) * uint64(stats.Bsize), nil
	}
	if stats.Bavail <= 0 {
		return 0, nil
	}
	return uint64(stats.Bavail) * uint64(stats.Bsize), nil
}
