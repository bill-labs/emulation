package shortview

// SPDX-License-Identifier: GPL-3.0-or-later

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	shortnames "go.one-one.info/dos83"
	"go.one-one.info/emulation/diskfs"
)

// ErrCodepageMismatch reports that a requested view codepage differs from the
// authoritative native short-name codepage of the backing filesystem.
var ErrCodepageMismatch = errors.New("dos83: OEM codepage mismatch")

const rootDirectoryID = "@dos83-root"

// Options configures a DOS view. Snapshot, when present, restores runtime
// mapper state; it does not make path-derived identities durable.
type Options struct {
	OEMCodepage uint32
	UnseenLimit int
	Snapshot    *shortnames.Snapshot
}

func readlink(ctx context.Context, directory diskfs.Directory, name string) (string, error) {
	provider, ok := directory.(diskfs.ReadlinkProvider)
	if !ok {
		return "", diskfs.ErrNotSupported
	}
	return provider.Readlink(ctx, name)
}

func readNativeDOSDir(ctx context.Context, directory diskfs.Directory, name string) (diskfs.NativeDOSDirectory, error) {
	provider, ok := directory.(diskfs.NativeDOSDirectoryProvider)
	if !ok {
		return diskfs.NativeDOSDirectory{}, diskfs.ErrNotSupported
	}
	return provider.ReadNativeDOSDir(ctx, name)
}

// View is a diskfs.Directory exposing only stable DOS aliases for a backend tree.
// Closing it never closes the shared backend.
type View struct {
	mu        sync.Mutex
	backend   diskfs.Directory
	mapper    *shortnames.Mapper
	generator *shortnames.Generator
	lastID    uint64
	rootFiles map[shortnames.Name]*RootFile
	closed    atomic.Bool
}

func mapperForOptions(options Options) (*shortnames.Mapper, error) {
	if options.Snapshot == nil {
		return shortnames.NewMapper(shortnames.MapperOptions{OEMCodepage: options.OEMCodepage, UnseenLimit: options.UnseenLimit})
	}
	mapper, err := shortnames.NewMapperFromSnapshot(*options.Snapshot)
	if err != nil {
		return nil, err
	}
	if options.OEMCodepage != 0 {
		generator, lookupErr := shortnames.New(options.OEMCodepage)
		if lookupErr != nil {
			return nil, lookupErr
		}
		if generator.Codepage() != mapper.Codepage() {
			return nil, ErrCodepageMismatch
		}
	}
	if options.UnseenLimit != 0 && options.UnseenLimit != options.Snapshot.UnseenLimit {
		return nil, fmt.Errorf("%w: unseen limit", shortnames.ErrInvalidOptions)
	}
	return mapper, nil
}

// New constructs a DOS view over the root of a directory backing.
func New(directory diskfs.Directory, options Options) (*View, error) {
	if directory == nil {
		return nil, diskfs.ErrInvalidArgument
	}
	mapper, err := mapperForOptions(options)
	if err != nil {
		return nil, err
	}
	generator, err := shortnames.New(mapper.Codepage())
	if err != nil {
		return nil, err
	}
	view := &View{backend: directory, mapper: mapper, generator: generator,
		rootFiles: make(map[shortnames.Name]*RootFile)}
	// Restored entries and retired move candidates must never share a new ID.
	if snapshot := options.Snapshot; snapshot != nil {
		reserve := func(id string) {
			if n, err := strconv.ParseUint(id, 10, 64); err == nil {
				view.lastID = max(view.lastID, n)
			}
		}
		for _, dir := range snapshot.Directories {
			reserve(dir.ID)
			for _, entry := range dir.Entries {
				reserve(entry.ID)
			}
		}
		for _, entry := range snapshot.Unseen {
			reserve(entry.ID)
			reserve(entry.Directory)
		}
	}
	return view, nil
}

func splitViewPath(name string) ([]string, error) {
	if name == "" || name[0] != '/' {
		return nil, diskfs.ErrInvalidPath
	}
	clean := path.Clean(name)
	if clean == "/" {
		return nil, nil
	}
	return strings.Split(strings.TrimPrefix(clean, "/"), "/"), nil
}

func canonicalChild(directory, name string) string {
	if directory == "/" {
		return "/" + name
	}
	return directory + "/" + name
}

func validCanonicalComponent(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsRune(name, '/') && !strings.ContainsRune(name, 0)
}

type scannedEntry struct {
	mapping   shortnames.Mapping
	info      diskfs.Info
	canonical string
	rootFile  *RootFile
}

type scannedDirectory struct {
	byAlias  map[shortnames.Name]scannedEntry
	mappings []shortnames.Mapping
	native   bool
}

func (view *View) scanDirectory(ctx context.Context, canonical, directoryID string) (scannedDirectory, error) {
	type sourceEntry struct {
		entry diskfs.DirEntry
		alias shortnames.Name
	}
	nativeDirectory, nativeErr := readNativeDOSDir(ctx, view.backend, canonical)
	native := nativeErr == nil
	var sources []sourceEntry
	if native {
		if nativeDirectory.OEMCodepage != view.mapper.Codepage() {
			return scannedDirectory{}, fmt.Errorf("%w: view cp%d, source cp%d", ErrCodepageMismatch, view.mapper.Codepage(), nativeDirectory.OEMCodepage)
		}
		sources = make([]sourceEntry, len(nativeDirectory.Entries))
		for index, entry := range nativeDirectory.Entries {
			sources[index] = sourceEntry{entry: entry.Entry, alias: shortnames.Name(entry.ShortName)}
		}
	} else {
		if !errors.Is(nativeErr, diskfs.ErrNotSupported) {
			return scannedDirectory{}, nativeErr
		}
		entries, err := view.backend.ReadDir(ctx, canonical)
		if err != nil {
			return scannedDirectory{}, err
		}
		sources = make([]sourceEntry, len(entries))
		for index, entry := range entries {
			sources[index].entry = entry
		}
	}
	sort.Slice(sources, func(left, right int) bool { return sources[left].entry.Name < sources[right].entry.Name })
	// An alias belongs to a directory entry. Reusing an inode or sharing it
	// through hard links must never transfer an alias to another spelling.
	// Mapper.Move updates the spelling for renames performed through this view.
	ids := make(map[string]string, len(sources))
	if !native {
		previous, err := view.mapper.List(directoryID)
		if err != nil {
			return scannedDirectory{}, err
		}
		for _, mapping := range previous {
			ids[mapping.Name] = mapping.ID
		}
	}
	mapperEntries := make([]shortnames.Entry, len(sources))
	infoByID := make(map[string]diskfs.Info, len(sources))
	for index, source := range sources {
		entry := source.entry
		if !validCanonicalComponent(entry.Name) || entry.Info.Name != entry.Name ||
			index != 0 && sources[index-1].entry.Name == entry.Name {
			return scannedDirectory{}, diskfs.ErrCorrupt
		}
		id := ids[entry.Name]
		if native {
			id = "native:" + canonicalChild(canonical, entry.Name)
		} else if id == "" {
			view.lastID++
			id = strconv.FormatUint(view.lastID, 10)
		}
		mapperEntries[index] = shortnames.Entry{ID: id, Name: entry.Name}
		infoByID[id] = entry.Info
	}
	var mappings []shortnames.Mapping
	if native {
		mappings = make([]shortnames.Mapping, len(sources))
		occupied := make(map[shortnames.Name]struct{}, len(sources))
		for index, source := range sources {
			short, err := view.generator.Display(source.alias)
			if err != nil {
				return scannedDirectory{}, diskfs.ErrCorrupt
			}
			parsed, err := view.generator.Parse(short)
			if err != nil || parsed != source.alias {
				return scannedDirectory{}, diskfs.ErrCorrupt
			}
			if _, duplicate := occupied[source.alias]; duplicate {
				return scannedDirectory{}, diskfs.ErrCorrupt
			}
			occupied[source.alias] = struct{}{}
			mappings[index] = shortnames.Mapping{
				Directory: directoryID,
				ID:        mapperEntries[index].ID,
				Name:      source.entry.Name,
				Alias:     source.alias,
				Short:     short,
			}
		}
		sort.Slice(mappings, func(left, right int) bool {
			return shortnames.Compare(mappings[left].Alias, mappings[right].Alias) < 0
		})
	} else {
		var err error
		mappings, err = view.mapper.Reconcile(directoryID, mapperEntries)
		if err != nil {
			return scannedDirectory{}, err
		}
	}

	result := make(map[shortnames.Name]scannedEntry, len(mappings))
	for _, mapping := range mappings {
		info, found := infoByID[mapping.ID]
		if !found {
			return scannedDirectory{}, diskfs.ErrCorrupt
		}
		info.Name = mapping.Short
		result[mapping.Alias] = scannedEntry{
			mapping: mapping, info: info, canonical: canonicalChild(canonical, mapping.Name),
		}
	}
	if canonical == "/" && len(view.rootFiles) > 0 {
		mappings = slices.DeleteFunc(mappings, func(mapping shortnames.Mapping) bool {
			return view.rootFiles[mapping.Alias] != nil
		})
		for alias, file := range view.rootFiles {
			name, err := view.generator.Display(alias)
			if err != nil {
				return scannedDirectory{}, diskfs.ErrCorrupt
			}
			mapping := shortnames.Mapping{Directory: directoryID, Name: name, Alias: alias, Short: name}
			result[alias] = scannedEntry{mapping: mapping, info: file.info(name), rootFile: file}
			mappings = append(mappings, mapping)
		}
		slices.SortFunc(mappings, func(a, b shortnames.Mapping) int {
			return shortnames.Compare(a.Alias, b.Alias)
		})
	}
	return scannedDirectory{byAlias: result, mappings: mappings, native: native}, nil
}

type resolvedPath struct {
	canonical string
	parent    string
	parentID  string
	id        string
	alias     shortnames.Name
	short     string
	info      diskfs.Info
	native    bool
	root      bool
	rootFile  *RootFile
}

func (view *View) walkParts(ctx context.Context, parts []string) (resolvedPath, error) {
	if len(parts) == 0 {
		info, err := view.backend.Stat(ctx, "/")
		if err != nil {
			return resolvedPath{}, err
		}
		info.Name = "/"
		return resolvedPath{canonical: "/", info: info, root: true}, nil
	}
	canonical := "/"
	directoryID := rootDirectoryID
	var result resolvedPath
	for i, component := range parts {
		alias, err := view.generator.Parse(component)
		if err != nil {
			return resolvedPath{}, fs.ErrNotExist
		}
		directory, err := view.scanDirectory(ctx, canonical, directoryID)
		if err != nil {
			return resolvedPath{}, err
		}
		entry, found := directory.byAlias[alias]
		if !found {
			return resolvedPath{}, fs.ErrNotExist
		}
		if entry.rootFile != nil && i < len(parts)-1 {
			return resolvedPath{}, fs.ErrNotExist
		}
		result = resolvedPath{
			canonical: entry.canonical,
			parent:    canonical,
			parentID:  directoryID,
			id:        entry.mapping.ID,
			alias:     entry.mapping.Alias,
			short:     entry.mapping.Short,
			info:      entry.info,
			native:    directory.native,
			rootFile:  entry.rootFile,
		}
		canonical = entry.canonical
		directoryID = entry.mapping.ID
	}
	return result, nil
}

func (view *View) resolveLocked(ctx context.Context, name string) (resolvedPath, error) {
	parts, err := splitViewPath(name)
	if err != nil {
		return resolvedPath{}, err
	}
	return view.walkParts(ctx, parts)
}

func (view *View) parentLocked(ctx context.Context, name string) (resolvedPath, string, shortnames.Name, string, error) {
	parts, err := splitViewPath(name)
	if err != nil || len(parts) == 0 {
		if err == nil {
			err = diskfs.ErrInvalidPath
		}
		return resolvedPath{}, "", shortnames.Name{}, "", err
	}
	alias, err := view.generator.Parse(parts[len(parts)-1])
	if err != nil {
		return resolvedPath{}, "", shortnames.Name{}, "", diskfs.ErrInvalidName
	}
	visible, err := view.generator.Display(alias)
	if err != nil {
		return resolvedPath{}, "", shortnames.Name{}, "", diskfs.ErrInvalidName
	}
	parent, err := view.walkParts(ctx, parts[:len(parts)-1])
	if err != nil {
		return resolvedPath{}, "", shortnames.Name{}, "", err
	}
	if parent.rootFile != nil {
		return resolvedPath{}, "", shortnames.Name{}, "", fs.ErrNotExist
	}
	directoryID := parent.id
	if parent.root {
		directoryID = rootDirectoryID
	}
	return parent, directoryID, alias, visible, nil
}

func (view *View) verifyResolved(ctx context.Context, resolved resolvedPath) bool {
	if resolved.root || resolved.rootFile != nil {
		return true
	}
	info, err := view.backend.Stat(ctx, resolved.canonical)
	if err != nil {
		return false
	}
	// Object identity guards the operation, independently of DOS naming.
	return info.Type == resolved.info.Type && (resolved.info.Inode == 0 ||
		info.Inode == resolved.info.Inode && info.Device == resolved.info.Device)
}

func (view *View) resolveVerifiedLocked(ctx context.Context, name string) (resolvedPath, error) {
	resolved, err := view.resolveLocked(ctx, name)
	if err != nil || view.verifyResolved(ctx, resolved) {
		return resolved, err
	}
	resolved, err = view.resolveLocked(ctx, name)
	if err != nil || !view.verifyResolved(ctx, resolved) {
		if err != nil {
			return resolvedPath{}, err
		}
		return resolvedPath{}, fs.ErrNotExist
	}
	return resolved, nil
}

func (view *View) checkOpen() error {
	if view.closed.Load() {
		return fs.ErrClosed
	}
	return nil
}

// Stat resolves every component through the DOS namespace.
func (view *View) Stat(ctx context.Context, name string) (diskfs.Info, error) {
	view.mu.Lock()
	defer view.mu.Unlock()
	if err := view.checkOpen(); err != nil {
		return diskfs.Info{}, err
	}
	resolved, err := view.resolveLocked(ctx, name)
	if err != nil {
		return diskfs.Info{}, err
	}
	if resolved.rootFile != nil {
		return resolved.info, nil
	}
	info, err := view.backend.Stat(ctx, resolved.canonical)
	if err != nil {
		return diskfs.Info{}, err
	}
	if resolved.root {
		info.Name = "/"
	} else {
		info.Name = resolved.short
	}
	return info, nil
}

// Readlink resolves the link name through the DOS namespace and returns the
// canonical backend's stored target unchanged.
func (view *View) Readlink(ctx context.Context, name string) (string, error) {
	view.mu.Lock()
	defer view.mu.Unlock()
	if err := view.checkOpen(); err != nil {
		return "", err
	}
	resolved, err := view.resolveVerifiedLocked(ctx, name)
	if err != nil {
		return "", err
	}
	if resolved.root || !resolved.info.IsSymlink() {
		return "", fs.ErrInvalid
	}
	return readlink(ctx, view.backend, resolved.canonical)
}

func (view *View) openDirectoryLocked(ctx context.Context, resolved resolvedPath, options diskfs.OpenOptions) (diskfs.Handle, error) {
	if options.Flags&diskfs.OpenDirectory == 0 || options.Flags&(diskfs.OpenWrite|diskfs.OpenCreate|diskfs.OpenExclusive|diskfs.OpenTruncate|diskfs.OpenAppend|diskfs.OpenAlwaysAppend) != 0 {
		return nil, fs.ErrInvalid
	}
	directoryID := resolved.id
	if resolved.root {
		directoryID = rootDirectoryID
	}
	directory, err := view.scanDirectory(ctx, resolved.canonical, directoryID)
	if err != nil {
		return nil, err
	}
	var data []byte
	for _, mapping := range directory.mappings {
		data = append(data, mapping.Short...)
		data = append(data, '\r')
	}
	info := resolved.info
	if resolved.root {
		info.Name = "/"
	} else {
		info.Name = resolved.short
	}
	return &directoryHandle{data: data, info: info}, nil
}

// Open opens the canonical object selected by a DOS path. A missing leaf may
// be created only when it is itself a valid 8.3 spelling.
func (view *View) Open(ctx context.Context, name string, options diskfs.OpenOptions) (diskfs.Handle, error) {
	view.mu.Lock()
	defer view.mu.Unlock()
	if err := view.checkOpen(); err != nil {
		return nil, err
	}
	resolved, err := view.resolveLocked(ctx, name)
	if err == nil {
		if resolved.rootFile != nil {
			return resolved.rootFile.open(resolved.short, options.Flags)
		}
		if resolved.root || resolved.info.IsDir() || options.Flags&diskfs.OpenDirectory != 0 {
			info, statErr := view.backend.Stat(ctx, resolved.canonical)
			if statErr == nil && info.IsDir() {
				resolved.info = info
				return view.openDirectoryLocked(ctx, resolved, options)
			}
		}
		if resolved.info.IsDir() || resolved.root {
			return view.openDirectoryLocked(ctx, resolved, options)
		}
		handle, openErr := view.backend.Open(ctx, resolved.canonical, options)
		if openErr != nil {
			return nil, openErr
		}
		return &viewHandle{Handle: handle, name: resolved.short}, nil
	}
	if !errors.Is(err, fs.ErrNotExist) || options.Flags&diskfs.OpenCreate == 0 {
		return nil, err
	}
	parent, directoryID, alias, visible, err := view.parentLocked(ctx, name)
	if err != nil {
		return nil, err
	}
	directory, err := view.scanDirectory(ctx, parent.canonical, directoryID)
	if err != nil {
		return nil, err
	}
	if existing, found := directory.byAlias[alias]; found {
		if existing.rootFile != nil {
			return existing.rootFile.open(existing.mapping.Short, options.Flags)
		}
		handle, openErr := view.backend.Open(ctx, existing.canonical, options)
		if openErr != nil {
			return nil, openErr
		}
		return &viewHandle{Handle: handle, name: existing.mapping.Short}, nil
	}
	canonical := canonicalChild(parent.canonical, visible)
	handle, err := view.backend.Open(ctx, canonical, options)
	if err != nil {
		return nil, err
	}
	rescanned, scanErr := view.scanDirectory(ctx, parent.canonical, directoryID)
	if scanErr != nil {
		_ = handle.Close()
		return nil, scanErr
	}
	created, found := rescanned.byAlias[alias]
	if !found || created.canonical != canonical {
		_ = handle.Close()
		return nil, diskfs.ErrCorrupt
	}
	return &viewHandle{Handle: handle, name: visible}, nil
}

// ReadDir returns each canonical child exactly once under its DOS alias.
func (view *View) ReadDir(ctx context.Context, name string) ([]diskfs.DirEntry, error) {
	directory, err := view.readDirectory(ctx, name)
	if err != nil {
		return nil, err
	}
	result := make([]diskfs.DirEntry, 0, len(directory.mappings))
	for _, mapping := range directory.mappings {
		entry := directory.byAlias[mapping.Alias]
		result = append(result, diskfs.DirEntry{Name: mapping.Short, Info: entry.info})
	}
	return result, nil
}

// LookupComponent returns the DOS alias and backing spelling from a single
// scan. Parse aliases using the active OEM rules. Host names must match
// exactly, since different spellings can coexist on the same volume.
func (view *View) LookupComponent(ctx context.Context, parent, part string, directory bool) (short, canonical string, err error) {
	listing, err := view.readDirectory(ctx, parent)
	if err != nil {
		return "", "", err
	}
	if alias, ok := view.generator.Exact(part); ok {
		if entry, found := listing.byAlias[alias]; found && entry.info.IsDir() == directory {
			return entry.mapping.Short, entry.mapping.Name, nil
		}
	}
	for _, m := range listing.mappings {
		if m.Name == part && listing.byAlias[m.Alias].info.IsDir() == directory {
			return m.Short, m.Name, nil
		}
	}
	return "", "", fs.ErrNotExist
}

func (view *View) readDirectory(ctx context.Context, name string) (scannedDirectory, error) {
	view.mu.Lock()
	defer view.mu.Unlock()
	if err := view.checkOpen(); err != nil {
		return scannedDirectory{}, err
	}
	resolved, err := view.resolveLocked(ctx, name)
	if err != nil {
		return scannedDirectory{}, err
	}
	if resolved.rootFile != nil {
		return scannedDirectory{}, fs.ErrInvalid
	}
	directoryID := resolved.id
	if resolved.root {
		directoryID = rootDirectoryID
	}
	return view.scanDirectory(ctx, resolved.canonical, directoryID)
}

// Mkdir creates a directory under a DOS name.
func (view *View) Mkdir(ctx context.Context, name string, mode fs.FileMode) error {
	view.mu.Lock()
	defer view.mu.Unlock()
	if err := view.checkOpen(); err != nil {
		return err
	}
	parent, directoryID, alias, visible, err := view.parentLocked(ctx, name)
	if err != nil {
		return err
	}
	directory, err := view.scanDirectory(ctx, parent.canonical, directoryID)
	if err != nil {
		return err
	}
	if _, found := directory.byAlias[alias]; found {
		return fs.ErrExist
	}
	if err := view.backend.Mkdir(ctx, canonicalChild(parent.canonical, visible), mode); err != nil {
		return err
	}
	_, err = view.scanDirectory(ctx, parent.canonical, directoryID)
	return err
}

// Remove verifies the selected identity before deleting the canonical object.
func (view *View) Remove(ctx context.Context, name string, directory bool) error {
	return view.remove(ctx, name, directory, nil)
}

func (view *View) RemoveOpen(ctx context.Context, name string, handle diskfs.Handle) error {
	retained, ok := handle.(*viewHandle)
	if !ok || retained == nil {
		return diskfs.ErrInvalidArgument
	}
	return view.remove(ctx, name, false, retained)
}

func (view *View) remove(ctx context.Context, name string, directory bool, retained *viewHandle) error {
	view.mu.Lock()
	defer view.mu.Unlock()
	if err := view.checkOpen(); err != nil {
		return err
	}
	resolved, err := view.resolveVerifiedLocked(ctx, name)
	if err != nil {
		return err
	}
	if resolved.root {
		return fs.ErrInvalid
	}
	if resolved.rootFile != nil {
		return diskfs.ErrReadOnly
	}
	var next *shortnames.Mapper
	if !resolved.native {
		next, err = view.mapper.Clone()
		if err != nil {
			return err
		}
		next.Forget(resolved.parentID, resolved.id)
	}
	if retained != nil {
		backend, ok := view.backend.(diskfs.OpenFileNamespace)
		if !ok {
			return diskfs.ErrNotSupported
		}
		err = backend.RemoveOpen(ctx, resolved.canonical, retained.Handle)
	} else {
		err = view.backend.Remove(ctx, resolved.canonical, directory)
	}
	if err != nil {
		return err
	}
	if next != nil {
		view.mapper = next
	}
	return nil
}

// Replace publishes a regular file over an existing entry. Unlike DOS
// REN, this must retain the target's backing spelling, including long names.
// A backend without replacement support can reject the operation safely.
func (view *View) Replace(ctx context.Context, source, target string) error {
	view.mu.Lock()
	defer view.mu.Unlock()
	if err := view.checkOpen(); err != nil {
		return err
	}
	from, err := view.resolveVerifiedLocked(ctx, source)
	if err != nil {
		return err
	}
	to, err := view.resolveVerifiedLocked(ctx, target)
	if err != nil {
		return err
	}
	if from.rootFile != nil || to.rootFile != nil {
		return diskfs.ErrReadOnly
	}
	if from.info.Type&diskfs.TypeRegular == 0 || to.info.Type&diskfs.TypeRegular == 0 || from.canonical == to.canonical {
		return diskfs.ErrInvalidArgument
	}
	if err := view.backend.Rename(ctx, from.canonical, to.canonical); err != nil {
		return err
	}
	if !from.native {
		view.mapper.Forget(from.parentID, from.id)
	}
	return nil
}

// Rename requires a valid, free DOS destination leaf and publishes mapper
// state only after the backing rename succeeds.
func (view *View) Rename(ctx context.Context, oldName, newName string) error {
	return view.rename(ctx, oldName, newName, nil)
}

func (view *View) RenameOpen(ctx context.Context, oldName, newName string, handle diskfs.Handle) error {
	retained, ok := handle.(*viewHandle)
	if !ok || retained == nil {
		return diskfs.ErrInvalidArgument
	}
	return view.rename(ctx, oldName, newName, retained)
}

func (view *View) rename(ctx context.Context, oldName, newName string, retained *viewHandle) error {
	view.mu.Lock()
	defer view.mu.Unlock()
	if err := view.checkOpen(); err != nil {
		return err
	}
	source, err := view.resolveVerifiedLocked(ctx, oldName)
	if err != nil {
		return err
	}
	if source.root {
		return fs.ErrInvalid
	}
	if source.rootFile != nil {
		return diskfs.ErrReadOnly
	}
	parent, directoryID, alias, visible, err := view.parentLocked(ctx, newName)
	if err != nil {
		return err
	}
	destination, err := view.scanDirectory(ctx, parent.canonical, directoryID)
	if err != nil {
		return err
	}
	if existing, found := destination.byAlias[alias]; found {
		if retained == nil && existing.mapping.ID == source.id && source.parentID == directoryID && existing.mapping.Alias == source.alias {
			return nil
		}
		return fs.ErrExist
	}
	canonical := canonicalChild(parent.canonical, visible)
	var next *shortnames.Mapper
	if !source.native {
		next, err = view.mapper.Clone()
		if err != nil {
			return err
		}
		if destination.native {
			next.Forget(source.parentID, source.id)
		} else {
			if _, err := next.Move(source.parentID, directoryID, source.id, visible); err != nil {
				return err
			}
			if _, err := next.Remember(directoryID, source.id, visible); err != nil {
				return err
			}
		}
	}
	if retained != nil {
		backend, ok := view.backend.(diskfs.OpenFileNamespace)
		if !ok {
			return diskfs.ErrNotSupported
		}
		err = backend.RenameOpen(ctx, source.canonical, canonical, retained.Handle)
	} else {
		err = view.backend.Rename(ctx, source.canonical, canonical)
	}
	if err != nil {
		return err
	}
	if next != nil {
		view.mapper = next
	}
	if retained != nil {
		return nil
	}
	updated, err := view.scanDirectory(ctx, parent.canonical, directoryID)
	if err != nil {
		return err
	}
	moved, found := updated.byAlias[alias]
	if !found || moved.canonical != canonical {
		return diskfs.ErrCorrupt
	}
	return nil
}

// SetAttr changes the canonical object selected by the DOS path.
func (view *View) SetAttr(ctx context.Context, name string, update diskfs.AttrUpdate) error {
	view.mu.Lock()
	defer view.mu.Unlock()
	if err := view.checkOpen(); err != nil {
		return err
	}
	resolved, err := view.resolveVerifiedLocked(ctx, name)
	if err != nil {
		return err
	}
	if resolved.rootFile != nil {
		return diskfs.ErrReadOnly
	}
	return view.backend.SetAttr(ctx, resolved.canonical, update)
}

// Close releases view-local state without closing the shared backend.
func (view *View) Close(context.Context) error {
	if view.closed.Swap(true) {
		return fs.ErrClosed
	}
	return nil
}

// MapperSnapshot returns the current view-local mapping state.
func (view *View) MapperSnapshot() shortnames.Snapshot {
	view.mu.Lock()
	defer view.mu.Unlock()
	return view.mapper.Snapshot()
}

type viewHandle struct {
	diskfs.Handle
	name string
}

func (handle *viewHandle) Stat(ctx context.Context) (diskfs.Info, error) {
	info, err := handle.Handle.Stat(ctx)
	if err == nil {
		info.Name = handle.name
	}
	return info, err
}

// Identity forwards opened-object evidence without resolving the old name.
func (handle *viewHandle) Identity(ctx context.Context) (diskfs.ObjectIdentity, error) {
	provider, ok := handle.Handle.(diskfs.HandleIdentityProvider)
	if !ok {
		return nil, diskfs.ErrNotSupported
	}
	return provider.Identity(ctx)
}

// SetAttr keeps descriptor metadata tied to the object retained by the handle.
func (handle *viewHandle) SetAttr(ctx context.Context, update diskfs.AttrUpdate) error {
	setter, ok := handle.Handle.(diskfs.HandleAttrSetter)
	if !ok {
		return diskfs.ErrNotSupported
	}
	return setter.SetAttr(ctx, update)
}

type directoryHandle struct {
	mu     sync.Mutex
	data   []byte
	info   diskfs.Info
	closed bool
}

func (handle *directoryHandle) ReadAt(buffer []byte, offset int64) (int, error) {
	handle.mu.Lock()
	defer handle.mu.Unlock()
	if handle.closed {
		return 0, fs.ErrClosed
	}
	if offset < 0 {
		return 0, fs.ErrInvalid
	}
	if offset >= int64(len(handle.data)) {
		return 0, io.EOF
	}
	count := copy(buffer, handle.data[offset:])
	if count != len(buffer) {
		return count, io.EOF
	}
	return count, nil
}

func (handle *directoryHandle) WriteAt([]byte, int64) (int, error) {
	handle.mu.Lock()
	defer handle.mu.Unlock()
	if handle.closed {
		return 0, fs.ErrClosed
	}
	return 0, diskfs.ErrReadOnly
}

func (handle *directoryHandle) Stat(context.Context) (diskfs.Info, error) {
	handle.mu.Lock()
	defer handle.mu.Unlock()
	if handle.closed {
		return diskfs.Info{}, fs.ErrClosed
	}
	return handle.info, nil
}

func (handle *directoryHandle) Truncate(context.Context, uint64) error {
	handle.mu.Lock()
	defer handle.mu.Unlock()
	if handle.closed {
		return fs.ErrClosed
	}
	return diskfs.ErrReadOnly
}

func (handle *directoryHandle) Sync(context.Context) error {
	handle.mu.Lock()
	defer handle.mu.Unlock()
	if handle.closed {
		return fs.ErrClosed
	}
	return nil
}

func (handle *directoryHandle) Close() error {
	handle.mu.Lock()
	defer handle.mu.Unlock()
	if handle.closed {
		return fs.ErrClosed
	}
	handle.closed = true
	return nil
}

var _ diskfs.ReadlinkProvider = (*View)(nil)
