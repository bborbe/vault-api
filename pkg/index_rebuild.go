// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	stderrors "errors"
	"time"

	"github.com/bborbe/errors"
	"github.com/bborbe/vault/pkg/storage"
	"github.com/golang/glog"
)

// maxAdoptAttempts bounds how often one rebuild catches up again because a write
// landed on the served index during the catch-up. A catch-up reads only the pages
// that changed since the rebuild's commit, so a retry is cheap; the rebuild itself
// is not repeated.
const maxAdoptAttempts = 10

// StaleBuild names the build whose persisted rows this index serves, and is empty
// when the rows are this build's own.
func (i *Index) StaleBuild() string {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.staleBuild
}

// RebuildStale replaces rows another build wrote with a full build's, while the
// index keeps serving them. It is a no-op on an index whose rows are this build's.
//
// The build runs on a separate index rather than through Build. Build holds the
// build lock for as long as it reads, which on a large vault is minutes, and every
// refresh tick and fresh read would wait behind it; and it abandons its result when
// any write commits meanwhile, which over minutes is nearly certain. The
// replacement is instead caught up from git once it is complete and swapped in,
// so the served index stays current throughout and only the catch-up is locked.
//
// On an error the served rows are untouched and still stale.
func (i *Index) RebuildStale(ctx context.Context, store storage.PageStorage) error {
	stale := i.StaleBuild()
	if stale == "" {
		return nil
	}
	start := time.Now()
	glog.Infof("index rebuild started for %s: rows are from build %q", i.cfg.VaultName, stale)

	replacement := NewIndex(i.cfg, NewNoopMetrics())
	if err := replacement.Build(ctx, store); err != nil {
		return errors.Wrapf(ctx, err, "build replacement index")
	}
	if !replacement.Built() {
		return errors.Errorf(ctx, "replacement index build was abandoned")
	}
	// The first catch-up covers everything committed during the build and needs no
	// lock; the ones below cover only what landed since.
	if err := replacement.catchUp(ctx, store); err != nil {
		return err
	}
	outcome, err := retryAdopt(ctx, func() (adoptOutcome, error) {
		return i.catchUpAndAdopt(ctx, store, replacement)
	})
	if err != nil {
		return err
	}
	if outcome == adoptSuperseded {
		glog.Infof(
			"index rebuild discarded for %s: another full build already replaced the rows",
			i.cfg.VaultName,
		)
		return nil
	}
	glog.Infof(
		"index rebuild swapped in for %s, took=%s",
		i.cfg.VaultName,
		time.Since(start).Round(time.Millisecond),
	)
	return nil
}

// adoptOutcome is what one attempt to swap a replacement in came to.
type adoptOutcome int

const (
	// adoptRaced means a write reached the served index during the catch-up, so
	// the attempt has to be repeated.
	adoptRaced adoptOutcome = iota
	// adoptDone means the replacement is being served.
	adoptDone
	// adoptSuperseded means another full build replaced the stale rows first, so
	// the replacement is not needed.
	adoptSuperseded
)

// retryAdopt repeats attempt while it is raced, up to maxAdoptAttempts times. A
// replacement that is superseded ends it without an error on any attempt,
// including the last: the rows it was built to replace are gone.
func retryAdopt(
	ctx context.Context,
	attempt func() (adoptOutcome, error),
) (adoptOutcome, error) {
	for n := 0; n < maxAdoptAttempts; n++ {
		outcome, err := attempt()
		if err != nil || outcome != adoptRaced {
			return outcome, err
		}
		// After the attempt, so a rebuild that is no longer needed ends as
		// superseded rather than as a failure when the process is stopping.
		if err := ctx.Err(); err != nil {
			return adoptRaced, errors.Wrap(ctx, err, "swap in replacement index")
		}
	}
	return adoptRaced, errors.Errorf(
		ctx,
		"replacement index not swapped in: a write landed during each of %d catch-ups",
		maxAdoptAttempts,
	)
}

// catchUp applies the pages that changed since the index's commit. A page that
// could not be applied stays on the index's retry list, which adopt carries over,
// so a partial refresh is not a failure.
func (i *Index) catchUp(ctx context.Context, store storage.PageStorage) error {
	_, _, err := i.RefreshChangedNoFingerprint(ctx, store)
	if err != nil && !stderrors.Is(err, ErrPartialRefresh) {
		return errors.Wrapf(ctx, err, "catch up replacement index")
	}
	return nil
}

// catchUpAndAdopt brings the replacement up to the working tree and swaps it in,
// unless a write reached the served index in between: that write may have hit the
// disk after the catch-up read it, and swapping would take it back.
//
// The build lock keeps every other build and changed-set refresh out. API writes
// and the attached poll's page changes do not take it; the generation check
// catches both.
func (i *Index) catchUpAndAdopt(
	ctx context.Context,
	store storage.PageStorage,
	replacement *Index,
) (adoptOutcome, error) {
	i.buildMu.Lock()
	defer i.buildMu.Unlock()
	if i.StaleBuild() == "" {
		return adoptSuperseded, nil
	}
	generation := i.currentGeneration()
	if err := replacement.catchUp(ctx, store); err != nil {
		return adoptRaced, err
	}
	if !i.adopt(replacement, generation) {
		return adoptRaced, nil
	}
	return adoptDone, nil
}

// adopt moves the replacement's rows into this index if no write committed since
// generation, and announces what changed. The replacement must not be used
// afterwards: the two would share their maps.
func (i *Index) adopt(replacement *Index, generation uint64) bool {
	i.mu.Lock()
	if i.generation != generation {
		i.mu.Unlock()
		return false
	}
	previousTasks, previousGoals, previousTopics := i.tasks, i.goals, i.topics
	i.generation++
	i.publishes++
	i.tasks = replacement.tasks
	i.resetTaskChangesLocked()
	i.taskByID = replacement.taskByID
	i.taskSets = replacement.taskSets
	i.invalidTasks = replacement.invalidTasks
	i.taskWarnings = replacement.taskWarnings
	i.goals = replacement.goals
	i.goalByID = replacement.goalByID
	i.invalidGoals = replacement.invalidGoals
	i.goalWarnings = replacement.goalWarnings
	i.topics = replacement.topics
	i.topicByID = replacement.topicByID
	i.invalidTopics = replacement.invalidTopics
	i.topicWarnings = replacement.topicWarnings
	i.refreshSeen = replacement.refreshSeen
	i.refreshStat = replacement.refreshStat
	i.refreshFailed = replacement.refreshFailed
	i.publishedFromExport = replacement.publishedFromExport
	i.publishedFromFallback = replacement.publishedFromFallback
	i.exportErr = replacement.exportErr
	i.exportHead = replacement.exportHead
	i.appliedFingerprint = Fingerprint{}
	i.appliedFingerprintAt = time.Time{}
	i.appliedFingerprintSet = false
	i.verifiedAt = replacement.verifiedAt
	i.builtAt = replacement.builtAt
	i.head = replacement.head
	i.indexedHead = replacement.indexedHead
	i.setArchiveLocked(replacement.archiveByPath)
	i.archiveState = replacement.archiveState
	i.built = true
	i.buildFailed = false
	i.staleBuild = ""
	tasks, goals, topics := i.tasks, i.goals, i.topics
	archiveUnreadable := len(i.archiveUnreadableList)
	archiveNonTerminal := len(i.archiveNonTerminalList)
	i.mu.Unlock()

	i.metrics.SetOpenTasks(openTasksByState(tasks))
	i.metrics.SetArchiveUnreadablePages(archiveUnreadable)
	i.metrics.SetArchiveNonterminalPages(archiveNonTerminal)
	i.publishRebuildDelta(rebuildDeltaEvents(
		previousTasks, tasks, previousGoals, goals, previousTopics, topics,
	))
	return true
}
