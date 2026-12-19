// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build darwin

package vaultapi

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"sort"
	"time"
	"unsafe"

	"github.com/bborbe/errors"
	"golang.org/x/sys/unix"
)

const (
	// attrRecordHeaderLen is the leading uint32 record length getattrlistbulk
	// writes at the start of every entry group.
	attrRecordHeaderLen = 4
	// attrReturnedSetLen is sizeof(attribute_set_t): five attrgroup_t fields.
	attrReturnedSetLen = 20
	// attrRefLen is sizeof(attrreference_t): int32 offset + uint32 length.
	attrRefLen = 8
	// attrObjTypeLen is sizeof(fsobj_type_t).
	attrObjTypeLen = 4
	// attrTimespecLen is sizeof(struct timespec): two int64 fields.
	attrTimespecLen = 16
	// attrOffLen is sizeof(off_t).
	attrOffLen = 8

	// vnodeTypeDir is the enum vtype value the kernel reports for a directory.
	vnodeTypeDir = 2

	// attrDirDataLength is ATTR_DIR_DATALENGTH from <sys/attr.h> (0x20); x/sys
	// exposes the ATTR_FILE_* group but not the ATTR_DIR_* group.
	attrDirDataLength = 0x20

	// bulkScanBufferSize holds well over a thousand of the small records this
	// scan requests, so a large page directory takes only a handful of syscalls.
	bulkScanBufferSize = 64 * 1024
)

// bulkScanFingerprintDir reads every direct child of dir with
// getattrlistbulk.
//
// It asks for ATTR_CMN_RETURNED_ATTRS | ATTR_CMN_NAME | ATTR_CMN_OBJTYPE |
// ATTR_CMN_MODTIME in commonattr, ATTR_DIR_DATALENGTH in dirattr and
// ATTR_FILE_DATALENGTH in fileattr. macOS has no ATTR_CMN_FILESIZE; the size
// attribute is ATTR_FILE_DATALENGTH (files) / ATTR_DIR_DATALENGTH
// (directories). Each record is parsed against the returned-attributes bitmap
// because the kernel omits attributes that do not apply to an entry's type.
func bulkScanFingerprintDir(dir string) ([]fingerprintEntry, error) {
	ctx := context.Background()
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(fd) }()

	attrList := unix.Attrlist{
		Bitmapcount: unix.ATTR_BIT_MAP_COUNT,
		Commonattr: unix.ATTR_CMN_RETURNED_ATTRS |
			unix.ATTR_CMN_NAME |
			unix.ATTR_CMN_OBJTYPE |
			unix.ATTR_CMN_MODTIME,
		Dirattr:  attrDirDataLength,
		Fileattr: unix.ATTR_FILE_DATALENGTH,
	}
	buf := make([]byte, bulkScanBufferSize)
	var entries []fingerprintEntry
	for {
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
	sort.Slice(filled, func(i, j int) bool { return filled[i].Name < filled[j].Name })
	return filled, nil
}

// fillUnknownFingerprintSizes completes entries for which the bulk scan
// returned no size (symlinks and other non-regular, non-directory objects) with
// a single lstat, so the result matches a per-entry stat exactly.
func fillUnknownFingerprintSizes(
	ctx context.Context,
	dir string,
	entries []fingerprintEntry,
) ([]fingerprintEntry, error) {
	result := make([]fingerprintEntry, 0, len(entries))
	for _, entry := range entries {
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

// parseBulkFingerprintBuffer decodes count entries from one getattrlistbulk
// buffer.
func parseBulkFingerprintBuffer(
	ctx context.Context,
	buf []byte,
	count int,
) ([]fingerprintEntry, error) {
	entries := make([]fingerprintEntry, 0, count)
	offset := 0
	for i := 0; i < count; i++ {
		if offset+attrRecordHeaderLen > len(buf) {
			return nil, errors.Errorf(ctx, "record %d truncated header", i)
		}
		recordLen := int(binary.LittleEndian.Uint32(buf[offset:]))
		if recordLen < attrRecordHeaderLen+attrReturnedSetLen ||
			offset+recordLen > len(buf) {
			return nil, errors.Errorf(
				ctx, "record %d invalid length %d", i, recordLen,
			)
		}
		entry, err := parseBulkFingerprintRecord(ctx, buf[offset:offset+recordLen])
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
		offset += recordLen
	}
	return entries, nil
}

// parseBulkFingerprintRecord decodes one record: length, returned attribute
// set, then the present attributes in kernel order (common, dir, file).
func parseBulkFingerprintRecord(ctx context.Context, record []byte) (fingerprintEntry, error) {
	var entry fingerprintEntry
	if len(record) < attrRecordHeaderLen+attrReturnedSetLen {
		return entry, errors.Errorf(ctx, "record shorter than returned attribute set")
	}
	returned := record[attrRecordHeaderLen : attrRecordHeaderLen+attrReturnedSetLen]
	commonattr := binary.LittleEndian.Uint32(returned[0:4])
	dirattr := binary.LittleEndian.Uint32(returned[8:12])
	fileattr := binary.LittleEndian.Uint32(returned[12:16])
	required := uint32(unix.ATTR_CMN_NAME | unix.ATTR_CMN_OBJTYPE | unix.ATTR_CMN_MODTIME)
	if commonattr&required != required {
		return entry, errors.Errorf(
			ctx, "record missing required common attributes: %#x", commonattr,
		)
	}
	pos := attrRecordHeaderLen + attrReturnedSetLen

	name, next, err := parseBulkFingerprintName(ctx, record, pos)
	if err != nil {
		return entry, err
	}
	entry.Name = name
	pos = next

	if pos+attrObjTypeLen > len(record) {
		return entry, errors.Errorf(ctx, "record truncated objtype")
	}
	entry.IsDir = binary.LittleEndian.Uint32(record[pos:]) == vnodeTypeDir
	pos += attrObjTypeLen

	modTime, next, err := parseBulkFingerprintModTime(ctx, record, pos)
	if err != nil {
		return entry, err
	}
	entry.ModTime = modTime
	pos = next

	if dirattr&attrDirDataLength != 0 {
		size, next, err := parseBulkFingerprintInt64(ctx, record, pos, "dir size")
		if err != nil {
			return entry, err
		}
		entry.Size = size
		entry.sizeKnown = true
		pos = next
	}
	if fileattr&unix.ATTR_FILE_DATALENGTH != 0 {
		size, _, err := parseBulkFingerprintInt64(ctx, record, pos, "file size")
		if err != nil {
			return entry, err
		}
		entry.Size = size
		entry.sizeKnown = true
	}
	return entry, nil
}

// parseBulkFingerprintName decodes the ATTR_CMN_NAME attrreference and its
// string.
func parseBulkFingerprintName(ctx context.Context, record []byte, pos int) (string, int, error) {
	if pos+attrRefLen > len(record) {
		return "", pos, errors.Errorf(ctx, "record truncated name reference")
	}
	rawOffset := binary.LittleEndian.Uint32(record[pos:])
	refOffset := int(int32(rawOffset)) // #nosec G115 -- attrref offset is int32 on the wire
	refLen := int(binary.LittleEndian.Uint32(record[pos+4:]))
	nameStart := pos + refOffset
	if refOffset < 0 || refLen <= 0 || nameStart < 0 || nameStart+refLen > len(record) {
		return "", pos, errors.Errorf(
			ctx, "invalid name reference offset=%d length=%d", refOffset, refLen,
		)
	}
	name := record[nameStart : nameStart+refLen]
	if index := bytes.IndexByte(name, 0); index >= 0 {
		name = name[:index]
	}
	return string(name), pos + attrRefLen, nil
}

// parseBulkFingerprintModTime decodes the ATTR_CMN_MODTIME timespec.
func parseBulkFingerprintModTime(
	ctx context.Context,
	record []byte,
	pos int,
) (time.Time, int, error) {
	if pos+attrTimespecLen > len(record) {
		return time.Time{}, pos, errors.Errorf(ctx, "record truncated modtime")
	}
	rawSec := binary.LittleEndian.Uint64(record[pos:])
	rawNsec := binary.LittleEndian.Uint64(record[pos+8:])
	sec := int64(rawSec)   // #nosec G115 -- timespec seconds are int64 on the wire
	nsec := int64(rawNsec) // #nosec G115 -- timespec nanoseconds are int64 on the wire
	return time.Unix(sec, nsec), pos + attrTimespecLen, nil
}

// parseBulkFingerprintInt64 decodes one off_t attribute value.
func parseBulkFingerprintInt64(
	ctx context.Context,
	record []byte,
	pos int,
	label string,
) (int64, int, error) {
	if pos+attrOffLen > len(record) {
		return 0, pos, errors.Errorf(ctx, "record truncated %s", label)
	}
	raw := binary.LittleEndian.Uint64(record[pos:])
	value := int64(raw) // #nosec G115 -- off_t is a signed 64-bit field on the wire
	return value, pos + attrOffLen, nil
}
