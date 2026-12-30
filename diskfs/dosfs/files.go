// SPDX-License-Identifier: GPL-3.0-or-later
// Package dosfs provides DOS 8.3 filesystem views without a guest ABI.
package dosfs

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"reflect"
	"slices"
	"strings"

	"go.one-one.info/dos83"
	"go.one-one.info/emulation/diskfs"
	"go.one-one.info/emulation/diskfs/shortview"
)

// ErrNotDirectory retains the cause until the guest ABI translates it.
var ErrNotDirectory = errors.New("dosfs: not a directory")

type Options struct {
	Drives      int                // zero means 16
	OEMCodepage uint32             // zero means CP437
	Directories []diskfs.Directory // nil entries are empty drives
}

type drive struct {
	directory diskfs.Directory
	view      *shortview.View
	rootFiles []*shortview.RootFile
}

// Files owns 8.3 views and borrows the drive backings. Callers own returned file handles.
// It has no current drive, CWD, DMA, FCB, search cursor or handle-number table.
// Each operation takes an absolute path within a drive; the guest adapter is
// responsible for resolving its current-directory state. The caller serializes
// operations on a Files instance.
type Files struct {
	codepage    uint32
	drives      []drive
	opens       map[*OpenSet]struct{} // live capability providers, never guest state
	physical    *Files
	assignments []int
}

func New(options Options) (*Files, error) {
	count := options.Drives
	if count == 0 {
		count = 16
	}
	if count < 1 || count > 16 || len(options.Directories) > count {
		return nil, diskfs.ErrInvalidArgument
	}
	page := options.OEMCodepage
	if page == 0 {
		page = 437
	}
	if _, err := dos83.New(page); err != nil {
		return nil, err
	}
	f := &Files{codepage: page, drives: make([]drive, count), opens: make(map[*OpenSet]struct{})}
	for index, directory := range options.Directories {
		f.drives[index].directory = directory
	}
	return f, nil
}

// WithDriveAssignments creates an independent logical namespace over the
// same roots, short names and live opens. The physical Files owns their views.
func (f *Files) WithDriveAssignments(count int) *Files {
	physical := f.Physical()
	mapped := &Files{
		codepage: physical.codepage, drives: physical.drives, opens: physical.opens,
		physical: physical, assignments: make([]int, count),
	}
	mapped.ResetAssignments()
	return mapped
}

// Physical returns the underlying fixed drive table.
func (f *Files) Physical() *Files {
	if f.physical != nil {
		return f.physical
	}
	return f
}

// PhysicalDrive translates a logical slot even when it has no backing.
func (f *Files) PhysicalDrive(drive int) int {
	if drive < 0 || drive >= f.Drives() {
		return -1
	}
	if f.physical != nil {
		return f.assignments[drive]
	}
	return drive
}

// AssignDrive changes one slot in an assignment view and reports whether it changed.
func (f *Files) AssignDrive(logical, physical int) bool {
	if logical < 0 || logical >= len(f.assignments) || physical < 0 || physical >= len(f.assignments) || f.assignments[logical] == physical {
		return false
	}
	f.assignments[logical] = physical
	return true
}

// ResetAssignments restores the identity map and reports whether it changed.
func (f *Files) ResetAssignments() bool {
	changed := false
	for i, physical := range f.assignments {
		if i != physical {
			f.assignments[i] = i
			changed = true
		}
	}
	return changed
}

func (f *Files) Drives() int {
	if f.physical != nil {
		return len(f.assignments)
	}
	return len(f.drives)
}

func (f *Files) Codepage() uint32 { return f.codepage }

func (f *Files) Available(drive int) bool {
	physical := f.PhysicalDrive(drive)
	return physical >= 0 && physical < len(f.drives) && f.drives[physical].directory != nil
}

func (f *Files) FreeBytes(ctx context.Context, drive int) (uint64, error) {
	if !f.Available(drive) {
		return 0, diskfs.ErrNotExist
	}
	volume, ok := f.drives[f.PhysicalDrive(drive)].directory.(interface {
		FreeBytes(context.Context) (uint64, error)
	})
	if !ok {
		return 0, diskfs.ErrNotSupported
	}
	return volume.FreeBytes(ctx)
}

func (f *Files) TotalBytes(ctx context.Context, drive int) (uint64, error) {
	if !f.Available(drive) {
		return 0, diskfs.ErrNotExist
	}
	volume, ok := f.drives[f.PhysicalDrive(drive)].directory.(interface {
		TotalBytes(context.Context) (uint64, error)
	})
	if !ok {
		return 0, diskfs.ErrNotSupported
	}
	return volume.TotalBytes(ctx)
}

func (f *Files) FATGeometry(ctx context.Context, drive int) (diskfs.FATGeometry, error) {
	if !f.Available(drive) {
		return diskfs.FATGeometry{}, diskfs.ErrNotExist
	}
	volume, ok := f.drives[f.PhysicalDrive(drive)].directory.(diskfs.FATGeometryProvider)
	if !ok {
		return diskfs.FATGeometry{}, diskfs.ErrNotSupported
	}
	return volume.FATGeometry(ctx)
}

func (f *Files) FATAllocation(ctx context.Context, drive int) (diskfs.FATAllocation, error) {
	if !f.Available(drive) {
		return diskfs.FATAllocation{}, diskfs.ErrNotExist
	}
	volume, ok := f.drives[f.PhysicalDrive(drive)].directory.(diskfs.FATAllocationProvider)
	if !ok {
		return diskfs.FATAllocation{}, diskfs.ErrNotSupported
	}
	return volume.FATAllocation(ctx)
}

func (f *Files) ReadVolumeSectors(ctx context.Context, drive int, sector uint32, data []byte) error {
	if !f.Available(drive) {
		return diskfs.ErrNotExist
	}
	volume, ok := f.drives[f.PhysicalDrive(drive)].directory.(diskfs.VolumeSectorReader)
	if !ok {
		return diskfs.ErrNotSupported
	}
	return volume.ReadVolumeSectors(ctx, sector, data)
}

func (f *Files) WriteVolumeSectors(ctx context.Context, drive int, sector uint32, data []byte) error {
	if !f.Available(drive) {
		return diskfs.ErrNotExist
	}
	volume, ok := f.drives[f.PhysicalDrive(drive)].directory.(diskfs.VolumeSectorWriter)
	if !ok {
		return diskfs.ErrNotSupported
	}
	return volume.WriteVolumeSectors(ctx, sector, data)
}

// VolumeRevision is zero when the backing does not report external changes.
func (f *Files) VolumeRevision(drive int) uint64 {
	if f.Available(drive) {
		if volume, ok := f.drives[f.PhysicalDrive(drive)].directory.(diskfs.VolumeRevisionProvider); ok {
			return volume.VolumeRevision()
		}
	}
	return 0
}

func (f *Files) VolumeLabel(ctx context.Context, drive int) ([11]byte, error) {
	if !f.Available(drive) {
		return [11]byte{}, diskfs.ErrNotExist
	}
	volume, ok := f.drives[f.PhysicalDrive(drive)].directory.(interface {
		VolumeLabel(context.Context) ([11]byte, error)
	})
	if !ok {
		return [11]byte{}, diskfs.ErrNotSupported
	}
	return volume.VolumeLabel(ctx)
}

// SameRoot reports whether the two drives borrow the same backing.
func (f *Files) SameRoot(a, b int) bool {
	a, b = f.PhysicalDrive(a), f.PhysicalDrive(b)
	return a >= 0 && b >= 0 && a < len(f.drives) && b < len(f.drives) &&
		sameBacking(f.drives[a].directory, f.drives[b].directory)
}

func sameBacking(a, b diskfs.Directory) bool {
	return a != nil && reflect.ValueOf(a).Comparable() && a == b
}

// PublishRootFile reserves an immutable DOS root entry on a drive and its
// aliases. The returned function withdraws the entry, including after a reset.
func (f *Files) PublishRootFile(ctx context.Context, drive int, name, data string) (func(), error) {
	drive = f.PhysicalDrive(drive)
	f = f.Physical()
	view, err := f.view(ctx, drive)
	if err != nil {
		return nil, err
	}
	file := shortview.NewRootFile(name, data)
	if err := view.AddRootFile(file); err != nil {
		return nil, err
	}
	var roots []int
	for index := range f.drives {
		if index == drive || f.SameRoot(drive, index) {
			roots = append(roots, index)
			d := &f.drives[index]
			d.rootFiles = append(d.rootFiles, file)
		}
	}
	return func() {
		for _, index := range roots {
			d := &f.drives[index]
			d.rootFiles = slices.DeleteFunc(d.rootFiles, func(entry *shortview.RootFile) bool { return entry == file })
			if d.view != nil {
				d.view.RemoveRootFile(file)
			}
		}
	}, nil
}

// Resolve accepts decoded DOS names. A caller has already selected the drive;
// colons are invalid here. Dot-dot at the root stays at the root.
// ABI-specific length and wildcard rules belong above.
func Resolve(directory, name string) (string, error) {
	directory = strings.ReplaceAll(directory, "\\", "/")
	name = strings.ReplaceAll(name, "\\", "/")
	if !strings.HasPrefix(directory, "/") || strings.ContainsAny(directory+name, ":\x00") {
		return "", diskfs.ErrInvalidPath
	}
	if strings.HasPrefix(name, "/") {
		return path.Clean(name), nil
	}
	return path.Join(directory, name), nil
}

func (f *Files) view(ctx context.Context, index int) (*shortview.View, error) {
	if index < 0 || index >= f.Drives() {
		return nil, diskfs.ErrInvalidArgument
	}
	index = f.PhysicalDrive(index)
	if index >= len(f.drives) {
		return nil, diskfs.ErrNotExist
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d := &f.drives[index]
	if d.view != nil {
		return d.view, nil
	}
	if d.directory == nil {
		return nil, diskfs.ErrNotExist
	}
	for _, other := range f.drives {
		if other.view != nil && sameBacking(other.directory, d.directory) {
			d.view = other.view
			return d.view, nil
		}
	}
	view, err := shortview.New(d.directory, shortview.Options{OEMCodepage: f.codepage})
	if err != nil {
		return nil, err
	}
	for _, file := range d.rootFiles {
		if err := view.AddRootFile(file); err != nil {
			return nil, err
		}
	}
	d.view = view
	return view, nil
}

func (f *Files) at(ctx context.Context, drive int, name string) (*shortview.View, string, error) {
	if !strings.HasPrefix(name, "/") || strings.ContainsAny(name, ":\x00\\") {
		return nil, "", diskfs.ErrInvalidPath
	}
	v, err := f.view(ctx, drive)
	return v, path.Clean(name), err
}

func (f *Files) Stat(ctx context.Context, drive int, name string) (diskfs.Info, error) {
	v, p, err := f.at(ctx, drive, name)
	if err != nil {
		return diskfs.Info{}, err
	}
	return v.Stat(ctx, p)
}

func (f *Files) ReadDir(ctx context.Context, drive int, name string) ([]diskfs.DirEntry, error) {
	v, p, err := f.at(ctx, drive, name)
	if err != nil {
		return nil, err
	}
	return v.ReadDir(ctx, p)
}

// LookupComponent resolves a child in a DOS directory to both its names.
func (f *Files) LookupComponent(ctx context.Context, drive int, parent, part string, directory bool) (short, canonical string, err error) {
	v, p, err := f.at(ctx, drive, parent)
	if err != nil {
		return "", "", err
	}
	return v.LookupComponent(ctx, p, part, directory)
}

func (f *Files) Open(ctx context.Context, drive int, name string, options diskfs.OpenOptions) (diskfs.Handle, error) {
	v, p, err := f.at(ctx, drive, name)
	if err != nil {
		return nil, err
	}
	return v.Open(ctx, p, options)
}

func (f *Files) Mkdir(ctx context.Context, drive int, name string, mode fs.FileMode) error {
	v, p, err := f.at(ctx, drive, name)
	if err != nil {
		return err
	}
	return v.Mkdir(ctx, p, mode)
}

func (f *Files) Remove(ctx context.Context, drive int, name string, directory bool) error {
	v, p, err := f.at(ctx, drive, name)
	if err != nil {
		return err
	}
	return v.Remove(ctx, p, directory)
}

func (f *Files) RemoveOpen(ctx context.Context, drive int, name string, retained diskfs.Handle) error {
	v, p, err := f.at(ctx, drive, name)
	if err != nil {
		return err
	}
	return v.RemoveOpen(ctx, p, retained)
}

func (f *Files) Rename(ctx context.Context, drive int, oldName, newName string) error {
	v, old, err := f.at(ctx, drive, oldName)
	if err != nil {
		return err
	}
	_, next, err := f.at(ctx, drive, newName)
	if err != nil {
		return err
	}
	return v.Rename(ctx, old, next)
}

func (f *Files) RenameOpen(ctx context.Context, drive int, oldName, newName string, retained diskfs.Handle) error {
	v, old, err := f.at(ctx, drive, oldName)
	if err != nil {
		return err
	}
	_, next, err := f.at(ctx, drive, newName)
	if err != nil {
		return err
	}
	return v.RenameOpen(ctx, old, next, retained)
}

func (f *Files) SetAttr(ctx context.Context, drive int, name string, update diskfs.AttrUpdate) error {
	v, p, err := f.at(ctx, drive, name)
	if err != nil {
		return err
	}
	return v.SetAttr(ctx, p, update)
}

// Reset releases a view, not file handles. Resetting an FCB drive additionally
// closes its own handles in the FCB adapter. A directory change needs no reset.
func (f *Files) Reset(ctx context.Context, drive int) error {
	if drive < 0 || drive >= f.Drives() {
		return diskfs.ErrInvalidArgument
	}
	drive = f.PhysicalDrive(drive)
	if drive >= len(f.drives) {
		return nil
	}
	d := &f.drives[drive]
	if d.view == nil {
		return nil
	}
	v := d.view
	d.view = nil
	for _, other := range f.drives {
		if other.view == v {
			return nil
		}
	}
	return v.Close(ctx)
}

func (f *Files) Close(ctx context.Context) error {
	if f.physical != nil {
		return nil
	}
	var result error
	for i := range f.drives {
		result = errors.Join(result, f.Reset(ctx, i))
	}
	return result
}

func (f *Files) CachedDrives() []bool {
	result := make([]bool, f.Drives())
	for i := range result {
		if drive := f.PhysicalDrive(i); drive < len(f.drives) {
			result[i] = f.drives[drive].view != nil
		}
	}
	return result
}
