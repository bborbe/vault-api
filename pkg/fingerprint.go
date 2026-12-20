// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	"hash"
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

// fingerprintCtxCheckInterval is how many directory entries the ctx-aware walk
// reads between context checks. One check per 256 entries keeps a cancelled walk
// bounded without a select on every stat.
const fingerprintCtxCheckInterval = 256

// PageFingerprint computes the Fingerprint of the directories the index reads.
// It lists each directory once and stats each entry, with no recursion and no
// file reads, mirroring what Build lists. A directory that cannot be read
// contributes nothing: Build reports that failure itself. An interrupted walk
// returns a partial fingerprint; callers that need the error use
// PageFingerprintContext.
func PageFingerprint(ctx context.Context, cfg Config) Fingerprint {
	fp, _ := PageFingerprintContext(ctx, cfg)
	return fp
}

// PageFingerprintContext is PageFingerprint under a deadline: it checks ctx
// between page entries and returns ctx.Err() when the caller's deadline expires
// instead of walking every page. The walk stats every page in the page
// directories — the dominant cost of a refresh tick on a loaded host — so the
// refresh tick runs it under a deadline and retries on the next tick.
func PageFingerprintContext(ctx context.Context, cfg Config) (Fingerprint, error) {
	var fp Fingerprint
	names := fnv.New64a()
	for _, dir := range []string{cfg.TasksDir, cfg.GoalsDir, cfg.TopicsDir} {
		part, err := fingerprintDir(ctx, cfg.VaultPath, dir, names)
		if err != nil {
			return Fingerprint{}, err
		}
		fp.Count += part.Count
		fp.TotalSize += part.TotalSize
		if part.MaxModTime.After(fp.MaxModTime) {
			fp.MaxModTime = part.MaxModTime
		}
	}
	if fp.Count > 0 {
		fp.NameHash = names.Sum64()
	}
	return fp, nil
}

// fingerprintDir is one page directory's contribution to the fingerprint. An
// unset page directory is not the vault root: filepath.Join(path, "") would
// read the vault root and fold its markdown files into the digest. A directory
// that cannot be read contributes nothing: Build reports that failure itself.
func fingerprintDir(
	ctx context.Context,
	vaultPath string,
	dir string,
	names hash.Hash64,
) (Fingerprint, error) {
	var fp Fingerprint
	if dir == "" {
		return fp, nil
	}
	if err := ctx.Err(); err != nil {
		return fp, err
	}
	entries, err := os.ReadDir(filepath.Join(vaultPath, dir))
	if err != nil {
		return fp, nil
	}
	for i, entry := range entries {
		if i%fingerprintCtxCheckInterval == 0 {
			if err := ctx.Err(); err != nil {
				return fp, err
			}
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		fp.Count++
		fp.TotalSize += info.Size()
		if info.ModTime().After(fp.MaxModTime) {
			fp.MaxModTime = info.ModTime()
		}
		// os.ReadDir returns entries sorted by name, so the digest is stable
		// across calls for the same set of pages.
		_, _ = names.Write([]byte(dir))
		_, _ = names.Write([]byte{0})
		_, _ = names.Write([]byte(entry.Name()))
		_, _ = names.Write([]byte{0})
	}
	return fp, nil
}
