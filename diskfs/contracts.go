package diskfs

// SPDX-License-Identifier: GPL-3.0-or-later

import (
	"context"
	"io"
	"io/fs"
	"time"
)

// EntryType is a bit set describing the kind and I/O capabilities of a entry.
type EntryType uint32

// File types and capability bits.
const (
	TypeRegular EntryType = 1 << iota
	TypeDirectory
	TypeSeekable
	TypeSymlink
	TypeFIFO
	TypeCharacterDevice
	TypeBlockDevice
	TypeSocket
)

// OpenFlags select access and mutation semantics for Open.
type OpenFlags uint32

// Open access and mutation bits.
const (
	OpenRead OpenFlags = 1 << iota
	OpenWrite
	OpenCreate
	OpenExclusive
	OpenTruncate
	OpenAppend
	OpenAlwaysAppend
	OpenDirectory
)

// Writable reports whether the flags request write access.
func (f OpenFlags) Writable() bool { return f&OpenWrite != 0 }

// OpenOptions describes one file or directory open request.
type OpenOptions struct {
	Flags OpenFlags
	Mode  fs.FileMode
}

// FileAttributes contains the portable DOS-style attributes for DOS files.
type FileAttributes uint32

// Portable DOS-style attribute bits.
const (
	AttributeReadOnly FileAttributes = 1 << iota
	AttributeHidden
	AttributeSystem
	_
	_
	AttributeArchive
)

// AttributeMask contains every currently defined FileAttributes bit.
const AttributeMask = AttributeReadOnly | AttributeHidden | AttributeSystem | AttributeArchive

// Info is the portable metadata snapshot returned for one entry.
type Info struct {
	Name       string
	Type       EntryType
	Mode       fs.FileMode
	Size       uint64
	Attributes FileAttributes
	CreateTime time.Time
	ModTime    time.Time
	AccessTime time.Time
	ChangeTime time.Time
	UID        uint32
	GID        uint32
	Inode      uint64
	// Device identifies the filesystem/device containing the inode and is
	// part of stable node identity. It is distinct from DeviceMajor/Minor.
	Device uint64
	// DeviceMajor and DeviceMinor identify a character or block device entry.
	// They are zero for other node kinds.
	DeviceMajor uint32
	DeviceMinor uint32
	// FATStartCluster is the entry's first cluster on FAT. Zero means no data
	// cluster or metadata supplied by another filesystem.
	FATStartCluster uint32
}

// IsDir reports whether the node is a directory.
func (i Info) IsDir() bool { return i.Type&TypeDirectory != 0 }

// IsSymlink reports whether the node is a symbolic link.
func (i Info) IsSymlink() bool { return i.Type&TypeSymlink != 0 }

// IsFIFO reports whether the node is a named pipe.
func (i Info) IsFIFO() bool { return i.Type&TypeFIFO != 0 }

// IsCharacterDevice reports whether the node is a character device.
func (i Info) IsCharacterDevice() bool { return i.Type&TypeCharacterDevice != 0 }

// IsBlockDevice reports whether the node is a block device.
func (i Info) IsBlockDevice() bool { return i.Type&TypeBlockDevice != 0 }

// IsSocket reports whether the node is a Unix-domain socket ientry.
func (i Info) IsSocket() bool { return i.Type&TypeSocket != 0 }

// DirEntry couples a child name with its metadata from one directory snapshot.
type DirEntry struct {
	Name string
	Info Info
}

// NativeDOSDirEntry couples a normal directory entry with the authoritative
// space-padded 8+3 OEM name stored by the backing filesystem. ShortName uses
// the on-disk FAT convention, including 0x05 for a leading 0xE5 byte.
type NativeDOSDirEntry struct {
	Entry     DirEntry
	ShortName [11]byte
}

// NativeDOSDirectory is one atomic directory snapshot. OEMCodepage identifies
// the encoding of every ShortName in Entries; zero is not a wildcard.
type NativeDOSDirectory struct {
	OEMCodepage uint32
	Entries     []NativeDOSDirEntry
}

// NativeDOSDirectoryProvider is an optional capability for filesystems whose
// directory records contain authoritative DOS short names. Implementations
// return ErrNotSupported when the selected path has no native DOS namespace.
type NativeDOSDirectoryProvider interface {
	ReadNativeDOSDir(context.Context, string) (NativeDOSDirectory, error)
}

// FATGeometry describes the mounted volume, in sectors relative to its start.
type FATGeometry struct {
	FATBits, Media, Dirty                                       byte
	SectorSize, ClusterSectors, Reserved, FATCopies, FATSectors uint32
	RootEntries, RootStart, DataStart, DataClusters, Sectors    uint32
	VolumeID                                                    uint32
}

type FATGeometryProvider interface {
	FATGeometry(context.Context) (FATGeometry, error)
}

// FATAllocation holds allocation metadata and a snapshot of the active FAT.
type FATAllocation struct {
	Geometry     FATGeometry
	FreeClusters uint32
	FirstSector  [512]byte
	FAT12        []byte // entire table for FAT12 volumes with at most 12 sectors per copy
}

type FATAllocationProvider interface {
	FATAllocation(context.Context) (FATAllocation, error)
}

// VolumeSectorReader reads a mounted volume in 512-byte sectors.
type VolumeSectorReader interface {
	ReadVolumeSectors(context.Context, uint32, []byte) error
}

// VolumeSectorWriter writes a mounted volume in 512-byte sectors.
type VolumeSectorWriter interface {
	WriteVolumeSectors(context.Context, uint32, []byte) error
}

// VolumeRevisionProvider reports changes that invalidate filesystem references
// held by callers, such as a write through a raw sector interface.
type VolumeRevisionProvider interface {
	VolumeRevision() uint64
}

// AttrUpdate selects metadata fields to change; nil fields remain unchanged.
type AttrUpdate struct {
	Mode       *fs.FileMode
	UID        *uint32
	GID        *uint32
	Size       *uint64
	Attributes *FileAttributes
	CreateTime *time.Time
	AccessTime *time.Time
	ModTime    *time.Time
}

// Handle is positional so that frontends can map concurrent kernel requests
// without sharing an implicit seek cursor.
type Handle interface {
	io.ReaderAt
	io.WriterAt
	Stat(context.Context) (Info, error)
	Truncate(context.Context, uint64) error
	Sync(context.Context) error
	Close() error
}

// ObjectIdentity is opaque evidence of the object retained by an open handle.
// Compare it only while both originating handles remain open. Identity does
// not grant I/O authority, own a handle, or extend its lifetime. SameObject must
// be symmetric and return ErrNotSupported when the providers cannot establish
// either equality or distinctness; an unknown domain must not mean "different".
type ObjectIdentity interface {
	SameObject(ObjectIdentity) (bool, error)
}

// Host files, image entries and built-in files are disjoint object domains.
type ObjectDomain uint8

const (
	HostFileObject ObjectDomain = iota + 1
	ImageFileObject
	BuiltinFileObject
)

type ScopedObjectIdentity interface {
	ObjectIdentity
	Domain() ObjectDomain
}

func CompareObjects(left, right ObjectIdentity) (bool, error) {
	a, aScoped := left.(ScopedObjectIdentity)
	b, bScoped := right.(ScopedObjectIdentity)
	if aScoped && bScoped && a.Domain() != 0 && b.Domain() != 0 && a.Domain() != b.Domain() {
		return false, nil
	}
	return left.SameObject(right)
}

// HandleIdentityProvider is an optional opened-object capability. A successful
// Identity refers to the actual object retained by the handle, never a new
// pathname lookup. The handle's Stat and Truncate must likewise operate on that
// object after namespace changes. On failure Identity returns nil evidence.
// Implementations may refuse unsupported object/storage kinds. Metadata fields
// alone, including zero or synthesized Device/Inode, do not grant this capability.
type HandleIdentityProvider interface {
	Identity(context.Context) (ObjectIdentity, error)
}

// HandleAttrSetter is the optional descriptor-based metadata capability.
// It must update the opened object itself, including after rename/unlink;
// implementations must not resolve the name used to open the handle again.
type HandleAttrSetter interface {
	SetAttr(context.Context, AttrUpdate) error
}

// OpenFileNamespace lets a directory mutate the entry retained by a handle.
// The source path must still identify that entry. RenameOpen requires a free
// destination and keeps the handle live. RemoveOpen consumes it on success.
// Separate opens to the source prevent either operation.
type OpenFileNamespace interface {
	RemoveOpen(context.Context, string, Handle) error
	RenameOpen(context.Context, string, string, Handle) error
}

// Directory is one DOS drive backing. Paths are absolute within its root
// and use slash separators on every host OS.
type Directory interface {
	Stat(context.Context, string) (Info, error)
	Open(context.Context, string, OpenOptions) (Handle, error)
	ReadDir(context.Context, string) ([]DirEntry, error)
	Mkdir(context.Context, string, fs.FileMode) error
	Remove(context.Context, string, bool) error
	Rename(context.Context, string, string) error
	SetAttr(context.Context, string, AttrUpdate) error
	Close(context.Context) error
}

// ReadlinkProvider is the optional capability implemented by volumes that
// expose symbolic links. Readlink returns the link target exactly as stored;
// it does not resolve the target.
type ReadlinkProvider interface {
	Readlink(context.Context, string) (string, error)
}
