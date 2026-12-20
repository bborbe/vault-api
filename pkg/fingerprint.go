// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	"hash/fnv"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Fingerprint is a cheap change signal for a vault's page directories: the
// newest modification time, the number of *.md files, their total size and a
// digest of their names across the tasks, goals and topics directories. A write
// moves the newest mtime or the total size, a create or delete moves the count,
// and a rename moves the name digest — a same-directory `mv` preserves the
// file's mtime and keeps the count, so without the digest a rename would read
// as idle and its tick would skip, leaving the old row served and the new page
// unindexed. Any edit made outside vault-api (vault-cli writing frontmatter, an
// editor) moves it without a git commit or a filesystem watch.
type Fingerprint struct {
	MaxModTime time.Time
	Count      int
	// TotalSize is the sum of the page sizes. A rewrite that lands in the same
	// mtime tick and keeps the name moves it, where mtime alone would not.
	TotalSize int64
	// NameHash is the digest of the page paths the directories hold; zero for
	// an empty corpus. It is comparable so Fingerprint stays comparable.
	NameHash uint64
}

// fingerprintEntry is one direct child of a page directory as the fingerprint
// scan reports it.
type fingerprintEntry struct {
	Name    string
	IsDir   bool
	Size    int64
	ModTime time.Time
	// sizeKnown is false when the platform bulk scan returned no size for the
	// entry (e.g. a symlink); the darwin scan fills those few entries with a
	// single lstat so the result matches a per-entry stat.
	sizeKnown bool
}

// bulkScanDir is a variable so a spec can force the per-entry fallback.
var bulkScanDir = bulkScanFingerprintDir

// scanFingerprintDir lists the markdown page entries directly in dir, with
// their size and modification time. On darwin the metadata is read in bulk
// with getattrlistbulk (one syscall per buffer instead of one lstat per file);
// elsewhere, or on any bulk failure, it falls back to os.ReadDir + Info.
// Entries are returned sorted by name so the name digest is stable across
// calls for the same set of pages.
func scanFingerprintDir(ctx context.Context, dir string) []fingerprintEntry {
	entries, err := bulkScanDir(ctx, dir)
	if err == nil {
		return entries
	}
	return statFingerprintDir(ctx, dir)
}

// statFingerprintDir is the per-entry fallback: os.ReadDir plus one stat per
// markdown page. It filters non-pages before the stat, as the pre-bulk code
// did, and keeps os.ReadDir's name order (so no sort is needed). It tolerates
// entries that vanish between the listing and the stat.
func statFingerprintDir(ctx context.Context, dir string) []fingerprintEntry {
	dirEntries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	entries := make([]fingerprintEntry, 0, len(dirEntries))
	for _, entry := range dirEntries {
		if err := ctx.Err(); err != nil {
			return entries
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		entries = append(entries, fingerprintEntry{
			Name:      entry.Name(),
			IsDir:     entry.IsDir(),
			Size:      info.Size(),
			ModTime:   info.ModTime(),
			sizeKnown: true,
		})
	}
	return entries
}

// PageFingerprint computes the Fingerprint of the directories the index reads.
// It lists each directory once and reads each page entry's size and
// modification time, with no recursion and no file reads, mirroring what Build
// lists. A directory that cannot be read contributes nothing: Build reports
// that failure itself. It stops early when ctx is done.
func PageFingerprint(ctx context.Context, cfg Config) Fingerprint {
	var fp Fingerprint
	names := fnv.New64a()
	for _, dir := range []string{cfg.TasksDir, cfg.GoalsDir, cfg.TopicsDir} {
		// An unset page directory is not the vault root: filepath.Join(path, "")
		// would read the vault root and fold its markdown files into the digest.
		if dir == "" {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		for _, entry := range scanFingerprintDir(ctx, filepath.Join(cfg.VaultPath, dir)) {
			if entry.IsDir || !strings.HasSuffix(entry.Name, ".md") {
				continue
			}
			fp.Count++
			fp.TotalSize += entry.Size
			if entry.ModTime.After(fp.MaxModTime) {
				fp.MaxModTime = entry.ModTime
			}
			// The scan returns entries sorted by name, so the digest is stable
			// across calls for the same set of pages.
			_, _ = names.Write([]byte(dir))
			_, _ = names.Write([]byte{0})
			_, _ = names.Write([]byte(entry.Name))
			_, _ = names.Write([]byte{0})
		}
	}
	if fp.Count > 0 {
		fp.NameHash = names.Sum64()
	}
	return fp
}
