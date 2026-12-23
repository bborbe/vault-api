// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build darwin

package vaultapi

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"unsafe"

	"github.com/bborbe/errors"
	"golang.org/x/sys/unix"
)

// bulkScanBufferSize holds well over a thousand of the small records this scan
// requests, so a large page directory takes only a handful of syscalls.
const bulkScanBufferSize = 64 * 1024

// bulkScanFingerprintDir reads every direct child of dir with getattrlistbulk.
//
// It asks for ATTR_CMN_RETURNED_ATTRS | ATTR_CMN_NAME | ATTR_CMN_OBJTYPE |
// ATTR_CMN_MODTIME in commonattr, ATTR_DIR_DATALENGTH in dirattr and
// ATTR_FILE_DATALENGTH in fileattr. macOS has no ATTR_CMN_FILESIZE; the size
// attribute is ATTR_FILE_DATALENGTH (files) / ATTR_DIR_DATALENGTH
// (directories). Each record is parsed against the returned-attributes bitmap
// because the kernel omits attributes that do not apply to an entry's type.
func bulkScanFingerprintDir(ctx context.Context, dir string) ([]fingerprintEntry, error) {
	entries, err := bulkScanFingerprintDirUnsorted(ctx, dir)
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	return entries, nil
}

// bulkScanFingerprintDirUnsorted is bulkScanFingerprintDir without the sort:
// callers that build a page state map need no stable order (only the
// fingerprint digest does), so they skip the sort over every entry.
func bulkScanFingerprintDirUnsorted(ctx context.Context, dir string) ([]fingerprintEntry, error) {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "open %s failed", dir)
	}
	defer func() { _ = unix.Close(fd) }()

	attrList := unix.Attrlist{
		Bitmapcount: unix.ATTR_BIT_MAP_COUNT,
		Commonattr: unix.ATTR_CMN_RETURNED_ATTRS |
			unix.ATTR_CMN_NAME |
			unix.ATTR_CMN_OBJTYPE |
			unix.ATTR_CMN_MODTIME,
		Dirattr:  attrDirDataLength,
		Fileattr: attrFileDataLength,
	}
	buf := make([]byte, bulkScanBufferSize)
	var entries []fingerprintEntry
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		count, _, errno := unix.Syscall6(
			unix.SYS_GETATTRLISTBULK,
			uintptr(fd),
			uintptr(unsafe.Pointer(&attrList)),
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(len(buf)),
			0,
			0,
		)
		if errno == unix.EINTR {
			continue
		}
		if errno != 0 {
			return nil, errors.Wrapf(ctx, errno, "getattrlistbulk failed for %s", dir)
		}
		if count == 0 {
			break
		}
		batch, err := parseBulkFingerprintBuffer(ctx, buf, int(count))
		if err != nil {
			return nil, errors.Wrap(ctx, err, "parse getattrlistbulk buffer failed")
		}
		entries = append(entries, batch...)
	}

	filled, err := fillUnknownFingerprintSizes(ctx, dir, entries)
	if err != nil {
		return nil, err
	}
	return filled, nil
}

// fillUnknownFingerprintSizes completes entries for which the bulk scan
// returned no size (symlinks and other non-regular, non-directory objects)
// with a single lstat, so the result matches a per-entry stat exactly. It
// returns entries unchanged — no copy — when every entry already carries a
// size, which is the common case for regular files and directories.
func fillUnknownFingerprintSizes(
	ctx context.Context,
	dir string,
	entries []fingerprintEntry,
) ([]fingerprintEntry, error) {
	anyUnknown := false
	for _, entry := range entries {
		if !entry.sizeKnown {
			anyUnknown = true
			break
		}
	}
	if !anyUnknown {
		return entries, nil
	}
	result := entries[:0]
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if entry.sizeKnown {
			result = append(result, entry)
			continue
		}
		info, err := os.Lstat(filepath.Join(dir, entry.Name))
		if err != nil {
			if os.IsNotExist(err) {
				// Vanished between the bulk read and the lstat; skip it like the
				// fallback path skips a vanished entry.
				continue
			}
			return nil, errors.Wrapf(ctx, err, "lstat %s failed", entry.Name)
		}
		entry.Size = info.Size()
		entry.ModTime = info.ModTime()
		entry.IsDir = info.IsDir()
		entry.sizeKnown = true
		result = append(result, entry)
	}
	return result, nil
}
