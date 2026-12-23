// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	"encoding/binary"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// buildBulkRecord builds one synthetic getattrlistbulk record in the kernel's
// wire layout: 4-byte record length, 20-byte attribute_set_t, then the present
// attributes in kernel order (name attrreference, objtype, modtime, optional
// dir size, optional file size) and the NUL-terminated name last.
func buildBulkRecord(
	name string,
	objType uint32,
	modTime time.Time,
	size int64,
	dirBit, fileBit bool,
) []byte {
	common := uint32(attrCMNName | attrCMNObjType | attrCMNModTime)
	var dirattr, fileattr uint32
	if dirBit {
		dirattr = attrDirDataLength
	}
	if fileBit {
		fileattr = attrFileDataLength
	}
	extra := 0
	if dirBit {
		extra += attrOffLen
	}
	if fileBit {
		extra += attrOffLen
	}
	pos := attrRecordHeaderLen + attrReturnedSetLen
	nameStart := pos + attrRefLen + attrObjTypeLen + attrTimespecLen + extra
	recordLen := nameStart + len(name) + 1
	rec := make([]byte, recordLen)
	binary.LittleEndian.PutUint32(rec[0:], uint32(recordLen))
	ret := rec[attrRecordHeaderLen : attrRecordHeaderLen+attrReturnedSetLen]
	binary.LittleEndian.PutUint32(ret[0:4], common)
	binary.LittleEndian.PutUint32(ret[8:12], dirattr)
	binary.LittleEndian.PutUint32(ret[12:16], fileattr)
	// Name attrreference: offset is relative to the attrreference's own start.
	binary.LittleEndian.PutUint32(
		rec[pos:],
		uint32(int32(nameStart-pos)),
	) // #nosec G115 -- test fixture
	binary.LittleEndian.PutUint32(rec[pos+4:], uint32(len(name)+1))
	pos += attrRefLen
	binary.LittleEndian.PutUint32(rec[pos:], objType)
	pos += attrObjTypeLen
	binary.LittleEndian.PutUint64(rec[pos:], uint64(modTime.Unix()))
	binary.LittleEndian.PutUint64(rec[pos+8:], uint64(modTime.Nanosecond()))
	pos += attrTimespecLen
	if dirBit {
		binary.LittleEndian.PutUint64(rec[pos:], uint64(size))
		pos += attrOffLen
	}
	if fileBit {
		binary.LittleEndian.PutUint64(rec[pos:], uint64(size))
	}
	copy(rec[nameStart:], name)
	return rec
}

// rawBulkRecord assembles a record from the returned size bits and the exact
// bytes after the name reference, with the name placed at the end of the record
// and no NUL terminator. It builds the malformed shapes the specs reject.
func rawBulkRecord(name string, dirattr, fileattr uint32, afterRef []byte) []byte {
	pos := attrRecordHeaderLen + attrReturnedSetLen
	nameStart := pos + attrRefLen + len(afterRef)
	rec := make([]byte, nameStart+len(name))
	binary.LittleEndian.PutUint32(rec[0:], uint32(len(rec)))
	ret := rec[attrRecordHeaderLen : attrRecordHeaderLen+attrReturnedSetLen]
	binary.LittleEndian.PutUint32(ret[0:4], uint32(attrCMNName|attrCMNObjType|attrCMNModTime))
	binary.LittleEndian.PutUint32(ret[8:12], dirattr)
	binary.LittleEndian.PutUint32(ret[12:16], fileattr)
	binary.LittleEndian.PutUint32(rec[pos:], uint32(nameStart-pos))
	binary.LittleEndian.PutUint32(rec[pos+4:], uint32(len(name)))
	copy(rec[nameStart:], name)
	copy(rec[pos+attrRefLen:], afterRef)
	return rec
}

var _ = Describe("parseBulkFingerprintRecord", func() {
	ctx := context.Background()
	base := time.Unix(1_700_000_000, 123_456_789)

	It("decodes a regular file record with its size and modtime", func() {
		rec := buildBulkRecord("a.md", 1, base, 1234, false, true)
		entry, err := parseBulkFingerprintRecord(ctx, rec)
		Expect(err).NotTo(HaveOccurred())
		Expect(entry.Name).To(Equal("a.md"))
		Expect(entry.IsDir).To(BeFalse())
		Expect(entry.Size).To(Equal(int64(1234)))
		Expect(entry.sizeKnown).To(BeTrue())
		Expect(entry.ModTime.Equal(base)).To(BeTrue())
	})

	It("decodes a directory record and marks it as a directory", func() {
		rec := buildBulkRecord("sub.md", vnodeTypeDir, base, 4096, true, false)
		entry, err := parseBulkFingerprintRecord(ctx, rec)
		Expect(err).NotTo(HaveOccurred())
		Expect(entry.Name).To(Equal("sub.md"))
		Expect(entry.IsDir).To(BeTrue())
		Expect(entry.Size).To(Equal(int64(4096)))
		Expect(entry.sizeKnown).To(BeTrue())
	})

	It("leaves the size unknown for an entry with no size attribute (a symlink)", func() {
		rec := buildBulkRecord("link.md", 5, base, 0, false, false)
		entry, err := parseBulkFingerprintRecord(ctx, rec)
		Expect(err).NotTo(HaveOccurred())
		Expect(entry.Name).To(Equal("link.md"))
		Expect(entry.IsDir).To(BeFalse())
		Expect(entry.sizeKnown).To(BeFalse())
	})

	It("rejects a record shorter than the returned attribute set", func() {
		_, err := parseBulkFingerprintRecord(ctx, []byte{1, 2, 3})
		Expect(err).To(HaveOccurred())
	})

	It("rejects a record missing a required common attribute", func() {
		rec := buildBulkRecord("a.md", 1, base, 1, false, true)
		ret := rec[attrRecordHeaderLen : attrRecordHeaderLen+attrReturnedSetLen]
		binary.LittleEndian.PutUint32(ret[0:4], 0)
		_, err := parseBulkFingerprintRecord(ctx, rec)
		Expect(err).To(HaveOccurred())
	})

	It("rejects a name reference whose offset points outside the record", func() {
		rec := buildBulkRecord("a.md", 1, base, 1, false, true)
		pos := attrRecordHeaderLen + attrReturnedSetLen
		binary.LittleEndian.PutUint32(
			rec[pos:],
			uint32(int32(1_000_000)),
		) // #nosec G115 -- test fixture
		_, err := parseBulkFingerprintRecord(ctx, rec)
		Expect(err).To(HaveOccurred())
	})

	It("rejects a zero-length name reference", func() {
		rec := buildBulkRecord("a.md", 1, base, 1, false, true)
		pos := attrRecordHeaderLen + attrReturnedSetLen
		binary.LittleEndian.PutUint32(rec[pos+4:], 0)
		_, err := parseBulkFingerprintRecord(ctx, rec)
		Expect(err).To(HaveOccurred())
	})

	It("rejects a negative name-reference offset", func() {
		rec := buildBulkRecord("a.md", 1, base, 1, false, true)
		pos := attrRecordHeaderLen + attrReturnedSetLen
		binary.LittleEndian.PutUint32(rec[pos:], uint32(0xFFFFFFFF))
		_, err := parseBulkFingerprintRecord(ctx, rec)
		Expect(err).To(HaveOccurred())
	})

	It("keeps a name that carries no NUL terminator", func() {
		rec := rawBulkRecord("a.md", 0, 0, make([]byte, attrObjTypeLen+attrTimespecLen))
		entry, err := parseBulkFingerprintRecord(ctx, rec)
		Expect(err).NotTo(HaveOccurred())
		Expect(entry.Name).To(Equal("a.md"))
	})

	It("rejects a record truncated before the objtype", func() {
		_, err := parseBulkFingerprintRecord(ctx, rawBulkRecord("a", 0, 0, nil))
		Expect(err).To(HaveOccurred())
	})

	It("rejects a record truncated before the modtime", func() {
		_, err := parseBulkFingerprintRecord(
			ctx,
			rawBulkRecord("a", 0, 0, make([]byte, attrObjTypeLen)),
		)
		Expect(err).To(HaveOccurred())
	})

	It("rejects a record truncated before a declared file size", func() {
		rec := rawBulkRecord(
			"a",
			0,
			attrFileDataLength,
			make([]byte, attrObjTypeLen+attrTimespecLen),
		)
		_, err := parseBulkFingerprintRecord(ctx, rec)
		Expect(err).To(HaveOccurred())
	})

	It("rejects a record truncated before a declared directory size", func() {
		rec := rawBulkRecord(
			"a",
			attrDirDataLength,
			0,
			make([]byte, attrObjTypeLen+attrTimespecLen),
		)
		_, err := parseBulkFingerprintRecord(ctx, rec)
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("parseBulkFingerprintBuffer", func() {
	ctx := context.Background()
	base := time.Unix(1_700_000_000, 0)

	It("decodes several concatenated records", func() {
		first := buildBulkRecord("a.md", 1, base, 10, false, true)
		second := buildBulkRecord("b.md", 1, base.Add(time.Minute), 20, false, true)
		buf := append(append([]byte{}, first...), second...)
		entries, err := parseBulkFingerprintBuffer(ctx, buf, 2)
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(HaveLen(2))
		Expect(entries[0].Name).To(Equal("a.md"))
		Expect(entries[0].Size).To(Equal(int64(10)))
		Expect(entries[1].Name).To(Equal("b.md"))
		Expect(entries[1].Size).To(Equal(int64(20)))
	})

	It("rejects a record length that runs past the buffer", func() {
		rec := buildBulkRecord("a.md", 1, base, 10, false, true)
		binary.LittleEndian.PutUint32(rec[0:], uint32(len(rec)+100))
		_, err := parseBulkFingerprintBuffer(ctx, rec, 1)
		Expect(err).To(HaveOccurred())
	})

	It("rejects a record length below the header plus returned set", func() {
		rec := buildBulkRecord("a.md", 1, base, 10, false, true)
		binary.LittleEndian.PutUint32(rec[0:], uint32(attrRecordHeaderLen+attrReturnedSetLen-1))
		_, err := parseBulkFingerprintBuffer(ctx, rec, 1)
		Expect(err).To(HaveOccurred())
	})

	It("rejects a buffer too short for the declared count", func() {
		rec := buildBulkRecord("a.md", 1, base, 10, false, true)
		_, err := parseBulkFingerprintBuffer(ctx, rec, 2)
		Expect(err).To(HaveOccurred())
	})
})
