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
// (vault-relative, the configured TasksDir / GoalsDir / TopicsDir) and its file
// name without the extension.
type changedPage struct {
	dir  string
	name string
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
func ChangedSet(
	ctx context.Context,
	vaultPath string,
	indexedHead string,
	dirs []string,
) ([]changedPage, error) {
	if indexedHead == "" {
		return nil, ErrNoIndexedHead
	}
	scoped := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		if dir != "" {
			scoped = append(scoped, dir)
		}
	}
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
	return changedPages(scoped, changed, untracked), nil
}

// changedPages maps NUL-separated vault-relative paths onto the page directories
// they belong to, dropping anything outside those directories and anything that
// is not a markdown page. The result is sorted and deduplicated, because a path
// can be both changed and untracked in the same tick.
func changedPages(scoped []string, outputs ...string) []changedPage {
	seen := make(map[changedPage]struct{})
	for _, out := range outputs {
		for _, rel := range strings.Split(out, "\x00") {
			if page, ok := pageFromPath(scoped, rel); ok {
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
// is flat inside each directory.
func pageFromPath(scoped []string, rel string) (changedPage, bool) {
	if rel == "" || !strings.HasSuffix(rel, ".md") {
		return changedPage{}, false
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
// the caller decides; an unreadable page is skipped, leaving its previous row for
// the next tick to re-diff, rather than escalating the whole vault to a rebuild.
// The base advances only after every path in the set has been applied.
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
	pages, err := ChangedSet(
		ctx,
		i.cfg.VaultPath,
		base,
		[]string{i.cfg.TasksDir, i.cfg.GoalsDir, i.cfg.TopicsDir},
	)
	if err != nil {
		return 0, 0, err
	}
	parsed, failed := 0, 0
	for _, page := range pages {
		if i.applyChangedPage(ctx, store, page) {
			parsed++
		} else {
			failed++
		}
	}
	if failed > 0 {
		// Leaving the base where it was is what makes a failed read retry: the next
		// diff re-lists the same paths, and re-applying a page that did land is an
		// idempotent upsert. Advancing it here would drop the failed page until its
		// content changed again. The error is what keeps the caller from reading a
		// partial catch-up as a complete one.
		return len(pages), parsed, errors.Wrapf(
			ctx,
			ErrPartialRefresh,
			"%d of %d page(s) could not be applied; the base stays at %s so the next diff re-reads them",
			failed,
			len(pages),
			base,
		)
	}
	i.markRefreshed(head)
	glog.Infof(
		"refresh: %d changed, %d parsed, took=%s, source=diff",
		len(pages),
		parsed,
		time.Since(start).Round(time.Millisecond),
	)
	return len(pages), parsed, nil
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
) bool {
	path := filepath.Join(i.cfg.VaultPath, page.dir, page.name+".md")
	if _, err := os.Stat(path); err != nil {
		if !os.IsNotExist(err) {
			glog.Warningf("refresh: stat %q failed, leaving its row: %v", path, err)
			return false
		}
		i.removeChangedPage(page)
		return true
	}
	read, err := store.ReadPage(ctx, i.cfg.VaultPath, page.dir, page.name)
	if err != nil {
		glog.Warningf(
			"refresh: reading %q failed, leaving its row for the next tick: %v",
			path,
			err,
		)
		return false
	}
	switch page.dir {
	case i.cfg.GoalsDir:
		i.UpsertGoal(ctx, read)
	case i.cfg.TopicsDir:
		i.UpsertTopic(ctx, read)
	default:
		// A rename's create can arrive before its delete; drop the moved-from row
		// first so a consumer keyed by identifier sees the delete first.
		i.RemoveTaskMovedFrom(read)
		i.UpsertTask(ctx, read)
	}
	return true
}

// removeChangedPage drops the row of a page that no longer exists on disk. The
// removers key on the VAULT-RELATIVE path a row carries ("25 Tasks/Alpha.md"), not
// on a filesystem path: passing the absolute one matched nothing, so a deleted page
// kept its row while the base advanced and no later diff re-listed it.
func (i *Index) removeChangedPage(page changedPage) {
	relPath := filepath.Join(page.dir, page.name+".md")
	switch page.dir {
	case i.cfg.GoalsDir:
		i.RemoveGoal(relPath)
		i.ClearInvalidGoal(page.name)
	case i.cfg.TopicsDir:
		i.RemoveTopic(relPath)
	default:
		i.RemoveTask(relPath)
		i.ClearInvalidTask(page.name)
	}
}
