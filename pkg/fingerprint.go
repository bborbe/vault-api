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
// digest of their names across the tasks, goals and topics directories plus the
// archived task pages under <tasksDir>/archive/YYYY/MM/DD/. A write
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
// It lists each page directory once and stats each entry, walking the tasks
// directory's archive layout recursively (Lstat per archived page) with no file
// reads, mirroring what Build lists. A directory that cannot be read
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
		if dir != "" && dir == cfg.TasksDir {
			archivePart, err := scanArchivePages(ctx, nil, cfg.VaultPath, dir, names)
			if err != nil {
				return Fingerprint{}, err
			}
			fp.Count += archivePart.Count
			fp.TotalSize += archivePart.TotalSize
			if archivePart.MaxModTime.After(fp.MaxModTime) {
				fp.MaxModTime = archivePart.MaxModTime
			}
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
	entries, err := scanFingerprintDir(ctx, filepath.Join(vaultPath, dir))
	if err != nil {
		return fp, err
	}
	for i, entry := range entries {
		if i%fingerprintCtxCheckInterval == 0 {
			if err := ctx.Err(); err != nil {
				return fp, err
			}
		}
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
	return fp, nil
}

// archivePageEntry is one archived page as the fingerprint and page-state walks
// report it: its vault-relative date directory ("25 Tasks/archive/2026/12/01")
// and its file name including the .md extension.
type archivePageEntry struct {
	DateDir string
	Name    string
	Size    int64
	ModTime time.Time
}

// scanArchivePages walks the exact archive layout under <tasksDir>/archive and
// folds each page into the optional state map (keyed by its vault-relative
// path) and the optional name digest, returning the same count/size/mtime
// contribution fingerprintDir returns for a live page directory. A missing or
// non-directory archive path contributes nothing, so a vault with no archive
// folder keeps the fingerprint and page state it had before.
func scanArchivePages(
	ctx context.Context,
	state PageState,
	vaultPath, tasksDir string,
	names hash.Hash64,
) (Fingerprint, error) {
	var fp Fingerprint
	files, err := archivePageFiles(ctx, vaultPath, tasksDir)
	if err != nil {
		return fp, err
	}
	for i, file := range files {
		if i%fingerprintCtxCheckInterval == 0 {
			if err := ctx.Err(); err != nil {
				return fp, err
			}
		}
		entry, ok, err := readArchivePageEntry(vaultPath, tasksDir, file)
		if err != nil {
			return fp, err
		}
		if !ok {
			continue
		}
		recordArchivePage(state, names, entry)
		addArchiveFingerprint(&fp, entry)
	}
	return fp, nil
}

// archivePageFiles lists the markdown files under the archive layout. A missing
// or non-directory archive path contributes nothing.
func archivePageFiles(ctx context.Context, vaultPath, tasksDir string) ([]string, error) {
	if tasksDir == "" {
		return nil, nil
	}
	base := filepath.Join(vaultPath, filepath.FromSlash(tasksDir), "archive")
	// Lstat matches the archive scan: a symlinked archive root is not a real
	// archive directory and contributes no pages here, while the archive scan
	// fails closed (ArchiveUnavailable) on the same path.
	info, err := os.Lstat(base)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if !info.IsDir() {
		return nil, nil
	}
	return archiveFiles(ctx, base, tasksDir, vaultPath)
}

// readArchivePageEntry stats one archived page file and resolves its exact
// date directory and filename. A file that vanished between listing and stat is
// skipped rather than reported as an error.
func readArchivePageEntry(
	vaultPath, tasksDir, file string,
) (archivePageEntry, bool, error) {
	dateDir, name, ok := parseArchivePath(tasksDir, relPath(vaultPath, file))
	if !ok {
		return archivePageEntry{}, false, nil
	}
	fileInfo, regular, err := archivePageFileStats(file)
	if err != nil {
		return archivePageEntry{}, false, err
	}
	if !regular {
		return archivePageEntry{}, false, nil
	}
	return archivePageEntry{
		DateDir: dateDir,
		Name:    name + ".md",
		Size:    fileInfo.Size(),
		ModTime: fileInfo.ModTime(),
	}, true, nil
}

// recordArchivePage folds one archived page into the optional state map and the
// optional name digest.
func recordArchivePage(state PageState, names hash.Hash64, entry archivePageEntry) {
	if state != nil {
		state[filepath.Join(filepath.FromSlash(entry.DateDir), entry.Name)] = PageFileState{
			Size:    entry.Size,
			ModTime: entry.ModTime,
		}
	}
	if names != nil {
		_, _ = names.Write([]byte(entry.DateDir))
		_, _ = names.Write([]byte{0})
		_, _ = names.Write([]byte(entry.Name))
		_, _ = names.Write([]byte{0})
	}
}

// addArchiveFingerprint folds one archived page into a fingerprint's count, size
// and newest modification time.
func addArchiveFingerprint(fp *Fingerprint, entry archivePageEntry) {
	fp.Count++
	fp.TotalSize += entry.Size
	if entry.ModTime.After(fp.MaxModTime) {
		fp.MaxModTime = entry.ModTime
	}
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

// bulkScanDirUnsorted is the page-state scan's seam: it skips the name sort the
// fingerprint digest needs, because a state map is order-independent.
var bulkScanDirUnsorted = bulkScanFingerprintDirUnsorted

// scanFingerprintDir lists dir's direct children with their size and
// modification time. On darwin the metadata is read in bulk with
// getattrlistbulk (one syscall per buffer instead of one lstat per file);
// elsewhere, or on any bulk failure, it falls back to os.ReadDir + Info. A
// context that is already done is returned as its error, never as a silent
// fallback walk.
func scanFingerprintDir(ctx context.Context, dir string) ([]fingerprintEntry, error) {
	entries, err := bulkScanDir(ctx, dir)
	if err == nil {
		return entries, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	entries = statFingerprintDir(ctx, dir)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	return entries, nil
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
