package hostfs

import (
	"os"

	"golang.org/x/sys/windows"
)

func hostSpace(directory *os.File, total bool) (uint64, error) {
	name := make([]uint16, 512)
	for {
		n, err := windows.GetFinalPathNameByHandle(windows.Handle(directory.Fd()), &name[0], uint32(len(name)), 0)
		if err != nil {
			return 0, err
		}
		if n < uint32(len(name)) {
			var available, capacity uint64
			err := windows.GetDiskFreeSpaceEx(&name[0], &available, &capacity, nil)
			if total {
				return capacity, err
			}
			return available, err
		}
		name = make([]uint16, int(n)+1)
	}
}
