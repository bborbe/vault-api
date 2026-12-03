// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"

	"github.com/bborbe/errors"
	"github.com/bborbe/vault-cli/pkg/storage"
)

// RebuildFresh rebuilds the index from the live working tree and returns only
// after a build published against a HEAD that is still current. It exists for a
// caller that must not read a divergent cached set: the cached index can serve
// the right number of tasks with the wrong membership while its head reads
// current — a build that read a tree state the working copy no longer holds —
// and only a read of the tree now reflects what is on disk.
//
// A build abandoned because the tree moved during its read leaves the head
// behind, so the loop retries. The retry is bounded: a tree under constant
// commit cannot spin a query forever, and the caller then gets an error rather
// than a stale set.
func (i *Index) RebuildFresh(ctx context.Context, store storage.PageStorage) error {
	i.freshMu.Lock()
	defer i.freshMu.Unlock()
	var lastErr error
	for attempt := 0; attempt < 6; attempt++ {
		if err := i.Build(ctx, store); err != nil {
			lastErr = err
			continue
		}
		if i.headIsCurrent() {
			return nil
		}
	}
	if lastErr != nil {
		return errors.Wrap(ctx, lastErr, "rebuild index from the working tree")
	}
	return errors.Errorf(ctx, "index did not build against a stable HEAD after retries")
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
