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
	items, warnings, age := i.QueryTasks(filter)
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
		// published build advances the publish counter, so require that AND a
		// still-current HEAD: an abandonment (a write committed while it read, or
		// the tree moved) leaves the previous set in place, and headIsCurrent alone
		// cannot tell them apart — a generation bump that does not move HEAD leaves
		// head current over the stale set, which is the divergence fresh=1 exists
		// to refuse.
		if i.publishCount() != before && i.headIsCurrent() {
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
