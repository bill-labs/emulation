// SPDX-License-Identifier: GPL-3.0-or-later
package dosfs

import (
	"context"
	"errors"

	"go.one-one.info/emulation/diskfs"
)

// ErrFileOpen is ABI-neutral. DOS2 translates it to .FOPEN; an FCB adapter
// retains its own failure convention. It never means ordinary sharing is banned.
var ErrFileOpen = errors.New("dosfs: file has an independent open")

// OpenSet lends a live view of an owner's actual capabilities to the common
// namespace. It stores no second table of guest handles, tokens or refcounts.
// Tokens are scoped to this set, so equal tokens in two contexts are distinct.
// Like Files, all calls and enumeration are serialized on the owning IO lane.
type OpenSet struct {
	files *Files
	each  func(func(uint64, diskfs.Handle) bool)
}

func (f *Files) RegisterOpens(each func(func(uint64, diskfs.Handle) bool)) (*OpenSet, error) {
	if each == nil {
		return nil, diskfs.ErrInvalidArgument
	}
	set := &OpenSet{files: f, each: each}
	f.opens[set] = struct{}{}
	return set, nil
}

// Release forgets only this provider. Its owner must close its capabilities;
// another context's lifecycle must not close them or unregister their provider.
func (s *OpenSet) Release() {
	if s != nil && s.files != nil {
		delete(s.files.opens, s)
		s.files, s.each = nil, nil
	}
}

func openedIdentity(ctx context.Context, handle diskfs.Handle) (diskfs.ObjectIdentity, error) {
	provider, ok := handle.(diskfs.HandleIdentityProvider)
	if !ok {
		return nil, diskfs.ErrNotSupported
	}
	identity, err := provider.Identity(ctx)
	if err != nil {
		return nil, err
	}
	if identity == nil {
		err = diskfs.ErrNotSupported
	}
	return identity, err
}

// SameObject compares actual retained objects, not paths or Stat's inode fields.
// Both handles must remain open and their owners must serialize this operation.
func SameObject(ctx context.Context, left, right diskfs.Handle) (bool, error) {
	if ctx == nil || left == nil || right == nil {
		return false, diskfs.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	a, err := openedIdentity(ctx, left)
	if err != nil {
		return false, err
	}
	b, err := openedIdentity(ctx, right)
	if err != nil {
		return false, err
	}
	return diskfs.CompareObjects(a, b)
}

// CheckOpen checks opened-object evidence against every borrowed context.
// except/token excludes one open object and hence all its DUP references.
// No identities are inferred from paths or Device/Inode fields of Stat.
func (f *Files) CheckOpen(ctx context.Context, target diskfs.Handle, except *OpenSet, token uint64) error {
	if ctx == nil || target == nil || except == nil && token != 0 {
		return diskfs.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if except != nil {
		if _, ok := f.opens[except]; !ok {
			return diskfs.ErrInvalidArgument
		}
	}
	var identity diskfs.ObjectIdentity
	var identityErr error
	var uncertain error
	conflict := false
	for set := range f.opens {
		set.each(func(id uint64, handle diskfs.Handle) bool {
			if set == except && id == token {
				return true
			}
			if identity == nil {
				identity, identityErr = openedIdentity(ctx, target)
				if identityErr != nil {
					return false
				}
			}
			peer, err := openedIdentity(ctx, handle)
			if errors.Is(err, diskfs.ErrMediaChanged) {
				return true
			}
			if err == nil {
				var same bool
				same, err = diskfs.CompareObjects(identity, peer)
				if err == nil && same {
					conflict = true
					return false
				}
			}
			uncertain = errors.Join(uncertain, err)
			return true
		})
		if identityErr != nil {
			return identityErr
		}
		if conflict {
			return ErrFileOpen
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return uncertain
}

// CheckPathOpen probes a regular file for path-based FCB mutation. It does
// no extra IO if no DOS2 capabilities are registered. FCB pseudo-opens are
// not registered: a lazy FCB OPEN/CLOSE is not an independent DOS2 handle.
// The probe closes before a path operation; this is not an atomic namespace
// transaction against external host actors (the VFS has no such capability).
func (f *Files) CheckPathOpen(ctx context.Context, drive int, name string) error {
	if ctx == nil {
		return diskfs.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	any := false
	for set := range f.opens {
		set.each(func(uint64, diskfs.Handle) bool { any = true; return false })
		if any {
			break
		}
	}
	if !any {
		return nil
	}
	handle, err := f.Open(ctx, drive, name, diskfs.OpenOptions{Flags: diskfs.OpenRead})
	if err != nil {
		return err
	}
	return errors.Join(f.CheckOpen(ctx, handle, nil, 0), handle.Close())
}

// RemoveRetained consumes the original handle. A move requires the copied
// version; a spool file may have grown, but must still be the same object.
func (f *Files) RemoveRetained(ctx context.Context, drive int, name string, original diskfs.Handle, expected *diskfs.Info) (err error) {
	defer func() {
		if original != nil {
			err = errors.Join(err, original.Close())
		}
	}()
	if expected != nil {
		if err := f.CheckOpen(ctx, original, nil, 0); err != nil {
			return err
		}
		if err := f.CheckFileVersion(ctx, drive, name, *expected); err != nil {
			return err
		}
	}
	if err := f.RemoveOpen(ctx, drive, name, original); !errors.Is(err, diskfs.ErrNotSupported) {
		return err
	}
	// Host directories may require closed handles before unlinking.
	current, err := f.Open(ctx, drive, name, diskfs.OpenOptions{Flags: diskfs.OpenRead})
	if err != nil {
		return err
	}
	same, err := SameObject(ctx, original, current)
	if err = errors.Join(err, current.Close()); err != nil {
		return err
	}
	if !same {
		return ErrSourceChanged
	}
	err = original.Close()
	original = nil
	if err != nil {
		return err
	}
	if expected != nil {
		if err := f.CheckFileVersion(ctx, drive, name, *expected); err != nil {
			return err
		}
	}
	return f.Remove(ctx, drive, name, false)
}
