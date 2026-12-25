// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"

	"github.com/bborbe/errors"
	"github.com/bborbe/vault-cli/pkg/storage"
)

// maxFreshAttempts bounds the rebuild retries: a tree under constant commit
// cannot spin a query forever, and the caller then gets an error rather than a
// stale set.
const maxFreshAttempts = 6

// RebuildFresh rebuilds the index from the live working tree and returns only
// after a build published against a HEAD that is still current. It exists for a
// caller that must not read a divergent cached set: the cached index can serve
// the right number of tasks with the wrong membership while its head reads
// current — a build that read a tree state the working copy no longer holds —
// and only a read of the tree now reflects what is on disk.
//
// It serializes with every other build on buildMu, so no refresh-loop build can
// overlap it or publish a set between this call's publish and its return. It
// deliberately does NOT reuse a prior publish to save work: a published set can
// describe a tree state the working copy no longer holds under an unchanged HEAD
// (a plain file write moves content without moving HEAD, and a build that read
// before the write publishes the old content over it) — the exact divergence
// fresh=1 exists to refuse. Each fresh rebuild must therefore read the tree
// itself. A caller that must answer from the set this call published uses
// RebuildFreshQuery instead, which keeps the lock across the query as well.
func (i *Index) RebuildFresh(ctx context.Context, store storage.PageStorage) error {
	i.buildMu.Lock()
	defer i.buildMu.Unlock()
	return i.rebuildFreshLocked(ctx, store)
}

// RebuildFreshQuery rebuilds from the working tree and runs filter against the
// set that build published, all under the build lock. Without that lock a
// refresh loop's build could publish a different set between the rebuild and the
// query and the caller would answer from it while believing it read a fresh one.
func (i *Index) RebuildFreshQuery(
	ctx context.Context,
	store storage.PageStorage,
	filter TaskFilter,
) ([]TaskItem, int, int64, error) {
	i.buildMu.Lock()
	defer i.buildMu.Unlock()
	if err := i.rebuildFreshLocked(ctx, store); err != nil {
		return nil, 0, 0, err
	}
	items, warnings, age, ok := i.queryTasksChecked(ctx, filter)
	if !ok && ctx.Err() != nil {
		return nil, 0, 0, errors.Wrap(ctx, ctx.Err(), "fresh task read interrupted")
	}
	// An archive gap is named in the list answer's excluded rows; the live rows
	// stay served and the list never answers 503 because of the archive (spec 003
	// Desired Behavior 4). Only a real freshness failure returns an error here.
	return items, warnings, age, nil
}

// rebuildFreshLocked retries buildLocked until one of its builds published. The
// build lock must already be held, so every publish counted here is this call's
// own: a concurrent build cannot advance the counter and be mistaken for it.
func (i *Index) rebuildFreshLocked(ctx context.Context, store storage.PageStorage) error {
	var lastErr error
	for attempt := 0; attempt < maxFreshAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return errors.Wrap(ctx, err, "rebuild index from the working tree")
		}
		before := i.publishCount()
		if err := i.buildLocked(ctx, store); err != nil {
			lastErr = err
			continue
		}
		// Build returns nil both when it published and when it abandoned. Only a
		// published build advances the publish counter, so require that AND either a
		// still-current HEAD or a set read from an export. An abandonment (a write
		// committed while it read, or the tree moved over a live-tree read) leaves the
		// previous set in place, and headIsCurrent alone cannot tell them apart — a
		// generation bump that does not move HEAD leaves head current over the stale
		// set, which is the divergence fresh=1 exists to refuse.
		//
		// An export-backed publish is accepted even when the tree moved: the export is
		// the content of the head it names, so the set is consistent and at most one
		// commit behind. Refusing it is what turned git-ai-sync's ~40 s commit cadence
		// into `503 index_not_fresh` and failed the 2026-12-03 17:15Z ownership run.
		//
		// A live-tree publish is accepted when the export failed: the commit carries no
		// page content to read, so the live tree is the only set there is, and refusing
		// it would keep every fresh read at 503 while commits keep moving HEAD.
		if i.publishCount() != before &&
			(i.headIsCurrent() || i.lastPublishFromExport() || i.lastPublishFromFallback()) {
			return nil
		}
	}
	if lastErr != nil {
		return errors.Wrap(ctx, lastErr, "rebuild index from the working tree")
	}
	return errors.Errorf(ctx, "index did not build against a stable HEAD after retries")
}

// publishCount reads the count of builds that swapped their set in, under the
// lock so it is safe to compare across a Build that ran outside it.
func (i *Index) publishCount() uint64 {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.publishes
}

// lastPublishFromExport reports whether the last published set came from an
// immutable export of its head. Such a set is consistent for that head, so it is
// a valid answer even when the tree has since moved.
func (i *Index) lastPublishFromExport() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.publishedFromExport
}

// lastPublishFromFallback reports whether the last published set was read from
// the live working tree because the snapshot export of HEAD failed. The export
// is what pins a set to a commit, so when it fails the live tree is the only
// content there is; accepting the publish keeps a deterministic export failure
// from turning every fresh read into a 503 while commits keep landing.
func (i *Index) lastPublishFromFallback() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.publishedFromFallback
}

// headIsCurrent reports whether the last successful build's HEAD still matches
// the working tree. A false result means the build was abandoned or the tree
// moved after it published, so a fresh rebuild is still needed. A vault with no
// resolvable HEAD (not a git tree, or the ref is unreadable) cannot move under a
// build, so a successful build there is current by definition.
func (i *Index) headIsCurrent() bool {
	i.mu.RLock()
	built := i.built
	head := i.head
	i.mu.RUnlock()
	if !built {
		return false
	}
	current := ResolveHead(i.cfg.VaultPath)
	if head == "" && current == "" {
		return true
	}
	return head == current
}
