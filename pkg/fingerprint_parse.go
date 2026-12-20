// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"bytes"
	"context"
	"encoding/binary"
	"time"

	"github.com/bborbe/errors"
)

const (
	// attrRecordHeaderLen is the leading uint32 record length getattrlistbulk
	// writes at the start of every entry group.
	attrRecordHeaderLen = 4
	// attrReturnedSetLen is sizeof(attribute_set_t). macOS <sys/attr.h> lines
	// 93–99 define:
	//
	//	typedef struct attribute_set {
	//	    attrgroup_t commonattr; // offset 0
	//	    attrgroup_t volattr;    // offset 4
	//	    attrgroup_t dirattr;    // offset 8
	//	    attrgroup_t fileattr;   // offset 12
	//	    attrgroup_t forkattr;   // offset 16
	//	} attribute_set_t;
	//
	// attrgroup_t is u_int32_t, so the struct is 5 × 4 = 20 bytes; dirattr is
	// read at [8:12] and fileattr at [12:16] in parseBulkFingerprintRecord.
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

	// ATTR_CMN_NAME, ATTR_CMN_OBJTYPE, ATTR_CMN_MODTIME and ATTR_FILE_DATALENGTH
	// from <sys/attr.h>. They are defined here rather than read from x/sys/unix
	// so this untagged parser file compiles on every platform and can be unit
	// tested on linux CI.
	attrCMNName        = 0x00000001
	attrCMNObjType     = 0x00000008
	attrCMNModTime     = 0x00000400
	attrFileDataLength = 0x00000200

	// attrDirDataLength is ATTR_DIR_DATALENGTH from <sys/attr.h>. In the macOS
	// SDK header, ATTR_DIR_MOUNTSTATUS is 0x00000004 and ATTR_DIR_DATALENGTH is
	// 0x00000020; x/sys exposes the ATTR_FILE_* group but not the ATTR_DIR_*
	// group, so the constant is defined here.
	attrDirDataLength = 0x20
)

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
	required := uint32(attrCMNName | attrCMNObjType | attrCMNModTime)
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
	if fileattr&attrFileDataLength != 0 {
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
