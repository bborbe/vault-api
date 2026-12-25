// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	stderrors "errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bborbe/errors"
	"github.com/bborbe/vault-cli/pkg/storage"
	"github.com/golang/glog"
)

// ErrNoIndexedHead reports that no build has published yet, so there is no base
// to diff from. The caller answers it with a full build, which is the only case
// in which one still runs outside startup.
var ErrNoIndexedHead = stderrors.New("no indexed head: a full build is required")

// ErrPartialRefresh reports that the changed set was only partly applied. The
// base is left in place so the next diff re-lists the failed paths; the error
// exists so a caller does not read a partial catch-up as a complete one.
var ErrPartialRefresh = stderrors.New("changed-set refresh applied only part of the set")

// changedPage is one entry of a changed set: the page directory it lives in
// (vault-relative: a configured TasksDir / GoalsDir / TopicsDir for a live page,
// or the exact archive date directory <tasksDir>/archive/YYYY/MM/DD for an
// archived one) and its file name without the extension. archive marks a page
// under the archive layout so the refresh updates the archive table instead of
// the live task rows; dir already addresses the file on disk for either kind.
type changedPage struct {
	dir     string
	name    string
	archive bool
}

// ChangedSet returns the pages that differ between indexedHead and the live
// working tree: committed since the base, staged, unstaged and untracked. It is
// the operator's command (2026-12-07):
//
//	( git diff --name-only --no-renames -z <sha> -- <dirs>
//	  git ls-files --others --exclude-standard -z -- <dirs> ) | sort -zu
//
// `git diff <sha>` with no second ref compares the commit against the working
// tree, so one call covers every writer's work since the base. `--no-renames`
// reports a rename as the old path (gone -> remove) plus the new one (exists ->
// index), which is what the index needs. `ls-files --others` adds the files a
// writer has not committed yet; ignored files stay out.
//
// tasksDir is the configured tasks directory, separate from dirs (the page
// directories to scan): it names the `<tasksDir>/archive/YYYY/MM/DD/<name>.md`
// layout an archive page path must match, so a vault whose tasks dir is empty
// never treats another page directory as the archive root.
func ChangedSet(
	ctx context.Context,
	vaultPath string,
	indexedHead string,
	tasksDir string,
	dirs []string,
) ([]changedPage, error) {
	if indexedHead == "" {
		return nil, ErrNoIndexedHead
	}
	scoped := nonEmptyDirs(dirs)
	if len(scoped) == 0 {
		return nil, nil
	}
	diffArgs := append(
		[]string{"diff", "--name-only", "--no-renames", "-z", indexedHead, "--"},
		scoped...,
	)
	changed, err := gitOutput(ctx, vaultPath, diffArgs...)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "git diff %s", indexedHead)
	}
	untrackedArgs := append(
		[]string{"ls-files", "--others", "--exclude-standard", "-z", "--"},
		scoped...,
	)
	untracked, err := gitOutput(ctx, vaultPath, untrackedArgs...)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "git ls-files --others")
	}
	return changedPages(scoped, tasksDir, changed, untracked), nil
}

// ChangedSetBetween returns the pages that differ between two commits under
// dirs, reading only the two trees and never the working tree. It is the cheap
// path for a vault whose HEAD moved: one tree-to-tree diff instead of the
// worktree diff and untracked scan ChangedSet runs, so a committed change is
// visible on the next scan tick without paying a stat of the whole working
// tree. It cannot see uncommitted or untracked files; the caller runs
// ChangedSet on its own slower cadence for those. tasksDir has the same meaning
// as in ChangedSet: the tasks directory whose archive layout is recognised.
func ChangedSetBetween(
	ctx context.Context,
	vaultPath string,
	fromHead string,
	toHead string,
	tasksDir string,
	dirs []string,
) ([]changedPage, error) {
	if fromHead == "" || toHead == "" {
		return nil, ErrNoIndexedHead
	}
	if !commitIDPattern.MatchString(fromHead) || !commitIDPattern.MatchString(toHead) {
		return nil, errors.Wrapf(
			ctx,
			ErrNoIndexedHead,
			"commit range %q..%q is not a pair of commit ids",
			fromHead,
			toHead,
		)
	}
	scoped := nonEmptyDirs(dirs)
	if len(scoped) == 0 {
		return nil, nil
	}
	diffArgs := append(
		[]string{"diff", "--name-only", "--no-renames", "-z", fromHead + ".." + toHead, "--"},
		scoped...,
	)
	changed, err := gitOutput(ctx, vaultPath, diffArgs...)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "git diff %s..%s", fromHead, toHead)
	}
	return changedPages(scoped, tasksDir, changed), nil
}

// nonEmptyDirs drops the empty configured directories so a vault without, say,
// a topics directory never hands git an empty pathspec.
func nonEmptyDirs(dirs []string) []string {
	scoped := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		if dir != "" {
			scoped = append(scoped, dir)
		}
	}
	return scoped
}

// changedLinkPaths returns the vault-relative markdown paths that differ between
// base and the live working tree over the WHOLE vault (not only the page dirs):
// committed since the base, staged, unstaged and untracked. It applies the same
// filter the link index walk does — markdown files only, and never a file under
// a hidden directory.
func changedLinkPaths(ctx context.Context, vaultPath, base string) ([]string, error) {
	if base == "" {
		return nil, ErrNoIndexedHead
	}
	diffArgs := []string{"diff", "--name-only", "--no-renames", "-z", base}
	changed, err := gitOutput(ctx, vaultPath, diffArgs...)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "git diff %s", base)
	}
	untracked, err := gitOutput(
		ctx,
		vaultPath,
		"ls-files", "--others", "--exclude-standard", "-z",
	)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "git ls-files --others")
	}
	return linkPaths(changed, untracked), nil
}

// linkPaths filters NUL-separated git output down to the vault-relative markdown
// paths the link index reads, sorted and deduplicated.
func linkPaths(outputs ...string) []string {
	seen := make(map[string]struct{})
	for _, out := range outputs {
		for _, rel := range strings.Split(out, "\x00") {
			if isLinkPagePath(rel) {
				seen[rel] = struct{}{}
			}
		}
	}
	paths := make([]string, 0, len(seen))
	for rel := range seen {
		paths = append(paths, rel)
	}
	sort.Strings(paths)
	return paths
}

// isLinkPagePath reports whether a vault-relative path is a markdown page the
// link index walk would visit: a .md file outside every hidden directory.
func isLinkPagePath(rel string) bool {
	if rel == "" || strings.HasPrefix(rel, "/") || !strings.HasSuffix(rel, ".md") {
		return false
	}
	segments := strings.Split(rel, "/")
	for _, segment := range segments[:len(segments)-1] {
		if segment == "" || segment == "." || segment == ".." || strings.HasPrefix(segment, ".") {
			return false
		}
	}
	last := segments[len(segments)-1]
	return last != "" && last != "." && last != ".."
}

// changedPages maps NUL-separated vault-relative paths onto the page directories
// they belong to, dropping anything outside those directories and anything that
// is not a markdown page. The result is sorted and deduplicated, because a path
// can be both changed and untracked in the same tick.
func changedPages(scoped []string, archiveTasksDir string, outputs ...string) []changedPage {
	seen := make(map[changedPage]struct{})
	for _, out := range outputs {
		for _, rel := range strings.Split(out, "\x00") {
			if page, ok := pageFromPath(scoped, archiveTasksDir, rel); ok {
				seen[page] = struct{}{}
			}
		}
	}
	pages := make([]changedPage, 0, len(seen))
	for page := range seen {
		pages = append(pages, page)
	}
	sort.Slice(pages, func(a, b int) bool {
		if pages[a].dir != pages[b].dir {
			return pages[a].dir < pages[b].dir
		}
		return pages[a].name < pages[b].name
	})
	return pages
}

// pageFromPath maps one vault-relative path onto the page directory it belongs
// to. A path outside the configured directories, a non-markdown file, or a page
// one level below the directory is not a page the index reads — the vault layout
// is flat inside each directory. archiveTasksDir is the configured tasks
// directory (empty when none is configured) and is the only one whose archive
// layout <tasksDir>/archive/YYYY/MM/DD/<name>.md is accepted; goals and topics
// stay one level deep.
func pageFromPath(scoped []string, archiveTasksDir, rel string) (changedPage, bool) {
	if rel == "" || !strings.HasSuffix(rel, ".md") {
		return changedPage{}, false
	}
	if archiveTasksDir != "" {
		if dateDir, name, ok := parseArchivePath(archiveTasksDir, rel); ok {
			return changedPage{dir: dateDir, name: name, archive: true}, true
		}
	}
	for _, dir := range scoped {
		prefix := dir + "/"
		if !strings.HasPrefix(rel, prefix) {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(rel, prefix), ".md")
		if name == "" || strings.Contains(name, "/") {
			return changedPage{}, false
		}
		return changedPage{dir: dir, name: name}, true
	}
	return changedPage{}, false
}

// gitOutput runs one git command against the vault's git-dir and work-tree and
// returns its stdout. The paths are passed explicitly rather than inherited from
// the process working directory: the pod's cwd is not the vault, and a bare `git`
// would walk up from it and fail or, worse, read another repository.
func gitOutput(ctx context.Context, vaultPath string, args ...string) (string, error) {
	base := make([]string, 0, 4+len(args))
	base = append(
		base,
		"--git-dir",
		filepath.Join(vaultPath, ".git"),
		"--work-tree",
		vaultPath,
	)
	base = append(base, args...)
	// #nosec G204 -- the binary is the literal "git", the vault path comes from
	// configuration, and every other argument is built here from that path or from
	// a commit SHA read out of this same repository. No request value reaches it.
	out, err := execGit(ctx, base)
	if err != nil {
		return "", err
	}
	return out, nil
}

// execGit runs one git invocation and returns its stdout, folding stderr into the
// error so a failure names the command and git's own reason.
func execGit(ctx context.Context, args []string) (string, error) {
	// #nosec G204 -- the binary is the literal "git"; see gitOutput for why no
	// request value reaches the argument list.
	cmd := exec.CommandContext(ctx, "git", args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", errors.Wrapf(
			ctx,
			err,
			"git %s: %s",
			strings.Join(args, " "),
			strings.TrimSpace(stderr.String()),
		)
	}
	return string(out), nil
}

// RefreshChanged brings the index up to date by reading only the pages that
// changed since the commit its content corresponds to, and returns how many
// paths changed and how many pages were actually re-parsed.
//
// It never runs a full build. An unknown base is reported as ErrNoIndexedHead so
// the caller decides; an unreadable page is retried from a bounded retry set
// rather than escalating the whole vault to a rebuild.
//
// The base always advances to head, even when some pages failed: pinning it would
// make the diff set grow on every tick while one unreadable page kept the whole
// vault behind. The failed pages need no separate set — they are in refreshSeen,
// so the next refresh re-reads them as ghosts — but the count is recorded in
// refreshFailed, because the periodic loop would otherwise see an unmoved HEAD and
// never call the refresh again.
//
// Two sets are carried between calls, and both exist to catch what the diff
// cannot. refreshSeen is the pages the last refresh applied from the WORKING TREE:
// a page in it that is listed by neither `git diff <base>` nor `ls-files --others`
// this tick is a ghost — deleted before it was ever committed, or reverted to the
// committed content — and nothing else would ever re-list it, so its row would
// stay stale forever. It is re-read (or removed) once, explicitly.
//
// The diff runs on every call, including when HEAD has not moved since the base.
// HEAD is not the whole state: a writer edits the working tree long before
// anything commits it, so a refresh gated on "head == base" would report an empty
// set for exactly the change the filesystem watcher just announced, and the
// periodic/dropped-event safety net would be a no-op in local watch mode, where
// HEAD only moves when git-ai-sync commits.
func (i *Index) RefreshChanged(
	ctx context.Context,
	store storage.PageStorage,
) (int, int, error) {
	return i.RefreshChangedWithFingerprint(ctx, store, Fingerprint{}, false)
}

// RefreshChangedNoFingerprint is RefreshChanged without the page-directory
// fingerprint: it neither walks the page directories before the diff nor
// records an applied fingerprint. A caller that does not gate its ticks on a
// fingerprint would otherwise pay a full stat of every page for a value
// nothing reads.
func (i *Index) RefreshChangedNoFingerprint(
	ctx context.Context,
	store storage.PageStorage,
) (int, int, error) {
	return i.refreshChanged(ctx, store, Fingerprint{}, true, false)
}

// RefreshChangedWithFingerprint is RefreshChanged reusing a fingerprint the
// caller already walked this tick (fpSet). The refresh loop's idle check walks
// the page directories moments before the diff runs, so a second walk inside
// this call is the same tree twice — the dominant cost of a changed tick on a
// large vault. A caller's fingerprint was captured earlier in the same tick,
// before this call reads anything, so it is at least as conservative as one
// taken here: a write landing in between leaves the next tick's fingerprint
// different and is applied there.
func (i *Index) RefreshChangedWithFingerprint(
	ctx context.Context,
	store storage.PageStorage,
	fp Fingerprint,
	fpSet bool,
) (int, int, error) {
	return i.refreshChanged(ctx, store, fp, fpSet, true)
}

// refreshChanged applies the changed set and, when recordFingerprint is true,
// walks (unless fpSet) and records the page-directory fingerprint.
func (i *Index) refreshChanged(
	ctx context.Context,
	store storage.PageStorage,
	fp Fingerprint,
	fpSet bool,
	recordFingerprint bool,
) (int, int, error) {
	i.buildMu.Lock()
	defer i.buildMu.Unlock()

	base := i.IndexedHead()
	if base == "" {
		return 0, 0, ErrNoIndexedHead
	}
	head := ResolveHead(i.cfg.VaultPath)
	if head == "" {
		return 0, 0, stderrors.New("changed-set refresh: the working tree has no resolvable HEAD")
	}

	start := time.Now()
	// Captured before the diff reads anything: a write that lands while the refresh
	// applies its pages leaves the next tick's fingerprint different from this one,
	// so it is applied there instead of being folded into the recorded value.
	var fingerprint Fingerprint
	if recordFingerprint {
		fingerprint = fp
		if !fpSet {
			var err error
			fingerprint, err = PageFingerprintContext(ctx, i.cfg)
			if err != nil {
				return 0, 0, errors.Wrap(ctx, err, "refresh fingerprint")
			}
		}
	}
	pages, err := ChangedSet(
		ctx,
		i.cfg.VaultPath,
		base,
		i.cfg.TasksDir,
		[]string{i.cfg.TasksDir, i.cfg.GoalsDir, i.cfg.TopicsDir},
	)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, 0, errors.Wrap(ctx, ctxErr, "refresh diff interrupted")
		}
		return 0, 0, err
	}

	current := make(map[changedPage]struct{}, len(pages))
	for _, page := range pages {
		current[page] = struct{}{}
	}
	work := i.refreshWork(pages, current)

	parsed, unapplied, applyErr := i.applyChangedWork(ctx, store, work)
	i.rememberRefreshSeen(current, unapplied)
	if applyErr != nil {
		return 0, 0, applyErr
	}
	i.markRefreshed(head)
	i.retryArchiveScan(ctx)
	if recordFingerprint {
		i.RememberFingerprint(fingerprint)
	}

	glog.Infof(
		"refresh: %d changed, %d parsed, took=%s, source=diff",
		len(work),
		parsed,
		time.Since(start).Round(time.Millisecond),
	)
	if len(unapplied) > 0 {
		return len(work), parsed, errors.Wrapf(
			ctx,
			ErrPartialRefresh,
			"%d of %d page(s) could not be applied; the base advanced to %s and they are re-read as ghosts",
			len(unapplied),
			len(work),
			head,
		)
	}
	return len(work), parsed, nil
}

// rememberRefreshSeen records the pages this tick's diff covered and the pages
// it did not apply. refreshSeen must keep the unapplied pages — failed ones and,
// after a tick cancelled at its deadline, the unreached ghosts the next tick's
// diff will not name (the file is committed and unchanged): dropping them here
// would retire the only thing that could ever re-read them. refreshFailed counts
// every unapplied page, so a deadline-interrupted tick leaves PendingRefresh()
// true and the next tick retries at once instead of waiting out the idle gate.
func (i *Index) rememberRefreshSeen(
	current map[changedPage]struct{},
	unapplied map[changedPage]struct{},
) {
	nextSeen := make(map[changedPage]struct{}, len(current)+len(unapplied))
	for page := range current {
		nextSeen[page] = struct{}{}
	}
	for page := range unapplied {
		nextSeen[page] = struct{}{}
	}
	i.mu.Lock()
	i.refreshSeen = nextSeen
	i.refreshFailed = len(unapplied)
	i.mu.Unlock()
}

// applyChangedWork applies the tick's work set and returns how many pages were
// parsed and the set it did not apply — the failed pages plus, after a tick
// cancelled at its deadline, the pages it did not reach. It stops early when
// ctx is done so a tick whose deadline expired does not keep reading pages.
func (i *Index) applyChangedWork(
	ctx context.Context,
	store storage.PageStorage,
	work []changedPage,
) (int, map[changedPage]struct{}, error) {
	parsed := 0
	unapplied := make(map[changedPage]struct{})
	batch := i.newRefreshBatch()
	// Commit on every exit, including an interrupted tick: the pages applied
	// before the deadline must not be dropped on the floor.
	defer batch.commit()
	for idx, page := range work {
		if ctxErr := ctx.Err(); ctxErr != nil {
			for _, rest := range work[idx:] {
				unapplied[rest] = struct{}{}
			}
			return parsed, unapplied, errors.Wrap(ctx, ctxErr, "refresh apply interrupted")
		}
		if i.applyChangedPage(ctx, store, page, batch) {
			parsed++
			continue
		}
		unapplied[page] = struct{}{}
	}
	return parsed, unapplied, nil
}

// refreshWork is the set this tick must apply: the changed pages, plus anything
// still waiting in the retry set, plus the ghosts — pages the previous refresh
// applied from the working tree that the diff and the untracked list no longer
// name. Ghosts are applied once and then dropped, because re-reading a page that
// reverted to its committed content is an idempotent upsert and a page that was
// deleted before it was committed is removed by the same call.
func (i *Index) refreshWork(
	pages []changedPage,
	current map[changedPage]struct{},
) []changedPage {
	i.mu.RLock()
	seenSet := i.refreshSeen
	i.mu.RUnlock()

	work := make([]changedPage, 0, len(pages)+len(seenSet))
	work = append(work, pages...)
	for page := range seenSet {
		if _, ok := current[page]; ok {
			continue
		}
		work = append(work, page)
	}
	return work
}

// applyChangedPage indexes or removes one page of the changed set and reports
// whether it was applied. A page that cannot be read is left for the next tick:
// its row stays as it was and RefreshChanged leaves the base in place, so the next
// diff re-lists the path — which is why a read failure is logged rather than
// swallowed.
func (i *Index) applyChangedPage(
	ctx context.Context,
	store storage.PageStorage,
	page changedPage,
	batch *refreshBatch,
) bool {
	path := filepath.Join(i.cfg.VaultPath, page.dir, page.name+".md")
	if page.archive {
		return i.applyChangedArchivePage(ctx, page, path, batch)
	}
	info, statErr := os.Stat(path)
	if statErr != nil {
		if !os.IsNotExist(statErr) {
			glog.Warningf("refresh: stat %q failed, leaving its row: %v", path, statErr)
			return false
		}
		i.removeChangedPage(page, batch)
		return true
	}
	// The diff re-lists every dirty page on every tick until something commits
	// it. Re-reading one whose size and mtime have not moved would parse
	// identical bytes, which is the whole cost of a tick on a vault with a
	// hundred uncommitted pages.
	if i.pageStatUnchanged(page, info) {
		return true
	}
	read, err := store.ReadPage(ctx, i.cfg.VaultPath, page.dir, page.name)
	if err != nil {
		// A file that reads but does not parse is not a transient failure: retrying
		// it re-fails on every tick, keeps its stale pre-break row served, and holds
		// the refresh partial forever. Treat it the way a full build does.
		if i.applyUnparseablePage(ctx, page, path, batch) {
			i.rememberPageStat(page, info)
			return true
		}
		glog.Warningf(
			"refresh: reading %q failed, leaving its row for the next tick: %v",
			path,
			err,
		)
		return false
	}
	switch page.dir {
	case i.cfg.GoalsDir:
		i.upsertGoalPage(ctx, read, batch)
	case i.cfg.TopicsDir:
		i.upsertTopicPage(read, batch)
	default:
		// A rename's create can arrive before its delete; drop the moved-from row
		// first so a consumer keyed by identifier sees the delete first.
		i.removeTaskMovedFromPage(read, batch)
		i.upsertTaskPage(ctx, read, batch)
	}
	i.rememberPageStat(page, info)
	return true
}

// applyChangedArchivePage applies one changed archive path. It uses the same
// archivePageFileStats rule as the full scan: a path that is not a regular file
// (a symlink, a directory, a FIFO) is not an archived page, so any entry held
// for it is removed instead of indexing a page the scan would skip.
func (i *Index) applyChangedArchivePage(
	ctx context.Context,
	page changedPage,
	path string,
	batch *refreshBatch,
) bool {
	info, regular, err := archivePageFileStats(path)
	if err != nil {
		glog.Warningf(
			"refresh: stat archived page %q failed, leaving its entry: %v",
			path,
			err,
		)
		return false
	}
	if !regular {
		i.removeChangedPage(page, batch)
		return true
	}
	if i.pageStatUnchanged(page, info) {
		return true
	}
	entry, outcome := i.readArchiveEntry(ctx, page.dir, page.name, path)
	switch outcome {
	case archiveReadOK:
		batch.upsertArchive(entry)
		i.rememberPageStat(page, info)
		return true
	case archiveReadNotRegular:
		i.removeChangedPage(page, batch)
		return true
	default:
		glog.Warningf(
			"refresh: reading archived page %q failed, leaving its entry for the next tick",
			path,
		)
		return false
	}
}

// applyUnparseablePage handles a page whose bytes are readable but whose
// frontmatter the page storage rejected, and reports whether it did. It mirrors
// the full build, so an incremental refresh and a rebuild describe the page
// identically: the stale row goes, a task whose status line is still legible is
// served degraded, and anything else is recorded as invalid and counted once.
//
// It reports false — the transient case the caller retries — when the file
// cannot be read, or when its frontmatter is well-formed, since then the read
// failure was not about the content.
func (i *Index) applyUnparseablePage(
	ctx context.Context,
	page changedPage,
	path string,
	batch *refreshBatch,
) bool {
	// #nosec G304 -- path is built from the configured vault path and a page
	// name the git diff of that same vault returned.
	content, err := os.ReadFile(path)
	if err != nil || frontmatterParses(ctx, content) {
		return false
	}
	relPath := filepath.Join(page.dir, page.name+".md")
	switch page.dir {
	case i.cfg.GoalsDir:
		batch.removeGoal(relPath)
		batch.markInvalidGoal(page.name, "unparseable frontmatter")
	case i.cfg.TopicsDir:
		// The stale row goes and the page is recorded invalid, counted once. The
		// invalid map is what lets a later repair clear both, and what a snapshot
		// carries so a warm start reports the same warning count.
		batch.removeTopic(relPath)
		batch.markInvalidTopic(page.name, "unparseable frontmatter")
	default:
		batch.removeTask(relPath)
		if item, ok := i.degradedTaskItem(page.name, i.cfg.VaultPath); ok {
			batch.upsertTask(item)
			return true
		}
		batch.markInvalidTask(page.name, "unparseable frontmatter")
	}
	return true
}

// frontmatterParses reports whether the storage layer would parse content's
// frontmatter. It calls that layer's own parser rather than re-deriving the rule,
// because the two answers must agree exactly: a page this accepts but the library
// rejects keeps the every-tick retry this change exists to end.
func frontmatterParses(ctx context.Context, content []byte) bool {
	// A cancelled context is not a verdict about the page: report "parses" so the
	// caller leaves the row alone and retries, instead of dropping a page whose only
	// fault is that the process was shutting down.
	if ctx.Err() != nil {
		return true
	}
	_, err := storage.ParseFrontmatterMap(ctx, content)
	return err == nil
}

// markInvalidEntry records name and its slug and reports whether the page was
// new to the map, which is when the caller counts a warning.
func markInvalidEntry(invalid map[string]string, name, reason string) bool {
	_, present := invalid[name]
	invalid[name] = reason
	invalid[slugify(name)] = reason
	return !present
}

// pageStatUnchanged reports whether the page file carries the size and
// modification time it had when the refresh last applied it.
func (i *Index) pageStatUnchanged(page changedPage, info os.FileInfo) bool {
	i.mu.RLock()
	prev, ok := i.refreshStat[page]
	i.mu.RUnlock()
	return ok && prev.Size == info.Size() && prev.ModTime.Equal(info.ModTime())
}

// rememberPageStat records the stat the page carried when it was applied, so the
// next tick can skip it while the file is untouched.
func (i *Index) rememberPageStat(page changedPage, info os.FileInfo) {
	i.mu.Lock()
	if i.refreshStat == nil {
		i.refreshStat = map[changedPage]PageFileState{}
	}
	i.refreshStat[page] = PageFileState{Size: info.Size(), ModTime: info.ModTime()}
	i.mu.Unlock()
}

// forgetRemovedPathStatLocked drops the page-stat cache entry of a removed
// vault-relative page path. Every removal path (live and archive, direct and
// batched) calls it under i.mu, so a page restored with the same size and mtime
// is always re-read rather than skipped by pageStatUnchanged.
func (i *Index) forgetRemovedPathStatLocked(relPath string) {
	if dateDir, name, ok := parseArchivePath(i.cfg.TasksDir, relPath); ok {
		delete(i.refreshStat, changedPage{dir: dateDir, name: name, archive: true})
		return
	}
	dir := filepath.ToSlash(filepath.Dir(relPath))
	name := strings.TrimSuffix(filepath.Base(relPath), ".md")
	delete(i.refreshStat, changedPage{dir: dir, name: name})
}

// removeChangedPage drops the row of a page that no longer exists on disk. The
// removers key on the VAULT-RELATIVE path a row carries ("25 Tasks/Alpha.md"), not
// on a filesystem path: passing the absolute one matched nothing, so a deleted page
// kept its row while the base advanced and no later diff re-listed it.
func (i *Index) removeChangedPage(page changedPage, batch *refreshBatch) {
	if page.archive {
		batch.removeArchive(archivePath(i.cfg.TasksDir, page.dir, page.name))
		return
	}
	relPath := filepath.Join(page.dir, page.name+".md")
	switch page.dir {
	case i.cfg.GoalsDir:
		batch.removeGoal(relPath)
		batch.clearInvalidGoal(page.name)
	case i.cfg.TopicsDir:
		batch.removeTopic(relPath)
		batch.clearInvalidTopic(page.name)
	default:
		batch.removeTask(relPath)
		batch.clearInvalidTask(page.name)
	}
}
