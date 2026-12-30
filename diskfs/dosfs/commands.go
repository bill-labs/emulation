package dosfs

import (
	"context"
	"fmt"

	"go.one-one.info/emulation/diskfs"
)

// Directories provides the current directory of each drive. A Z80 DOS
// session and a future host console can both use the same Files service.
type Directories interface {
	Directory(drive int) (string, bool)
	SetDirectory(drive int, path string) error
}

type Operation uint8

const (
	ChangeDirectory Operation = iota
	MakeDirectory
	RemoveDirectory
	RenameFile
	EraseFile
)

type Request struct {
	Operation Operation
	Path      string
	Target    string // destination for RenameFile
}

// Execute applies a typed file operation to the 8.3 drive view. Request
// paths are DOS data and do not pass through a shell or the host namespace.
func (f *Files) Execute(ctx context.Context, dirs Directories, current int, request Request) error {
	drive, name, err := resolvePath(dirs, current, request.Path)
	if err != nil {
		return err
	}
	switch request.Operation {
	case ChangeDirectory:
		return dirs.SetDirectory(drive, name)
	case MakeDirectory:
		return f.Mkdir(ctx, drive, name, 0o777)
	case RemoveDirectory:
		return f.Remove(ctx, drive, name, true)
	case EraseFile:
		if err := f.CheckPathOpen(ctx, drive, name); err != nil {
			return err
		}
		return f.Remove(ctx, drive, name, false)
	case RenameFile:
		other, target, err := resolvePath(dirs, drive, request.Target)
		if err != nil {
			return err
		}
		if drive != other {
			return diskfs.ErrCrossDevice
		}
		if err := f.CheckPathOpen(ctx, drive, name); err != nil {
			return err
		}
		return f.Rename(ctx, drive, name, target)
	}
	return diskfs.ErrInvalidArgument
}

func resolvePath(dirs Directories, drive int, name string) (int, string, error) {
	if len(name) >= 2 && name[1] == ':' {
		letter := name[0]
		if letter >= 'a' && letter <= 'z' {
			letter -= 'a' - 'A'
		}
		drive, name = int(letter)-'A', name[2:]
	}
	directory, ok := dirs.Directory(drive)
	if !ok {
		return 0, "", fmt.Errorf("invalid drive")
	}
	path, err := Resolve(directory, name)
	return drive, path, err
}
