// SPDX-License-Identifier: GPL-3.0-or-later

package hostfs

import (
	"context"
	"os"

	"go.one-one.info/emulation/diskfs"
)

// Native evidence stays private: callers cannot fabricate an identity from
// pathname metadata or extract a descriptor from a confined Directory.
type hostObjectIdentity struct{ info os.FileInfo }

func (hostObjectIdentity) Domain() diskfs.ObjectDomain { return diskfs.HostFileObject }

func (identity hostObjectIdentity) SameObject(other diskfs.ObjectIdentity) (bool, error) {
	peer, ok := other.(hostObjectIdentity)
	if !ok {
		return false, diskfs.ErrNotSupported
	}
	return os.SameFile(identity.info, peer.info), nil
}

func (handle *hostHandle) Identity(ctx context.Context) (diskfs.ObjectIdentity, error) {
	if ctx == nil {
		return nil, diskfs.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, err := handle.file.Stat()
	if cancelErr := ctx.Err(); cancelErr != nil {
		return nil, cancelErr
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, diskfs.ErrNotSupported
	}
	return hostObjectIdentity{info: info}, nil
}

var _ diskfs.HandleIdentityProvider = (*hostHandle)(nil)
