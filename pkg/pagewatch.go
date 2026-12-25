// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	stderrors "errors"
	"hash"
	"hash/fnv"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bborbe/errors"
	"github.com/bborbe/vault-cli/pkg/storage"
)

// PageState is a per-file change signal for one vault's page directories: each
// markdown page's size and modification time, keyed by its vault-relative path.
// A single-file edit moves exactly one entry, so an attached vault can be kept
// current by reading only the pages that changed instead of rebuilding the whole
// tree. It is the incremental counterpart of Fingerprint, which only answers
// "did anything change" and cannot say which page.
type PageState map[string]PageFileState

// PageFileState is one page file's change signal.
type PageFileState struct {
	Size    int64
	ModTime time.Time
}

// PageChange is one page an attached vault's index must re-read, or drop.
type PageChange struct {
	// Name is the bare page name, without the .md extension.
	Name string
	// Path is the vault-relative page path the index stores, e.g. "tasks/Foo.md".
	Path string
	// Deleted is true when the file no longer exists.
	Deleted bool
}

// treeIdleTimeout bounds the git status TreeIdle shells out to.
const treeIdleTimeout = 5 * time.Second

// TreeIdle reports whether an attached vault has no uncommitted change under its
// page directories. Paired with an unchanged HEAD it proves no page can have
// moved, so the caller may skip ScanPageState entirely.
//
// That skip is the only way to avoid the per-file stat cost on a quiet vault, and
// on a multi-vault instance most attached vaults are quiet most of the time:
// measured 2026-12-12 with 12 attached vaults, 8 were clean on a single sample,
// including the largest at 35k pages. A clean status costs one git process; the
// walk it replaces costs one stat per page.
//
// It answers false whenever the answer would be unsound:
//   - an ignored entry under the page dirs, because a page matched by .gitignore
//     never appears in `git status` at all — its edits would be invisible here
//     and the walk must still run;
//   - any git error, so an unreadable repository falls back to the walk rather
//     than silently freezing the vault's rows.
func TreeIdle(ctx context.Context, cfg Config) bool {
	dirs := pageDirs(cfg)
	if len(dirs) == 0 {
		return false
	}
	// A git process that hangs must not hang the tick that asked: the caller is a
	// periodic loop, and an unbounded subprocess would silently stop every
	// attached vault on this instance.
	ctx, cancel := context.WithTimeout(ctx, treeIdleTimeout)
	defer cancel()
	args := append([]string{"status", "--porcelain", "--ignored", "--"}, dirs...)
	out, err := gitOutput(ctx, cfg.VaultPath, args...)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) != "" {
			// Any entry at all — changed, untracked, or ignored — means the walk
			// cannot prove the vault is unchanged.
			return false
		}
	}
	return true
}

// ScanPageState walks the three page directories once (one directory read per
// directory — getattrlistbulk on darwin, ReadDir + stat elsewhere — no file
// reads, no recursion) and returns every markdown page's state keyed by its
// vault-relative path.
//
// It errors only when the vault path itself is unreadable, or a configured page
// directory fails to read for a reason other than not existing. The distinction
// is load-bearing: a caller that treated a read failure as "no pages" would diff
// it against the previous state as a delete of every page and empty the index on
// a transient I/O error. A genuinely missing optional directory (a vault with no
// topics dir) is tolerated and contributes nothing.
func ScanPageState(ctx context.Context, cfg Config) (PageState, error) {
	return scanPageState(ctx, cfg, 0)
}

// ScanPageStateHint is ScanPageState with a capacity hint for the state map —
// the previous scan's page count — so the steady-state backstop walk does not
// grow and rehash the map on every tick. It computes no fingerprint and does
// not sort the entries, since neither is observable through the map.
func ScanPageStateHint(ctx context.Context, cfg Config, hint int) (PageState, error) {
	return scanPageState(ctx, cfg, hint)
}

func scanPageState(ctx context.Context, cfg Config, hint int) (PageState, error) {
	if _, err := os.Stat(cfg.VaultPath); err != nil {
		return nil, err
	}
	state := make(PageState, hint)
	for _, dir := range []string{cfg.TasksDir, cfg.GoalsDir, cfg.TopicsDir} {
		if dir == "" {
			continue
		}
		if err := scanPageDirState(ctx, state, cfg.VaultPath, dir); err != nil {
			return nil, err
		}
		if dir == cfg.TasksDir {
			if _, err := scanArchivePages(ctx, state, cfg.VaultPath, dir, nil); err != nil {
				return nil, err
			}
		}
	}
	return state, nil
}

// scanPageDirState records every markdown page in one directory into state
// without computing the directory fingerprint: the backstop scan only needs
// the state map, so it skips the per-entry hash writes and the entry sort the
// fingerprint requires.
func scanPageDirState(
	ctx context.Context,
	state PageState,
	vaultPath string,
	dir string,
) error {
	entries, err := scanPageDirEntriesUnsorted(ctx, filepath.Join(vaultPath, dir))
	if err != nil {
		return err
	}
	prefix := pageStatePathPrefix(dir)
	for i, entry := range entries {
		if i%fingerprintCtxCheckInterval == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		state[prefix+entry.Name] = PageFileState{
			Size:    entry.Size,
			ModTime: entry.ModTime,
		}
	}
	return nil
}

// pageStatePathPrefix returns the vault-relative path prefix for a page
// directory, matching filepath.Join(dir, name) without cleaning per entry.
func pageStatePathPrefix(dir string) string {
	cleaned := filepath.Clean(dir)
	if cleaned == "." {
		return ""
	}
	if strings.HasSuffix(cleaned, string(filepath.Separator)) {
		return cleaned
	}
	return cleaned + string(filepath.Separator)
}

// scanPageDirEntriesUnsorted lists one page directory's markdown pages without
// sorting them. It uses the bulk scan when the platform has one and falls back
// to os.ReadDir + one stat per page with the same error semantics as
// scanPageDirEntries.
func scanPageDirEntriesUnsorted(ctx context.Context, dirPath string) ([]fingerprintEntry, error) {
	entries, err := bulkScanDirUnsorted(ctx, dirPath)
	if err == nil {
		return markdownPageEntries(ctx, entries)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	return readPageDirEntries(ctx, dirPath)
}

// ScanPageStateAndFingerprint walks the three page directories once and returns
// both the page state and the page-directory fingerprint computed from the same
// entries. The fingerprint is the one PageFingerprintContext computes; the
// attached refresh tick's full-walk backstop uses this so a tick that reads
// every page directory does not walk them a second time for the fingerprint.
// ctx bounds the walk: a cancelled context stops it between entries and returns
// ctx.Err() instead of a partial state.
func ScanPageStateAndFingerprint(
	ctx context.Context,
	cfg Config,
) (PageState, Fingerprint, error) {
	if _, err := os.Stat(cfg.VaultPath); err != nil {
		return nil, Fingerprint{}, err
	}
	state := PageState{}
	var fp Fingerprint
	names := fnv.New64a()
	for _, dir := range []string{cfg.TasksDir, cfg.GoalsDir, cfg.TopicsDir} {
		if dir == "" {
			continue
		}
		part, err := scanPageDir(ctx, state, cfg.VaultPath, dir, names)
		if err != nil {
			return nil, Fingerprint{}, err
		}
		fp.Count += part.Count
		fp.TotalSize += part.TotalSize
		if part.MaxModTime.After(fp.MaxModTime) {
			fp.MaxModTime = part.MaxModTime
		}
		if dir == cfg.TasksDir {
			archivePart, err := scanArchivePages(ctx, state, cfg.VaultPath, dir, names)
			if err != nil {
				return nil, Fingerprint{}, err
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
	return state, fp, nil
}

// ScanPageStateChanged returns a copy of prev updated for the pages that differ
// between indexedHead and the live working tree under the configured page
// directories. It stats only those pages — a page that exists gets its current
// size and modification time, a page that is gone is removed — instead of walking
// every page directory. It is the git-diff-driven counterpart of ScanPageState
// and returns an error (including ErrNoIndexedHead when indexedHead is empty, or
// a git failure) when the changed set cannot be computed, so the caller falls
// back to the full ScanPageState walk.
func ScanPageStateChanged(
	ctx context.Context,
	cfg Config,
	indexedHead string,
	prev PageState,
) (PageState, error) {
	pages, err := ChangedSet(ctx, cfg.VaultPath, indexedHead, cfg.TasksDir, pageDirs(cfg))
	if err != nil {
		return nil, err
	}
	return applyPageStates(ctx, cfg, prev, pages)
}

// ScanPageStateChangedBetween returns a copy of prev updated for the pages that
// differ between two commits, stat-ing only those pages in the working tree.
// Unlike ScanPageStateChanged it never reads the working tree through git, so
// it is the cheap per-tick path when HEAD moved; uncommitted and untracked
// changes are picked up by ScanPageStateChanged on its slower cadence.
func ScanPageStateChangedBetween(
	ctx context.Context,
	cfg Config,
	fromHead string,
	toHead string,
	prev PageState,
) (PageState, error) {
	pages, err := ChangedSetBetween(
		ctx, cfg.VaultPath, fromHead, toHead, cfg.TasksDir, pageDirs(cfg),
	)
	if err != nil {
		return nil, err
	}
	return applyPageStates(ctx, cfg, prev, pages)
}

// applyPageStates returns a copy of prev with the state of each changed page
// refreshed from disk: a page that exists gets its current size and
// modification time, a page that is gone or became a directory is removed.
func applyPageStates(
	ctx context.Context,
	cfg Config,
	prev PageState,
	pages []changedPage,
) (PageState, error) {
	next := make(PageState, len(prev)+len(pages))
	for path, state := range prev {
		next[path] = state
	}
	for _, page := range pages {
		rel := filepath.Join(page.dir, page.name+".md")
		info, statErr := os.Lstat(filepath.Join(cfg.VaultPath, rel))
		if statErr != nil {
			if stderrors.Is(statErr, fs.ErrNotExist) {
				delete(next, rel)
				continue
			}
			return nil, errors.Wrapf(ctx, statErr, "stat changed page %q", rel)
		}
		if info.IsDir() {
			delete(next, rel)
			continue
		}
		next[rel] = PageFileState{Size: info.Size(), ModTime: info.ModTime()}
	}
	return next, nil
}

// pageDirs returns the configured non-empty page directories in scan order.
func pageDirs(cfg Config) []string {
	dirs := make([]string, 0, 3)
	for _, dir := range []string{cfg.TasksDir, cfg.GoalsDir, cfg.TopicsDir} {
		if dir != "" {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

// scanPageDir records every markdown page in one directory into state and
// returns that directory's contribution to the page-directory fingerprint. It
// reads the directory in bulk (getattrlistbulk on darwin, os.ReadDir + one stat
// per page elsewhere): the per-entry lstat walk was the dominant cost of the
// 60 s backstop scan on a large attached vault. The entries come back sorted by
// name, so the fingerprint digest matches the one fingerprintDir computes. A
// missing directory contributes nothing; any other read failure is returned, so
// the caller keeps the previous state instead of diffing a partial scan as
// deletes.
func scanPageDir(
	ctx context.Context,
	state PageState,
	vaultPath string,
	dir string,
	names hash.Hash64,
) (Fingerprint, error) {
	var fp Fingerprint
	entries, err := scanPageDirEntries(ctx, filepath.Join(vaultPath, dir))
	if err != nil {
		return fp, err
	}
	for i, entry := range entries {
		if i%fingerprintCtxCheckInterval == 0 {
			if err := ctx.Err(); err != nil {
				return fp, err
			}
		}
		state[pageStatePathPrefix(dir)+entry.Name] = PageFileState{
			Size:    entry.Size,
			ModTime: entry.ModTime,
		}
		fp.Count++
		fp.TotalSize += entry.Size
		if entry.ModTime.After(fp.MaxModTime) {
			fp.MaxModTime = entry.ModTime
		}
		// The scan returns entries sorted by name, so the digest is stable across
		// calls for the same set of pages (the same writes fingerprintDir makes).
		_, _ = names.Write([]byte(dir))
		_, _ = names.Write([]byte{0})
		_, _ = names.Write([]byte(entry.Name))
		_, _ = names.Write([]byte{0})
	}
	return fp, nil
}

// scanPageDirEntries lists one page directory's markdown pages sorted by name.
// On darwin the metadata is read in bulk with getattrlistbulk (one syscall per
// buffer instead of one lstat per file); on any bulk failure it falls back to
// os.ReadDir + one stat per page, keeping the error semantics ScanPageState
// relies on: a missing directory contributes nothing, any other read failure is
// returned so the caller never diffs a partial scan as deletes.
func scanPageDirEntries(ctx context.Context, dirPath string) ([]fingerprintEntry, error) {
	entries, err := bulkScanDir(ctx, dirPath)
	if err == nil {
		return markdownPageEntries(ctx, entries)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	return readPageDirEntries(ctx, dirPath)
}

// markdownPageEntries keeps the markdown page files from a directory listing,
// preserving its name order. It checks ctx between entries, like fingerprintDir,
// so a cancelled walk stops instead of finishing a large directory.
func markdownPageEntries(
	ctx context.Context,
	entries []fingerprintEntry,
) ([]fingerprintEntry, error) {
	pages := entries[:0]
	for i, entry := range entries {
		if i%fingerprintCtxCheckInterval == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if entry.IsDir || !strings.HasSuffix(entry.Name, ".md") {
			continue
		}
		pages = append(pages, entry)
	}
	return pages, nil
}

// readPageDirEntries is the per-entry fallback: os.ReadDir plus one stat per
// markdown page. A missing directory contributes nothing; any other read failure
// is returned, so the caller never treats a transient read error as "every page
// was deleted".
func readPageDirEntries(ctx context.Context, dirPath string) ([]fingerprintEntry, error) {
	dirEntries, err := os.ReadDir(dirPath)
	if err != nil {
		if stderrors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	entries := make([]fingerprintEntry, 0, len(dirEntries))
	for _, entry := range dirEntries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			// Gone between ReadDir and stat is a real delete; anything else is a
			// read failure, and treating it as a delete would drop a page that
			// still exists.
			if stderrors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		entries = append(entries, fingerprintEntry{
			Name:      entry.Name(),
			Size:      info.Size(),
			ModTime:   info.ModTime(),
			sizeKnown: true,
		})
	}
	return entries, nil
}

// DiffPageState returns the pages that differ between prev and next: a page
// whose size or modification time moved, a page that appeared, and a page that
// disappeared (Deleted). The result is sorted by path so a caller applies changes
// in a stable order. Neither map is mutated.
func DiffPageState(prev, next PageState) []PageChange {
	changes := make([]PageChange, 0)
	for path, cur := range next {
		old, ok := prev[path]
		if ok && old.Size == cur.Size && old.ModTime.Equal(cur.ModTime) {
			continue
		}
		changes = append(changes, pageChangeFor(path, false))
	}
	for path := range prev {
		if _, ok := next[path]; ok {
			continue
		}
		changes = append(changes, pageChangeFor(path, true))
	}
	// Deletes before creates, then by path. A rename is a delete of the old path
	// plus a create of the new one, and both carry the same task identifier: a
	// consumer that keys rows by that identifier drops the row when it applies the
	// delete, so a create applied first is then erased by the delete that follows.
	// Sorting the delete first keeps a rename visible under its new name.
	sort.Slice(changes, func(i, j int) bool {
		if changes[i].Deleted != changes[j].Deleted {
			return changes[i].Deleted
		}
		return changes[i].Path < changes[j].Path
	})
	return changes
}

// pageChangeFor derives a page's bare name from its vault-relative path. The
// entity kind is resolved by ApplyPageChange against the index's configured page
// directories, so a path outside them is refused there rather than guessed here.
func pageChangeFor(path string, deleted bool) PageChange {
	return PageChange{
		Name:    strings.TrimSuffix(filepath.Base(path), ".md"),
		Path:    path,
		Deleted: deleted,
	}
}

// ApplyPageChange applies one page change to an attached vault's index: a
// changed or new page is re-read and upserted, a deleted page is removed. It is
// the incremental counterpart of applyOneEvent, so an attached vault pays one
// page read per change instead of a full rebuild over the whole tree. It returns
// false when the change could not be applied (an unreadable page, or a path
// outside the page directories); the caller then falls back to a full rebuild.
func ApplyPageChange(
	ctx context.Context,
	index *Index,
	store storage.PageStorage,
	change PageChange,
) bool {
	return ApplyPageChanges(ctx, index, store, []PageChange{change})
}

// ApplyPageChanges applies one tick's page changes to an attached vault's index
// through ONE refresh batch, as applyChangedWork does for the changed-set
// refresh: every archive change of the tick is committed together, so a bulk
// archive move of N pages rebuilds the derived archive table once instead of N
// times (1,000 moved pages on 40,000 archived entries: one 40k-entry rebuild,
// not 1,000). It returns false when any change could not be applied; the caller
// then falls back to a full rebuild.
func ApplyPageChanges(
	ctx context.Context,
	index *Index,
	store storage.PageStorage,
	changes []PageChange,
) bool {
	batch := index.newRefreshBatch()
	ok := true
	for _, change := range changes {
		if ctx.Err() != nil {
			ok = false
			break
		}
		if !applyOnePageChange(ctx, index, store, change, batch) {
			ok = false
		}
	}
	batch.commit()
	return ok
}

// applyOnePageChange records one page change in the tick's batch and reports
// whether it could be applied: an archive path is removed directly or read and
// upserted, a live page goes through the same applyChangedPage the changed-set
// refresh uses.
func applyOnePageChange(
	ctx context.Context,
	index *Index,
	store storage.PageStorage,
	change PageChange,
	batch *refreshBatch,
) bool {
	rel := filepath.ToSlash(change.Path)
	if index.cfg.TasksDir != "" {
		if dateDir, name, matched := parseArchivePath(index.cfg.TasksDir, rel); matched {
			if change.Deleted {
				index.forgetPageStat(changedPage{dir: dateDir, name: name, archive: true})
				batch.removeArchive(archivePath(index.cfg.TasksDir, dateDir, name))
				return true
			}
			page := changedPage{dir: dateDir, name: name, archive: true}
			return index.applyChangedPage(ctx, store, page, batch)
		}
	}
	page, matched := changedPageFor(index, change)
	if !matched {
		return false
	}
	if change.Deleted {
		index.forgetPageStat(page)
		index.removeChangedPage(page, batch)
		return true
	}
	return index.applyChangedPage(ctx, store, page, batch)
}

// changedPageFor maps one PageChange onto the changedPage the refresh path
// applies: an exact archive path carries its date directory and archive flag, a
// live page its configured directory.
func changedPageFor(index *Index, change PageChange) (changedPage, bool) {
	rel := filepath.ToSlash(change.Path)
	if index.cfg.TasksDir != "" {
		if dateDir, name, ok := parseArchivePath(index.cfg.TasksDir, rel); ok {
			return changedPage{dir: dateDir, name: name, archive: true}, true
		}
	}
	dir, _, ok := index.pageDirKind(rel)
	if !ok {
		return changedPage{}, false
	}
	name := change.Name
	if name == "" {
		name = strings.TrimSuffix(filepath.Base(rel), ".md")
	}
	return changedPage{dir: dir, name: name}, true
}

// pageDirKind maps a vault-relative page path to the configured page directory
// and its entity kind. An archive path is handled before this by
// ApplyPageChange; a path whose directory matches none of the configured
// directories is not a page this index serves.
func (i *Index) pageDirKind(path string) (dir, kind string, ok bool) {
	// Clean both sides: ScanPageState builds the path with filepath.Join (already
	// clean), but a configured directory may carry a trailing slash or a leading
	// "./", and a raw comparison would silently defeat the incremental path for
	// that vault.
	seg := filepath.Clean(filepath.Dir(path))
	switch {
	case i.cfg.TasksDir != "" && seg == filepath.Clean(i.cfg.TasksDir):
		return i.cfg.TasksDir, "task", true
	case i.cfg.GoalsDir != "" && seg == filepath.Clean(i.cfg.GoalsDir):
		return i.cfg.GoalsDir, "goal", true
	case i.cfg.TopicsDir != "" && seg == filepath.Clean(i.cfg.TopicsDir):
		return i.cfg.TopicsDir, "topic", true
	}
	return "", "", false
}
