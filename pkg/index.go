// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bborbe/errors"
	"github.com/bborbe/run"
	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/domain"
	pageindex "github.com/bborbe/vault-cli/pkg/index"
	"github.com/bborbe/vault-cli/pkg/storage"
	"github.com/golang/glog"

	"github.com/bborbe/vault-api/pkg/gitrest"
	"github.com/bborbe/vault-api/pkg/stream"
)

// Config locates the vault working tree and the directories the index reads.
type Config struct {
	VaultPath string
	VaultName string
	TasksDir  string
	GoalsDir  string
	// TopicsDir is the directory the topic pages live in. Empty disables topic
	// indexing, which is what a caller that only serves tasks and goals wants.
	TopicsDir string
	// ObjectivesDir is the directory the objective pages live in. Empty disables
	// the objectives read route, which is what a caller that serves no objectives
	// should not mount a read surface for.
	ObjectivesDir string
	// DecisionsDir is the directory the decision record pages live in. Empty
	// disables the decisions route: a caller that serves no decision records
	// should not mount a read surface for a directory it does not have.
	DecisionsDir string
	// DailyDir is the directory the daily notes live in. Empty disables the
	// daily-note write route, which is what a caller that serves no daily notes
	// wants: the route writes a page the index never reads, so mounting it where
	// the directory is unset would write outside the vault's own layout.
	DailyDir string
	// StaleAfter is how long either freshness signal may go unrefreshed before
	// Readiness stops reporting ready: the index's own verification, and the
	// working tree's last fetch from its remote. Zero disables the rule, which is
	// what a caller serving a tree nothing fetches (a plain clone) wants.
	StaleAfter time.Duration
	// LockEnabled, when true, projects the five lock fields onto task rows and
	// serves them from the live-lock list accessor; false projects nothing.
	LockEnabled bool
}

// TaskFilter narrows a task list. Empty fields are ignored; a query with no
// fields returns every indexed task.
type TaskFilter struct {
	Assignee string
	// Vault keeps only tasks from the named vault. In multi-vault mode a row's
	// vault is what tells the board which source it came from, and a view scoped
	// to one vault should not pay for the other vaults' rows.
	Vault string
	// Statuses is a set: a task matches when its status is any one of them, with
	// the same union semantics as TaskTypes. A caller asking for two statuses wants
	// both populations, while the other filters still narrow by intersection.
	Statuses []string
	// Phases is a set, with the same union semantics as Statuses.
	Phases  []string
	Goal    string
	Cluster string
	// TaskTypes is a set: a task matches when its type is any one of them, so a
	// caller whose population spans several types asks once instead of issuing a
	// query per type. A single-value filter is the one-element case.
	//
	// Two consequences a caller should know. An empty slice means "unset" like
	// every other field here, but a slice holding one empty string means "match
	// nothing" — build it from parsed input rather than from an optional field.
	// And a value that resolves to no task is silently absorbed when another value
	// matches: {a, typo} returns the a-tasks rather than nothing. That tolerance is
	// deliberate, because a type with no pages yet is legitimate, but a dedup
	// caller must not rely on the result being complete — it is the caller's own
	// set that a dropped type would silently shrink.
	TaskTypes []string
	ShortID   string
	// UpdatedSince keeps only tasks whose page was modified at or after it. It is
	// a pointer so "no bound" and "modified at the zero instant" stay distinct.
	UpdatedSince *time.Time
	// Flag, when non-nil, keeps only tasks whose frontmatter flag equals it. A
	// pointer because "unset" and "flag: false" are different queries.
	Flag *bool
	// Running, when non-nil, keeps only tasks whose frontmatter running equals it.
	// A pointer for the same reason as Flag.
	//
	// It exists so a consumer that wants the few rows carrying `running: true` can
	// ask for them instead of listing every task and discarding the rest. The
	// flagged tick read the whole vault for exactly this set before the filter
	// existed, and paid the full decode for rows it dropped.
	Running *bool
	// DueNow keeps only tasks due at Now: defer_date absent (nothing postpones it)
	// or defer_date at or before Now. Now must be set when DueNow is true.
	DueNow bool
	// Now is the instant DueNow measures against. It is injected rather than read
	// from the wall clock so a test can pin the boundary.
	Now time.Time
}

// Index is the in-memory view of the vault. It is rebuilt at startup and again
// whenever the working tree's HEAD changes, so list queries are map lookups
// rather than per-file reads.
type Index struct {
	cfg     Config
	metrics Metrics

	mu            sync.RWMutex
	tasks         []TaskItem
	goals         []GoalItem
	topics        []TopicItem
	taskByID      map[string]int
	goalByID      map[string]int
	topicByID     map[string]int
	invalidTasks  map[string]string
	invalidGoals  map[string]string
	invalidTopics map[string]string
	// configuredVaults is every vault vault-cli's config declares, projected
	// once at startup so GET /api/v1/vaults serves it without a config read or a
	// subprocess per request. vaultsConfigured distinguishes "not loaded" from
	// "configured with no vaults": the first must answer an error, the second an
	// empty list.
	configuredVaults []VaultInfo
	vaultsConfigured bool
	taskSets         taskSets
	taskWarnings     int
	goalWarnings     int
	topicWarnings    int
	// archiveState, archiveByID, archiveUnreadable and archiveNonTerminal are
	// the archive lookup table and its counts, published alongside the task rows.
	// They are plain data so a later snapshot can persist them. Guarded by mu.
	archiveState       ArchiveState
	archiveByID        map[string]int
	archiveUnreadable  int
	archiveNonTerminal int
	// archiveByPath is the archive source table (one entry per page path);
	// archiveByID, archiveEntries, archiveUnreadableList and
	// archiveNonTerminalList are derived from it once per archive change (never
	// per request). Guarded by mu.
	archiveByPath          map[string]ArchiveEntry
	archiveEntries         []ArchiveEntry
	archiveUnreadableList  []ArchiveEntry
	archiveNonTerminalList []ArchiveEntry
	// verifiedAt is when the index was last confirmed to match the working tree:
	// set by a successful Build, and advanced by Verify on every refresh tick that
	// finds the HEAD unmoved. It is the index's staleness clock, so a loop that
	// stopped running shows up as a growing age rather than a frozen one.
	verifiedAt time.Time
	// builtAt is when the published rows were built (set by a build and by a
	// snapshot restore, never advanced by Verify). Git-exported archived pages
	// stamp updated_at from it so the value does not drift on every verify tick.
	builtAt time.Time
	// archiveScanAttempt is when an ordinary refresh last retried the archive
	// scan while the archive was not ready, so a permanently broken archive does
	// not cost a scan on every tick. Guarded by mu.
	archiveScanAttempt time.Time
	// Archive gap state is derived, never authoritative: archiveGaps probes the
	// archived non-terminal pages once per archiveGeneration (bumped by
	// setArchiveLocked) and caches the failed paths, their signature
	// (archiveGapKey) and the gap rows (archiveGapExcluded). Only a completed
	// probe may update the cache — a cancelled pass leaves the recorded gap
	// unchanged — and a signature change bumps archiveGapVersion, a list-cache
	// version separate from generation, so a read can never abort an in-flight
	// build. The list cache keys each part on generation plus gap version, so a
	// cached part is rebuilt when a gap appears or clears. Guarded by mu.
	archiveGeneration       uint64
	archiveGapVersion       uint64
	archiveGapKey           string
	archiveGapForGeneration uint64
	archiveGapReady         bool
	archiveGapExcluded      []ExcludedPage
	// built records whether the index is confirmed current: set by a successful
	// Build or a changed-set refresh, cleared by a failed one. A failed rebuild
	// leaves the previous data in place and clears this, so the read path keeps
	// serving while Readiness reports the index unusable.
	built bool
	// buildFailed records that the last build failed, so Readiness can tell a
	// vault that is still being indexed for the first time (not built, nothing
	// failed) from one that cannot be read. Cleared wherever built is set.
	buildFailed bool
	// staleBuild names the build whose persisted rows this index is serving, and
	// is empty once the rows are this build's own. Rows with the same layout can
	// still have been computed by older code, so they are served only until
	// RebuildStale replaces them, and never exported meanwhile. Guarded by mu.
	staleBuild string
	// scanUnavailable records that the last page scan failed with a permission
	// error. A scan that cannot read the tree leaves the last-good index in place
	// (built stays true), so without this flag Readiness().UnavailableVaults names
	// nothing and a consumer serves the frozen index as if it were current.
	scanUnavailable bool
	// exportErr and exportHead name the last snapshot export failure and the
	// commit it tried, cleared by the next build that exports successfully. A
	// build that falls back to the live working tree publishes even when the tree
	// moves while it reads (see publishIfUnmoved), so without these /readiness
	// would show a healthy index while every build read the live tree.
	exportErr  string
	exportHead string
	head       string
	// indexedHead is the commit the index CONTENT corresponds to: the head a
	// successful Build published, or the head a changed-set refresh caught up to.
	// The periodic path diffs from it, so it advances only when the pages it names
	// have actually been read — never on an abandoned build. Empty means no build
	// has published yet, which is what forces the startup full build.
	indexedHead string
	// refreshSeen is the set of pages the last changed-set refresh applied from the
	// WORKING TREE. The next refresh diffs it against the new set: a page that is no
	// longer listed is a ghost — deleted before it was ever committed, or reverted to
	// the committed content — and neither `git diff <base>` nor `ls-files --others`
	// will ever name it again, so it is re-read (or removed) once, explicitly.
	// Guarded by mu, because PendingRefresh reads it from the periodic loop.
	refreshSeen map[changedPage]struct{}
	// refreshStat is the size and modification time each page carried when the
	// changed-set refresh last applied it. The diff names every DIRTY file on
	// every tick until something commits it, so the same pages are re-listed over
	// and over; without this map each of those ticks re-reads and re-parses
	// identical bytes. Measured 2026-12-12: ~108 unchanged dirty pages re-parsed
	// per tick, 15–35 s a tick, while the index was already current.
	// Guarded by mu.
	refreshStat map[changedPage]PageFileState
	// refreshFailed is how many pages the last refresh could not apply. The base
	// advances past them anyway, so the retry is what keeps them from being lost;
	// PendingRefresh exposes the count to the periodic loop, which would otherwise
	// see an unmoved HEAD and never call the refresh again. The failed pages
	// themselves need no separate set: they are in refreshSeen, and a page that
	// dropped out of the diff is re-read as a ghost next tick.
	// Guarded by mu, because PendingRefresh reads it from the periodic loop.
	refreshFailed int
	// appliedFingerprint is the page-directory fingerprint the last successful
	// changed-set refresh started from, and appliedFingerprintSet records that one
	// has been recorded. A tick whose current fingerprint equals it has nothing to
	// read even when HEAD has moved: a git-ai-sync commit re-lists pages the index
	// already holds, so a HEAD move alone must not force a diff. Guarded by mu.
	appliedFingerprint    Fingerprint
	appliedFingerprintAt  time.Time
	appliedFingerprintSet bool
	// clock is the time source the fingerprint expiry reads; injected so tests
	// can drive idleFingerprintBackstop without sleeping.
	clock libtime.CurrentDateTime
	// generation counts every commit to the index — a Build swap and an UpsertTask
	// alike. A Build reads the tree outside the lock, so it captures this before
	// reading and refuses its own swap if a write committed in between; without it
	// a slow rebuild would silently undo a create that landed while it was reading.
	generation uint64
	// publishes counts builds that actually swapped their set in. Build returns nil
	// both when it published and when it abandoned (a write committed while it read,
	// or the tree moved), so this counter is the only signal that separates them:
	// an abandonment leaves the previous set in place, and a generation bump that
	// does not move HEAD leaves head current over a stale set — exactly the case
	// RebuildFresh exists to refuse.
	publishes uint64
	// publishedFromExport records that the last published set was read from an
	// immutable export of the head it names, rather than from the live working tree.
	// Such a set is consistent for that head even if the tree has since moved, so a
	// fresh read can answer from it instead of retrying into a 503 while commits keep
	// landing. Guarded by mu.
	publishedFromExport bool
	// publishedFromFallback records that the last published set was read from the
	// live working tree because the snapshot export of HEAD failed, and was
	// published even though the tree moved while it read. The export is what pins
	// a set to a commit, so when it fails the live tree is the only content there
	// is; a fresh read can answer from that set instead of retrying into a 503
	// while commits keep landing. Guarded by mu.
	publishedFromFallback bool
	// buildMu serializes every Build — the refresh loop's, the startup build's and
	// RebuildFresh's alike. Without it two builds can overlap: one that read the
	// tree before a fresh rebuild can publish its set after that rebuild returned,
	// and the fresh caller then answers from the older set while believing it asked
	// for a fresh one. One lock held across each build's read and swap makes "the
	// set this call published" well-defined.
	buildMu sync.Mutex
	// attached are secondary vaults whose rows the list queries merge with this
	// index's own. A lookup by id serves a read; a WRITE names its vault and is
	// resolved by GetAttachedTaskInVault, because an id alone is ambiguous when
	// two vaults hold the same identifier.
	attached []*Index
	// attachedWriters holds one writer per attached vault, keyed by vault name,
	// installed once at startup by SetAttachedWriters. It is empty on an instance
	// that cannot reach another vault's repository (the git-rest deployment), and
	// a write naming an attached vault is then refused rather than redirected into
	// the primary's tree.
	attachedWriters map[string]gitrest.Client
	// sink receives one event per committed row change. It is nil until
	// SetChangeSink is called, which keeps every test and every attached index
	// that does not serve a stream free of it.
	sink stream.Sink
	// writeHealth reports whether the git-rest write/claim path is currently
	// stalled. It is nil on an instance with no git-rest write path (local mode,
	// tests), in which case Readiness ignores it.
	writeHealth *gitrest.Health
}

// SetWriteHealth installs the git-rest write-path health signal Readiness
// reports. It is called once at startup, before the readiness probe is served.
func (i *Index) SetWriteHealth(health *gitrest.Health) {
	i.mu.Lock()
	i.writeHealth = health
	i.mu.Unlock()
}

// SetConfiguredVaults records the vault list GET /api/v1/vaults serves. It is
// set once at startup from vault-cli's config; an empty slice is a real answer.
func (i *Index) SetConfiguredVaults(vaults []VaultInfo) {
	i.mu.Lock()
	i.configuredVaults = vaults
	i.vaultsConfigured = true
	i.mu.Unlock()
}

// ConfiguredVaults returns the configured vault list and whether it was ever
// set. A caller that gets false must answer an error, never an empty list: an
// empty answer would tell a consumer that no vault is configured.
func (i *Index) ConfiguredVaults() ([]VaultInfo, bool) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.configuredVaults, i.vaultsConfigured
}

// SetAttachedWriters installs the writer for each attached vault. It is called
// once at startup, before the first write.
func (i *Index) SetAttachedWriters(writers map[string]gitrest.Client) {
	i.mu.Lock()
	i.attachedWriters = writers
	i.mu.Unlock()
}

// AttachedWriter returns the writer for one attached vault, and whether this
// instance has one. The primary vault's writer is not here: the handler holds it
// directly, because it exists in every deployment.
//
// The lookup is case-insensitive, on the same terms as GetAttachedTaskInVault:
// the map is keyed by the configured name, while a caller may send the
// title-cased spelling its own config derived.
func (i *Index) AttachedWriter(vault string) (gitrest.Client, bool) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	if writer, ok := i.attachedWriters[vault]; ok {
		return writer, true
	}
	for name, writer := range i.attachedWriters {
		if strings.EqualFold(name, vault) {
			return writer, true
		}
	}
	return nil, false
}

// SetChangeSink installs the destination for row-change events. It is called once
// at startup, before the first write or watch tick.
func (i *Index) SetChangeSink(sink stream.Sink) {
	i.mu.Lock()
	i.sink = sink
	i.mu.Unlock()
}

// publishChange announces one committed row change. It is called after the index
// lock is released, never under it: a subscriber that blocks on its own channel
// must not hold the index's lock. A nil sink is a no-op.
func (i *Index) publishChange(ev stream.Event) {
	i.mu.RLock()
	sink := i.sink
	i.mu.RUnlock()
	if sink == nil {
		return
	}
	ev.Vault = i.cfg.VaultName
	sink.Publish(ev)
}

// Publishes reports how many builds have swapped their row set in. A caller that
// starts a rebuild compares it before and after to tell a published build from an
// abandoned one: Build returns nil for both.
func (i *Index) Publishes() uint64 {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.publishes
}

// PublishResync tells every consumer to discard its model and reload. The caller
// uses it when it knows a change will never be announced as a row event — a
// watcher buffer overflow drops the event before the index ever sees it — so the
// consumer reloads instead of silently keeping a stale row.
func (i *Index) PublishResync() {
	i.publishChange(stream.Event{Resync: true})
}

// currentGeneration reads the commit counter under the lock.
func (i *Index) currentGeneration() uint64 {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.generation
}

// ListVersion identifies the row set the list queries serve across this index
// and every attached vault. Two versions are equal only when every served vault's
// index holds the same generation, so a cache keyed on it cannot serve rows an
// index change has superseded. It deliberately leaves out the age clock: Verify
// advances verifiedAt without changing a row.
type ListVersion struct {
	generations []uint64
}

// Equal reports whether two versions name the same row set.
func (v ListVersion) Equal(other ListVersion) bool {
	return slices.Equal(v.generations, other.generations)
}

// Generation returns the single generation of a per-index ListVersion (one
// built with NewListVersion(generation)), and whether the version carries
// exactly one. A version spanning several indexes reports false.
func (v ListVersion) Generation() (uint64, bool) {
	if len(v.generations) != 1 {
		return 0, false
	}
	return v.generations[0], true
}

// NewListVersion builds a version from the given generations, primary first.
// A per-index cache entry (TaskPart) carries its own single generation so a
// change in one vault invalidates only that vault's part.
func NewListVersion(generations ...uint64) ListVersion {
	return ListVersion{generations: generations}
}

// ListVersion snapshots the generation of this index and every attached vault,
// primary first. It reads the attached list under this index's read lock, on the
// same lock order as unservedAttached: this index first, then each attached.
func (i *Index) ListVersion() ListVersion {
	i.mu.RLock()
	defer i.mu.RUnlock()
	generations := make([]uint64, 0, len(i.attached)+1)
	generations = append(generations, i.generation)
	for _, extra := range i.attached {
		generations = append(generations, extra.currentGeneration())
	}
	return ListVersion{generations: generations}
}

// ListAgeSeconds reports the index age the list queries serve: the largest age
// across this index and every attached vault. A cached list response reads it
// fresh so index_age_seconds keeps advancing while the rows stand still.
func (i *Index) ListAgeSeconds() int64 {
	i.mu.RLock()
	defer i.mu.RUnlock()
	age := ageSeconds(i.verifiedAt)
	for _, extra := range i.attached {
		extra.mu.RLock()
		age = max(age, ageSeconds(extra.verifiedAt))
		extra.mu.RUnlock()
	}
	return age
}

type indexSet map[string]map[int]struct{}

func (s indexSet) add(key string, idx int) {
	if key == "" {
		return
	}
	m, ok := s[key]
	if !ok {
		m = make(map[int]struct{})
		s[key] = m
	}
	m[idx] = struct{}{}
}

// remove drops idx from key's set and deletes the key's set once it is empty,
// so a replaced task's old filter value leaves no empty map behind.
func (s indexSet) remove(key string, idx int) {
	if key == "" {
		return
	}
	m, ok := s[key]
	if !ok {
		return
	}
	delete(m, idx)
	if len(m) == 0 {
		delete(s, key)
	}
}

type taskSets struct {
	assignee indexSet
	status   indexSet
	phase    indexSet
	cluster  indexSet
	goal     indexSet
	taskType indexSet
	shortID  indexSet
	vault    indexSet
}

func newTaskSets() taskSets {
	return taskSets{
		assignee: indexSet{},
		status:   indexSet{},
		phase:    indexSet{},
		cluster:  indexSet{},
		goal:     indexSet{},
		taskType: indexSet{},
		shortID:  indexSet{},
		vault:    indexSet{},
	}
}

// NewIndex creates an empty index. Build populates it and refreshes the
// open-task gauge.
func NewIndex(cfg Config, metrics Metrics) *Index {
	return &Index{
		cfg:           cfg,
		metrics:       metrics,
		tasks:         make([]TaskItem, 0),
		goals:         make([]GoalItem, 0),
		taskByID:      map[string]int{},
		goalByID:      map[string]int{},
		topicByID:     map[string]int{},
		invalidTasks:  map[string]string{},
		invalidGoals:  map[string]string{},
		invalidTopics: map[string]string{},
		taskSets:      newTaskSets(),
		refreshStat:   map[changedPage]PageFileState{},
		clock:         libtime.NewCurrentDateTime(),
		archiveState:  ArchiveNotLoaded,
		archiveByPath: map[string]ArchiveEntry{},
		archiveByID:   map[string]int{},
	}
}

// SetClock replaces the clock the fingerprint expiry reads. Tests use it to
// drive idleFingerprintBackstop deterministically; production keeps the
// constructor's real clock.
func (i *Index) SetClock(clock libtime.CurrentDateTime) {
	i.mu.Lock()
	i.clock = clock
	i.mu.Unlock()
}

// Build reads every task and goal page and replaces the index atomically. A
// page whose frontmatter does not parse, or whose status/phase is present but
// not a known value, is excluded and counted in Warnings — never coerced.
//
// A failed build leaves the previous index in place but marks it unbuilt, so the
// read path keeps serving the last good data while Readiness reports the failure.
// Before that mark existed a pod that had built once answered ready forever, and
// handleReadiness's 503 branch was unreachable.
//
// A build whose reads straddle a commit is abandoned rather than published: the
// pages would be a mix of two commits, and stamping the newer head over them
// would make the HEAD-gated refresh loop treat the mix as current and never
// rebuild it. Abandoning leaves the head behind the tree, so the loop retries.
func (i *Index) Build(ctx context.Context, store storage.PageStorage) error {
	i.buildMu.Lock()
	defer i.buildMu.Unlock()
	return i.buildLocked(ctx, store)
}

// buildLocked is Build with the build lock already held. Callers that must keep
// the published set stable past the build itself (RebuildFreshQuery) call this
// so no other build can swap a different set in before they read it.
func (i *Index) buildLocked(ctx context.Context, store storage.PageStorage) error {
	snap, err := i.snapshotBeforeReads(ctx)
	if snap.cleanup != nil {
		defer snap.cleanup()
	}
	if err != nil {
		return err
	}
	pages := newBuildPageIndex(store)
	archiveSourceHead := ""
	if snap.fromExport {
		archiveSourceHead = snap.head
	}
	result, err := i.readPages(ctx, pages, snap.root, snap.taskPages, archiveSourceHead)
	// The exported task bodies are held only for the read; dropping the set here
	// makes the bulk of the export reclaimable as soon as the build finishes.
	snap.taskPages = nil
	if err != nil {
		return err
	}
	if !i.pageSetStable(snap.root, snap.before) {
		return nil
	}
	if !i.publishIfUnmoved(snap, result) {
		return nil
	}

	// Published after the swap so a scrape never sees the new counts against
	// the old index.
	i.metrics.SetOpenTasks(openTasksByState(result.tasks))
	i.metrics.SetArchiveUnreadablePages(result.archiveUnreadable)
	i.metrics.SetArchiveNonterminalPages(result.archiveNonTerminal)
	return nil
}

// buildSnapshot is everything a build must compare against after its reads: the
// index generation, the tree HEAD, the root the pages are read from, the page
// set's identity, and whether that root is an export of HEAD.
type buildSnapshot struct {
	generation uint64
	head       string
	root       string
	before     treeState
	fromExport bool
	cleanup    func()
	// taskPages holds the task pages read from the export stream into memory.
	// nil when the build reads the live working tree, where the task pages are
	// read from disk through the page index.
	taskPages *taskPageSet
	// exportFailure is set when this build could not export HEAD and is reading
	// the live working tree instead. It is the reason a build that then gets
	// abandoned never publishes, so it is carried past the build.
	exportFailure *exportFailure
}

// recordExportFailure stores, or clears, the last export failure so /readiness
// can report it. Clearing on success is deliberate: the field answers "is the
// export failing now", and a stale value would keep reporting an outage that a
// retry already recovered from.
func (i *Index) recordExportFailure(failure *exportFailure) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if failure == nil {
		i.exportErr = ""
		i.exportHead = ""
		return
	}
	i.exportErr = failure.err.Error()
	i.exportHead = failure.head
}

// snapshotBeforeReads captures the build's pre-read state. Everything here is
// taken BEFORE the reads because the reads run outside the lock and take seconds
// over a full vault.
//
//   - The generation catches a write committed mid-build: committing this build's
//     snapshot would overwrite that write's upsert with a view of the tree that
//     predates it, re-opening the 404 the upsert exists to close.
//   - The head catches a checkout landing mid-build: a snapshot can hold a mix of
//     two commits' pages, and stamping the post-read head over that mix publishes
//     a set that belongs to no commit.
//   - The root is the COMMITTED tree where possible, not the live working tree.
//     git-rest mutates the working tree in place and it can be persistently ahead
//     of, behind or mid-write against the ref: measured 2026-12-03,
//     `vault-api-personal` served a set that omitted 10 tasks present at its own
//     HEAD, and neither a HEAD guard nor a page-set guard can correct a checkout
//     that is simply stale. Exporting HEAD makes the index a function of the
//     commit alone.
//   - The page set is the only content-level guard on the fallback path (no git,
//     or an export that failed), where the pages still come from the live tree and
//     `git merge --ff-only` can move files before it moves HEAD.
//
// The returned snapshot is always non-nil, so the caller can defer its cleanup
// before checking the error.
func (i *Index) snapshotBeforeReads(ctx context.Context) (*buildSnapshot, error) {
	snap := &buildSnapshot{
		generation: i.currentGeneration(),
		head:       ResolveHead(i.cfg.VaultPath),
	}
	root, exportFailure := i.buildRootFor(ctx, snap.head)
	snap.root = root.path
	snap.cleanup = root.cleanup
	snap.taskPages = root.taskPages
	snap.exportFailure = exportFailure
	snap.fromExport = snap.cleanup != nil
	// An export retry may have re-resolved HEAD and exported a newer commit; the
	// build's head, and the SourceHead every archive entry records, is the commit
	// that was actually exported, never the stale one resolved before the retry.
	if snap.fromExport && root.head != "" {
		snap.head = root.head
	}
	// Recorded before the reads so a build that is then abandoned still leaves
	// the reason on the index: the abandonment is the case where an operator
	// most needs to know the build read the live tree.
	i.recordExportFailure(snap.exportFailure)
	before, err := captureTreeState(snap.root, i.cfg.TasksDir, i.cfg.GoalsDir, i.cfg.TopicsDir)
	if err != nil {
		// The comparison is the only content-level guard there is; running a build
		// that cannot be checked would reintroduce exactly the mix it exists to stop.
		glog.Warningf("index build skipped: cannot capture the page set before reading: %v", err)
		i.markUnbuilt()
		return snap, err
	}
	snap.before = before
	return snap, nil
}

// buildResult is one build's read output, held until publishIfUnmoved swaps it in.
type buildResult struct {
	tasks         []TaskItem
	invalidTasks  map[string]string
	taskWarnings  int
	taskByID      map[string]int
	taskSets      taskSets
	goals         []GoalItem
	invalidGoals  map[string]string
	goalWarnings  int
	goalByID      map[string]int
	topics        []TopicItem
	topicWarnings int
	invalidTopics map[string]string
	topicByID     map[string]int

	archiveEntries     []ArchiveEntry
	archiveState       ArchiveState
	archiveUnreadable  int
	archiveNonTerminal int
}

// readPages reads the task, goal and topic pages under root into one result. A
// failed read marks the index unbuilt so Readiness reports it while the previous
// data keeps serving.
//
// The three directories are independent, so they build concurrently: tasks
// dominate a vault (15,926 of 16,433 pages in private-personal), but goals and
// topics no longer wait behind it. The first error cancels the other two builds.
// Each closure writes its own fields of result, so no lock is needed.
func (i *Index) readPages(
	ctx context.Context,
	pages pageindex.PageIndex,
	root string,
	taskPages *taskPageSet,
	archiveSourceHead string,
) (*buildResult, error) {
	result := &buildResult{}
	err := run.CancelOnFirstErrorWait(
		ctx,
		func(ctx context.Context) error {
			var err error
			result.tasks, result.invalidTasks, result.taskWarnings, result.taskByID, result.taskSets, err = i.buildTasks(
				ctx,
				pages,
				root,
				taskPages,
			)
			return err
		},
		func(ctx context.Context) error {
			var err error
			result.goals, result.invalidGoals, result.goalWarnings, result.goalByID, err = i.buildGoals(
				ctx,
				pages,
				root,
			)
			return err
		},
		func(ctx context.Context) error {
			var err error
			result.topics, result.invalidTopics, result.topicWarnings, result.topicByID, err = i.buildTopics(
				ctx,
				pages,
				root,
			)
			return err
		},
		func(ctx context.Context) error {
			entries, unreadable, err := i.scanArchive(ctx, root, archiveSourceHead)
			if err != nil {
				// An archive scan failure must not fail the build: the rest of the
				// index keeps serving, Readiness is unaffected, and a lookup that
				// misses the live rows fails closed because the state is unavailable.
				glog.Warningf("archive scan failed for vault %q: %v", i.cfg.VaultName, err)
				result.archiveState = ArchiveUnavailable
				result.archiveEntries = nil
				return nil
			}
			result.archiveEntries = entries
			result.archiveState = ArchiveReady
			result.archiveUnreadable = unreadable
			nonTerminal := 0
			for _, entry := range entries {
				if !entry.Unreadable && !IsTerminalStatus(entry.Status) {
					nonTerminal++
				}
			}
			result.archiveNonTerminal = nonTerminal
			return nil
		},
	)
	if err != nil {
		i.markUnbuilt()
		return nil, err
	}
	return result, nil
}

// pageSetStable reports whether the page set still matches the pre-read capture.
// A page written while the build was reading means its set is a mix of two states
// of the tree, so the caller keeps the previous index and lets the refresh loop
// (or the next fresh read) rebuild from a stable tree.
func (i *Index) pageSetStable(root string, before treeState) bool {
	after, err := captureTreeState(root, i.cfg.TasksDir, i.cfg.GoalsDir, i.cfg.TopicsDir)
	if err != nil {
		glog.Warningf("index build abandoned: cannot capture the page set after reading: %v", err)
		return false
	}
	if treeStateEqual(before, after) {
		return true
	}
	glog.Warningf(
		"index build abandoned: the page set changed while it was reading "+
			"(%d pages before, %d after); keeping the current index",
		len(before),
		len(after),
	)
	return false
}

// publishMovedHead decides and logs what a build does when HEAD moved while it
// read, and reports whether it may publish. The caller holds i.mu.
//
// A build that read the live working tree has pages that are a mix of two
// commits, so publishing it would stamp the newer head over older content and
// the refresh loop would never rebuild. A build that read an EXPORT is not in
// that position: the export is the content of `head` exactly, so the set is
// consistent and belongs to the head it names. Abandoning it there costs the
// caller a 503 for no reason — measured 2026-12-03, the 17:15Z ownership run
// failed with `fresh task read failed: context canceled` after two abandoned
// rebuilds while git-ai-sync committed every ~40 s, so the metric went an hour
// stale. Publishing it keeps the index behind the tree for one refresh tick,
// which is what the loop is for.
//
// A build that fell back to the live working tree because the EXPORT FAILED is
// published too. The export is what pins a set to a commit, and when it fails
// deterministically (the commit tree carries no page directory) there is no
// commit content to read at all: abandoning every build leaves the index
// unadvancing and every fresh read at 503 index_not_fresh while git-ai-sync
// keeps moving HEAD. The live tree is the only content there is, and the refresh
// loop rebuilds on its next tick.
func (i *Index) publishMovedHead(snap *buildSnapshot, current string) bool {
	if !snap.fromExport && snap.exportFailure == nil {
		glog.Warningf(
			"index build abandoned: the tree moved while it was reading (%s -> %s); "+
				"keeping the current index",
			snap.head,
			current,
		)
		return false
	}
	if snap.fromExport {
		glog.Infof(
			"index build published for %s although the tree moved to %s while it read; "+
				"the export pins the content to %s and the refresh loop rebuilds on its next tick",
			snap.head,
			current,
			snap.head,
		)
		return true
	}
	glog.Infof(
		"index build published for %s although the tree moved to %s while it read; "+
			"the export of %s failed (%v), so the build read the live working tree "+
			"and the refresh loop rebuilds on its next tick",
		snap.head,
		current,
		snap.head,
		snap.exportFailure.err,
	)
	return true
}

// publishIfUnmoved swaps the read results in only if nothing committed and, on a
// build that read the live tree, either the tree did not move while it was
// reading or the export of HEAD had failed (see publishMovedHead). It reports
// whether it published: an abandonment leaves the previous set in place, so
// Build returns nil for both outcomes and this return value is what separates
// them.
func (i *Index) publishIfUnmoved(snap *buildSnapshot, result *buildResult) bool {
	i.mu.Lock()
	if i.generation != snap.generation {
		// A write committed while this build was reading. Committing the snapshot
		// would drop it, so the build is abandoned rather than applied: the index
		// keeps serving what it had (which includes the write), `head` stays behind
		// the tree, and the refresh loop rebuilds on its next tick.
		i.mu.Unlock()
		glog.Warningf(
			"index build abandoned: a write committed while it was reading; "+
				"keeping the current index (generation %d -> %d)",
			snap.generation,
			i.currentGeneration(),
		)
		return false
	}
	if current := ResolveHead(i.cfg.VaultPath); current != snap.head {
		if !i.publishMovedHead(snap, current) {
			i.mu.Unlock()
			return false
		}
	}
	// A first build has no previous rows to diff against: announcing every goal
	// and topic as "changed" would flood the stream on every daemon start.
	//
	// The discriminator is publishes, not built: markUnbuilt clears built on a
	// failed build while goals and topics keep the last good set, so a
	// success -> failure -> success sequence would compare against real rows and
	// still skip the delta — dropping exactly the write this change exists to
	// deliver. publishes counts builds that swapped their set in and is never
	// reset, so it answers "does the index hold a previously published set".
	hadPublishedSet := i.publishes > 0
	previousTasks := i.tasks
	previousGoals := i.goals
	previousTopics := i.topics
	i.generation++
	i.publishes++
	i.publishedFromExport = snap.fromExport
	i.publishedFromFallback = !snap.fromExport && snap.exportFailure != nil
	// A full build re-read every page, so the per-page stats the incremental path
	// cached no longer describe what the index holds. Clearing them costs one
	// re-apply per dirty page and stops a stale stat from skipping a page the
	// build read at a different size.
	i.refreshStat = map[changedPage]PageFileState{}
	// A build may read HEAD's export rather than the working tree, so the
	// working-tree fingerprint the last refresh recorded no longer describes what
	// the index now holds. Invalidate it: the next tick must run a real diff
	// instead of letting Idle() skip against the stale value.
	i.appliedFingerprint = Fingerprint{}
	i.appliedFingerprintAt = time.Time{}
	i.appliedFingerprintSet = false
	i.tasks = result.tasks
	i.invalidTasks = result.invalidTasks
	i.taskWarnings = result.taskWarnings
	i.taskByID = result.taskByID
	i.taskSets = result.taskSets
	i.goals = result.goals
	i.invalidGoals = result.invalidGoals
	i.goalWarnings = result.goalWarnings
	i.goalByID = result.goalByID
	i.topics = result.topics
	i.invalidTopics = nonNilStringMap(result.invalidTopics)
	i.topicWarnings = result.topicWarnings
	i.topicByID = result.topicByID
	i.setArchiveLocked(archiveByPathOf(result.archiveEntries))
	i.archiveState = result.archiveState
	i.archiveUnreadable = len(i.archiveUnreadableList)
	i.archiveNonTerminal = len(i.archiveNonTerminalList)
	i.verifiedAt = time.Now()
	i.builtAt = i.clock.Now().Time()
	i.head = snap.head
	i.indexedHead = snap.head
	i.built = true
	i.buildFailed = false
	i.staleBuild = ""
	i.mu.Unlock()
	// Published after the lock is released, like every other change: a
	// subscriber that blocks on its own channel must not hold the index's lock.
	// A rebuild that changed a row is the only path that delivers such a write when
	// the filesystem watcher is degraded, and a task row reaches the board only
	// through this stream — so without the delta the board keeps serving the
	// pre-rebuild card and a task write can go unannounced entirely.
	if hadPublishedSet {
		i.publishRebuildDelta(rebuildDeltaEvents(
			previousTasks,
			result.tasks,
			previousGoals,
			result.goals,
			previousTopics,
			result.topics,
		))
	}
	return true
}

// publishRebuildDelta announces what a swapped-in set changed. It is called after
// the index lock is released, like every other change.
//
// A bulk rewrite — a checkout or a merge in the vault — moves every page's mtime,
// which is the row's UpdatedAt, so the delta would announce the whole vault. One
// resync is the same information at a bounded cost, and it keeps the stream from
// flushing every consumer's replay buffer.
func (i *Index) publishRebuildDelta(events []stream.Event, resync bool) {
	if resync {
		i.PublishResync()
		return
	}
	for _, ev := range events {
		i.publishChange(ev)
	}
}

// markUnbuilt records that the last build failed. It deliberately leaves
// verifiedAt alone: the index is no longer confirmed against the tree, and
// letting the age keep growing is what makes the failure visible in Readiness
// rather than only in the log.
func (i *Index) markUnbuilt() {
	i.mu.Lock()
	i.built = false
	i.buildFailed = true
	i.mu.Unlock()
}

// Verify records that the tree still points at the head this index was built
// from. The refresh loop calls it on every tick where the HEAD did not move, so
// a loop that is running keeps the index's age bounded and a loop that stopped
// lets it grow. It is not a rebuild: an unmoved HEAD means no file changed, so
// re-reading every page would spend the reads the HEAD check exists to save.
func (i *Index) Verify() {
	i.mu.Lock()
	i.verifiedAt = time.Now()
	i.mu.Unlock()
}

// Built reports whether the index is confirmed current — the last build or
// changed-set refresh succeeded. It is the rebuild trigger for the refresh loop,
// deliberately narrower than Readiness().Ready: a tree that is stale but unmoved
// must not make the loop rebuild on every tick.
func (i *Index) Built() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.built
}

// PendingRefresh reports whether the last refresh left pages it could not apply.
// The periodic loop checks it before deciding that an unmoved HEAD means there is
// nothing to do: a refresh advances the head even when part of its set failed, so
// a HEAD comparison alone would never call it again and the retry set would never
// drain.
func (i *Index) PendingRefresh() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.refreshFailed > 0
}

// SetScanUnavailable records whether the last page scan of this vault failed
// with a permission error, and reports whether the state changed so the caller
// logs the transition once instead of every tick.
func (i *Index) SetScanUnavailable(unavailable bool) bool {
	i.mu.Lock()
	defer i.mu.Unlock()
	changed := i.scanUnavailable != unavailable
	i.scanUnavailable = unavailable
	return changed
}

// ScanUnavailable reports whether the last page scan of this vault failed with a
// permission error.
func (i *Index) ScanUnavailable() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.scanUnavailable
}

// openTaskJobStateOf reports whether a task carries a claimed job. The test is
// frontmatter presence alone: vault-api never polls the executor, so a job that
// died leaves its id behind and reads running until the next dispatch overwrites
// it. That is the same reading the board's "is anyone working this" question uses.
func openTaskJobStateOf(task TaskItem) string {
	if task.CurrentJob == "" {
		return JobNone
	}
	return JobRunning
}

// openTasksByState counts the indexed tasks whose status is neither completed nor
// aborted, per frontmatter stage, task_type, phase, job presence, PR state and
// assignee. A task with no stage, no task_type or no phase counts under the
// matching unknown bucket, and one with no status counts as open — an unparseable
// status is what excludes a page, not a missing one (see buildTasks). An empty
// assignee is left empty here and coerced to AssigneeUnassigned at the gauge, the
// same division of labour job_state uses.
func openTasksByState(tasks []TaskItem) map[OpenTaskKey]int {
	counts := make(map[OpenTaskKey]int, len(tasks))
	for _, task := range tasks {
		if IsTerminalStatus(task.Status) {
			continue
		}
		key := OpenTaskKey{
			Stage:    task.Stage,
			TaskType: task.TaskType,
			Phase:    task.Phase,
			JobState: openTaskJobStateOf(task),
			PRState:  task.PRState,
			Assignee: task.Assignee,
		}
		if key.Stage == "" {
			key.Stage = StageUnknown
		}
		if key.TaskType == "" {
			key.TaskType = TaskTypeUnknown
		}
		if key.Phase == "" {
			key.Phase = PhaseUnknown
		}
		if key.PRState == "" {
			key.PRState = PRStateUnknown
		}
		counts[key]++
	}
	return counts
}

func (i *Index) buildTasks(
	ctx context.Context,
	pages pageindex.PageIndex,
	root string,
	taskPages *taskPageSet,
) ([]TaskItem, map[string]string, int, map[string]int, taskSets, error) {
	if taskPages != nil {
		return i.buildTasksFromExport(taskPages)
	}
	dir := filepath.Join(root, i.cfg.TasksDir)
	files, err := listMarkdownFiles(dir)
	if err != nil {
		return nil, nil, 0, nil, taskSets{}, err
	}
	// ListEntries, not ListPages: the page index already parses each body's Open
	// Questions section while reading the file, so the projection carries them at
	// no extra I/O. Reading the pages and then re-reading each body would turn one
	// index pass into an N+1 over the vault.
	entries, err := pages.ListEntries(ctx, root, i.cfg.TasksDir)
	if err != nil {
		return nil, nil, 0, nil, taskSets{}, err
	}

	tasks := make([]TaskItem, 0, len(entries))
	invalid := make(map[string]string)
	byID := make(map[string]int, len(entries))
	sets := newTaskSets()

	readable := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		readable[entry.Page.Name] = struct{}{}
	}
	warnings := 0
	for _, name := range files {
		if _, ok := readable[name]; ok {
			continue
		}
		// A page the page index could not parse is still a page, and it may
		// carry an open status. Dropping it here is how an open `next` task
		// vanished from the API with nothing serving it: measured 2026-12-11,
		// `Cut claude-wrapper's 633 MB …` was absent from 15,535 served rows
		// while its frontmatter was one unescaped apostrophe away from valid.
		// Serve it degraded — status and phase only — so an open task is never
		// invisible. A page with no readable status line stays excluded.
		if item, ok := i.degradedTaskItem(name, root); ok {
			idx := len(tasks)
			tasks = append(tasks, item)
			registerTask(byID, sets, item, idx)
			continue
		}
		warnings++
		invalid[slugify(name)] = "unparseable frontmatter"
		invalid[name] = "unparseable frontmatter"
	}

	// Parsing is CPU-bound (one file read, one frontmatter split and one
	// projection per task page), so the pages are parsed by a bounded worker
	// pool sized to GOMAXPROCS. Results land at their own listing position and
	// are assembled in order afterwards, so the served order is identical to the
	// sequential build.
	parsed := make([]parsedTask, len(entries))
	if err := i.parseTaskEntries(ctx, pages, root, entries, parsed); err != nil {
		return nil, nil, 0, nil, taskSets{}, err
	}
	for idx, entry := range entries {
		parsedEntry := parsed[idx]
		if !parsedEntry.ok {
			warnings++
			invalid[slugify(entry.Page.Name)] = parsedEntry.reason
			invalid[entry.Page.Name] = parsedEntry.reason
			continue
		}

		taskIdx := len(tasks)
		tasks = append(tasks, parsedEntry.item)
		registerTask(byID, sets, parsedEntry.item, taskIdx)
	}

	return tasks, invalid, warnings, byID, sets, nil
}

// exportedTaskState is one exported task page's parse outcome: degraded marks
// a page served in the degraded shape after its frontmatter failed to parse;
// excluded is a page that counts toward warnings.
type exportedTaskState uint8

const (
	exportedTaskExcluded exportedTaskState = iota
	exportedTaskOK
	exportedTaskDegraded
)

// buildTasksFromExport builds the task index from the pages parsed while the
// export streamed past: no disk read per page and no whole-vault body map. The
// outcome matches the page-index path: a page whose frontmatter does not parse
// is served degraded when its status line is readable, an unknown status is
// excluded with its reason, and degraded rows precede the parsed ones.
//
// The parsed rows are copied once into the final slice, not into an intermediate
// outcome slice that copies every TaskItem a second time: TaskItem is a large
// struct and a rebuild holds the old index beside the new one, so the duplicate
// copy is a real share of peak rebuild memory.
func (i *Index) buildTasksFromExport(
	taskPages *taskPageSet,
) ([]TaskItem, map[string]string, int, map[string]int, taskSets, error) {
	pages := taskPages.pages
	invalid := make(map[string]string)
	byID := make(map[string]int, len(pages))
	sets := newTaskSets()
	warnings := 0
	degraded := 0
	for _, page := range pages {
		if page.state == exportedTaskDegraded {
			degraded++
		}
	}
	if degraded == 0 {
		tasks := make([]TaskItem, 0, len(pages))
		for _, page := range pages {
			if page.state != exportedTaskOK {
				warnings++
				invalid[slugify(page.name)] = page.reason
				invalid[page.name] = page.reason
				continue
			}
			taskIdx := len(tasks)
			tasks = append(tasks, page.item)
			registerTask(byID, sets, page.item, taskIdx)
		}
		return tasks, invalid, warnings, byID, sets, nil
	}

	tasks := make([]TaskItem, 0, len(pages))
	for _, page := range pages {
		if page.state != exportedTaskDegraded {
			continue
		}
		taskIdx := len(tasks)
		tasks = append(tasks, page.item)
		registerTask(byID, sets, page.item, taskIdx)
	}
	for _, page := range pages {
		if page.state == exportedTaskDegraded {
			continue
		}
		if page.state != exportedTaskOK {
			warnings++
			invalid[slugify(page.name)] = page.reason
			invalid[page.name] = page.reason
			continue
		}
		taskIdx := len(tasks)
		tasks = append(tasks, page.item)
		registerTask(byID, sets, page.item, taskIdx)
	}
	return tasks, invalid, warnings, byID, sets, nil
}

// parseExportedTaskPage parses one in-memory task page into its projection. A
// page whose frontmatter or Open Questions section does not parse is degraded
// when its status line is readable — the page-index path excludes it and the
// files loop degrades it — and is otherwise an excluded warning.
func (i *Index) parseExportedTaskPage(
	ctx context.Context,
	root, name string,
	content []byte,
	modified time.Time,
) (TaskItem, string, exportedTaskState) {
	page, questions, err := parseExportedTaskPageContent(
		ctx,
		root,
		i.cfg.TasksDir,
		name,
		content,
		&modified,
	)
	if err != nil {
		glog.Warningf(
			"skipping unreadable page %q in %q/%q: %v",
			name,
			root,
			i.cfg.TasksDir,
			err,
		)
		if item, ok := i.degradedTaskItemFromContent(name, root, content, &modified); ok {
			return item, "", exportedTaskDegraded
		}
		return TaskItem{}, "unparseable frontmatter", exportedTaskExcluded
	}
	item, reason, ok := i.taskItem(page, string(content), questions, root)
	if !ok {
		return TaskItem{}, reason, exportedTaskExcluded
	}
	return item, "", exportedTaskOK
}

// parsedTask is one task page's parse outcome, held by listing position so the
// parallel parse assembles in the same order a sequential read would.
type parsedTask struct {
	item   TaskItem
	reason string
	ok     bool
}

// parseTaskEntries parses every task entry with a bounded worker pool sized to
// GOMAXPROCS: the work is CPU-bound (file read + frontmatter split + projection
// per page). Each worker writes only its own index of parsed, so no lock is
// needed; the first error cancels the remaining workers and fails the build, as
// the sequential loop did.
func (i *Index) parseTaskEntries(
	ctx context.Context,
	pages pageindex.PageIndex,
	root string,
	entries []*pageindex.Entry,
	parsed []parsedTask,
) error {
	if len(entries) == 0 {
		return nil
	}
	jobs := make(chan int, len(entries))
	for idx := range entries {
		jobs <- idx
	}
	close(jobs)
	workers := parseWorkers(len(entries))
	funcs := make([]run.Func, 0, workers)
	for w := 0; w < workers; w++ {
		funcs = append(funcs, func(ctx context.Context) error {
			for {
				select {
				case <-ctx.Done():
					return errors.Wrap(ctx, ctx.Err(), "parse task pages cancelled")
				case idx, ok := <-jobs:
					if !ok {
						return nil
					}
					entry := entries[idx]
					body, err := i.taskBody(ctx, pages, root, entry.Page)
					if err != nil {
						return err
					}
					item, reason, ok := i.taskItem(entry.Page, body, entry.OpenQuestions, root)
					parsed[idx] = parsedTask{item: item, reason: reason, ok: ok}
				}
			}
		})
	}
	return run.CancelOnFirstErrorWait(ctx, funcs...)
}

// parseWorkers bounds how many task pages are parsed at once: one per CPU
// (GOMAXPROCS) because parsing is CPU-bound, capped at the page count so a tiny
// vault does not spawn idle workers.
func parseWorkers(pageCount int) int {
	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		workers = 1
	}
	if workers > pageCount {
		workers = pageCount
	}
	return workers
}

// registerTask records one task's lookup keys and filter sets at position idx.
// It is shared by the full build and the incremental upsert so the two cannot
// disagree about which keys address a task or which set it belongs to.
func registerTask(byID map[string]int, sets taskSets, item TaskItem, idx int) {
	byID[item.ID] = idx
	byID[item.Title] = idx
	byID[slugify(item.Title)] = idx
	sets.assignee.add(item.Assignee, idx)
	sets.status.add(item.Status, idx)
	sets.phase.add(item.Phase, idx)
	sets.vault.add(item.Vault, idx)
	if item.Cluster != nil {
		sets.cluster.add(*item.Cluster, idx)
	}
	if item.TaskType != "" {
		sets.taskType.add(item.TaskType, idx)
	}
	if item.ShortID != "" {
		sets.shortID.add(item.ShortID, idx)
	}
	for _, goal := range item.Goals {
		sets.goal.add(goalKey(goal), idx)
	}
}

// unregisterTask removes one task's lookup keys and filter-set memberships at
// idx — the inverse of registerTask for an incremental upsert. A key the new
// row also registers is left to registerTask to overwrite; a key only the old
// row carried is dropped, or re-pointed to the last remaining task carrying it
// (matching the full build's last-wins order) when another task shares it.
func unregisterTask(
	byID map[string]int,
	sets taskSets,
	tasks []TaskItem,
	old TaskItem,
	next TaskItem,
	idx int,
) {
	kept := map[string]struct{}{
		next.ID:             {},
		next.Title:          {},
		slugify(next.Title): {},
	}
	for _, key := range []string{old.ID, old.Title, slugify(old.Title)} {
		if _, ok := kept[key]; ok {
			continue
		}
		if byID[key] != idx {
			continue
		}
		delete(byID, key)
		for back := len(tasks) - 1; back >= 0; back-- {
			if back == idx {
				continue
			}
			if taskOwnsKey(tasks[back], key) {
				byID[key] = back
				break
			}
		}
	}
	sets.assignee.remove(old.Assignee, idx)
	sets.status.remove(old.Status, idx)
	sets.phase.remove(old.Phase, idx)
	sets.vault.remove(old.Vault, idx)
	if old.Cluster != nil {
		sets.cluster.remove(*old.Cluster, idx)
	}
	if old.TaskType != "" {
		sets.taskType.remove(old.TaskType, idx)
	}
	if old.ShortID != "" {
		sets.shortID.remove(old.ShortID, idx)
	}
	for _, goal := range old.Goals {
		sets.goal.remove(goalKey(goal), idx)
	}
}

// registerTaskKeepingLater records item at idx without stealing a key a later
// task owns: the full build registers in slice order, so the last task carrying
// a shared key wins, and an in-place replace at an earlier position must keep
// that order. A key owned by a later task keeps its later index; every other
// key is registered at idx.
func registerTaskKeepingLater(byID map[string]int, sets taskSets, item TaskItem, idx int) {
	later := make(map[string]int, 3)
	for _, key := range []string{item.ID, item.Title, slugify(item.Title)} {
		if existing, ok := byID[key]; ok && existing > idx {
			later[key] = existing
		}
	}
	registerTask(byID, sets, item, idx)
	for key, existing := range later {
		byID[key] = existing
	}
}

// taskOwnsKey reports whether task registers key in the lookup map.
func taskOwnsKey(task TaskItem, key string) bool {
	if task.ID == key || task.Title == key {
		return true
	}
	return task.Title != "" && slugify(task.Title) == key
}

// UpsertTask adds or replaces the indexed task for page. The write path calls it
// after a create or a reopen, so the task it just wrote is readable by
// identifier immediately.
//
// Without it, a create and the read that follows it disagree for up to one
// refresh interval. The create writes the file and answers 201; the read path
// resolves identifiers through this index; and the index is rebuilt only when
// the working tree's HEAD moves, on the refresh ticker. A caller that creates a
// task and then addresses it — the executor's probe publishes create-task and
// update-frontmatter back to back — therefore gets a 404 for a task that exists,
// and the follow-up write is dropped. Measured on dev 2026-11-09: the update ran
// 4 ms after the create and reported "task not found".
//
// It does NOT make a genuine miss resolvable: nothing is recorded for an
// identifier no file carries, so an unknown identifier still answers 404. That
// distinction is the point — the read path must stay able to say "no such task",
// which is why the create answers with the task it stored rather than the read
// path being made lenient.
//
// The byID map and the filter sets are maintained in place under the write lock:
// the replaced row's keys and set memberships are removed before the new row's
// are added, so an upsert costs the row's own keys instead of a rebuild over
// every task. On a busy attached vault the O(tasks) rebuild per changed page was
// the dominant cost of ApplyPageChange.
func (i *Index) UpsertTask(ctx context.Context, page *domain.Page) {
	i.upsertTaskPage(ctx, page, nil)
}

// upsertTaskPage is UpsertTask's body. A non-nil batch records the mutation for
// the refresh tick's single commit instead of copying the task slice per page.
func (i *Index) upsertTaskPage(ctx context.Context, page *domain.Page, batch *refreshBatch) {
	// The full build reads each body's Open Questions from the page index, which
	// parses them while reading the file. This path holds the page's body already,
	// so it parses the same section from those bytes — the two indexing paths must
	// describe a page identically, and an empty list here would make an upserted
	// task disagree with a built one.
	openQuestions, err := openQuestionsFromContent(ctx, page.Content)
	if err != nil {
		// A cancelled context is the only error this parse returns. Serving the
		// task with no questions would misreport it, so it is excluded instead —
		// the next full build re-indexes it correctly.
		glog.Warningf(
			"index: parsing open questions for %q failed, skipping upsert: %v",
			page.Name,
			err,
		)
		return
	}
	item, _, ok := i.taskItem(page, string(page.Content), openQuestions, i.cfg.VaultPath)
	if !ok {
		// A page the full build would exclude must not enter through the write
		// path either, and a page that just became invalid must leave the index.
		// RemoveTask publishes the delete so a consumer drops the stale row.
		path := relPath(i.cfg.VaultPath, page.FilePath)
		if batch != nil {
			batch.removeTask(path)
			return
		}
		i.RemoveTask(path)
		return
	}
	if batch != nil {
		batch.upsertTask(item)
		return
	}
	i.upsertTaskItem(item)
}

// upsertTaskItem swaps one task row into the index by path, clears any invalid
// entry the page carried, and announces the row. It is the shared tail of
// UpsertTask and of the degraded row a refresh serves for an unparseable page.
func (i *Index) upsertTaskItem(item TaskItem) {
	i.mu.Lock()
	// A FRESH slice, never an in-place write. Build hands its slice to
	// openTasksByState after releasing the lock, so mutating an element of the
	// published array would race with a reader that is still counting it. Replacing
	// the slice leaves every array already handed out immutable.
	// Matched by PATH, and by nothing else. The path is what the write actually
	// addressed, so replacing on it cannot touch a different page. An identifier
	// fallback looks helpful for a rename and is not: prepareCreateFrontmatter
	// already refuses a create whose identifier is carried at another path, and that
	// guard is not atomic with this upsert — so two racing creates sharing one
	// identifier could reach the fallback and evict each other's entry, leaving both
	// files sharing an address until the next Build.
	replaceAt := -1
	for idx, existing := range i.tasks {
		if existing.Path == item.Path {
			replaceAt = idx
			break
		}
	}
	old := i.tasks
	tasks := make([]TaskItem, 0, len(old)+1)
	for idx, existing := range old {
		if idx == replaceAt {
			tasks = append(tasks, item)
			continue
		}
		tasks = append(tasks, existing)
	}
	if replaceAt < 0 {
		tasks = append(tasks, item)
	}
	// The byID map and the filter sets are maintained in place under the write
	// lock (every reader holds the read lock), instead of being rebuilt over
	// every task per changed page: on a busy attached vault the O(tasks) rebuild
	// per upsert was the dominant cost of ApplyPageChange. A replaced row drops
	// the keys and set memberships the new row does not keep, so a changed
	// title, assignee or status cannot stay addressable or keep the row in a
	// filter it no longer matches.
	byID := i.taskByID
	sets := i.taskSets
	if byID == nil {
		byID = map[string]int{}
		i.taskByID = byID
	}
	if sets.assignee == nil {
		sets = newTaskSets()
		i.taskSets = sets
	}
	at := replaceAt
	if replaceAt >= 0 {
		unregisterTask(byID, sets, old, old[replaceAt], item, replaceAt)
	} else {
		at = len(old)
	}
	registerTaskKeepingLater(byID, sets, item, at)
	i.generation++
	i.tasks = tasks
	// A page that previously failed to parse is indexed now, so its warning entry
	// has to go: leaving it would keep a healthy task reported as invalid, and
	// leaving the count alone would keep /readiness reporting a warning that no
	// longer describes the tree.
	//
	// ⚠️ The count decrements ONCE per page, never once per key. buildTasks records
	// each invalid page under its name AND its slug but increments taskWarnings
	// once, so decrementing per key would take two off for one page and make
	// /readiness under-report the remaining warnings.
	warned := false
	for _, key := range []string{item.Title, slugify(item.Title)} {
		if _, present := i.invalidTasks[key]; present {
			delete(i.invalidTasks, key)
			warned = true
		}
	}
	if warned && i.taskWarnings > 0 {
		i.taskWarnings--
	}
	// Counted under the lock for the same reason the slice is fresh: the map must
	// describe the index as it stood when this write committed, not a state a
	// concurrent upsert has since replaced.
	counts := openTasksByState(tasks)
	archiveUnreadable := i.archiveUnreadable
	archiveNonTerminal := i.archiveNonTerminal
	i.mu.Unlock()

	// Published after the swap, like Build, so a scrape never sees the new counts
	// against the old index.
	i.metrics.SetOpenTasks(counts)
	i.metrics.SetArchiveUnreadablePages(archiveUnreadable)
	i.metrics.SetArchiveNonterminalPages(archiveNonTerminal)
	i.publishChange(stream.Event{Kind: "task", ID: item.ID, Path: item.Path, Item: item})
}

// RemoveTask removes the task whose Path is path and announces the deletion. It
// returns the removed row and whether one matched. It is the incremental
// counterpart of a full rebuild: a deleted or renamed file is one removal, not a
// re-read of the whole vault.
func (i *Index) RemoveTask(path string) (TaskItem, bool) {
	i.mu.Lock()
	i.forgetRemovedPathStatLocked(path)
	tasks, removed, at := removeByPath(i.tasks, func(t TaskItem) string { return t.Path }, path)
	if at < 0 {
		i.mu.Unlock()
		return TaskItem{}, false
	}
	byID := make(map[string]int, len(tasks))
	sets := newTaskSets()
	for idx, task := range tasks {
		registerTask(byID, sets, task, idx)
	}
	if clearInvalidEntry(i.invalidTasks, removed.Title) && i.taskWarnings > 0 {
		i.taskWarnings--
	}
	i.generation++
	i.tasks = tasks
	i.taskByID = byID
	i.taskSets = sets
	counts := openTasksByState(tasks)
	archiveUnreadable := i.archiveUnreadable
	archiveNonTerminal := i.archiveNonTerminal
	i.mu.Unlock()

	i.metrics.SetOpenTasks(counts)
	i.metrics.SetArchiveUnreadablePages(archiveUnreadable)
	i.metrics.SetArchiveNonterminalPages(archiveNonTerminal)
	i.publishChange(stream.Event{Kind: "task", ID: removed.ID, Path: removed.Path, Deleted: true})
	return removed, true
}

// RemoveTaskMovedFrom removes the row whose identifier matches page's but whose
// path differs from page's, publishing the delete. A rename reaches the watcher
// as a create of the new path and a delete of the old, in either order; removing
// the moved-from row before the upsert makes a consumer that keys rows by
// identifier (the board does) see the delete before the create, so the later
// delete cannot erase the new row. It is a no-op when no moved row exists.
func (i *Index) RemoveTaskMovedFrom(page *domain.Page) {
	i.removeTaskMovedFromPage(page, nil)
}

// removeTaskMovedFromPage is RemoveTaskMovedFrom's body; a non-nil batch defers
// the lookup and removal to the refresh tick's single commit.
func (i *Index) removeTaskMovedFromPage(page *domain.Page, batch *refreshBatch) {
	id := taskIdentifierOfPage(page)
	path := relPath(i.cfg.VaultPath, page.FilePath)
	if batch != nil {
		batch.removeTaskMovedFrom(id, path)
		return
	}
	i.mu.RLock()
	moved := ""
	for _, t := range i.tasks {
		if t.ID == id && t.Path != path {
			moved = t.Path
			break
		}
	}
	i.mu.RUnlock()
	if moved != "" {
		i.RemoveTask(moved)
	}
}

// taskIdentifierOfPage is the identifier a page is indexed under: its
// task_identifier when present, else its slugged name.
func taskIdentifierOfPage(page *domain.Page) string {
	task := domain.NewTask(page.RawMap(), page.FileMetadata, page.Content)
	id := task.TaskIdentifier()
	if id == "" {
		id = slugify(page.Name)
	}
	return id
}

// removeByPath removes the first item whose path equals path, returning the new
// slice, the removed item and its index (-1 when nothing matched). The task, goal
// and topic removals share it rather than carrying three copies that drift.
func removeByPath[T any](items []T, pathOf func(T) string, path string) ([]T, T, int) {
	at := -1
	for idx, item := range items {
		if pathOf(item) == path {
			at = idx
			break
		}
	}
	if at < 0 {
		var zero T
		return items, zero, -1
	}
	removed := items[at]
	out := make([]T, 0, len(items)-1)
	out = append(out, items[:at]...)
	out = append(out, items[at+1:]...)
	return out, removed, at
}

// taskItem converts one page into a TaskItem. openQuestions is the page body's
// Open Questions section, already parsed by whichever index path produced the
// page. ok is false when the page must be excluded from the index, and reason
// then names why for the warnings map.
func (i *Index) taskItem(
	page *domain.Page,
	body string,
	openQuestions []domain.OpenQuestion,
	root string,
) (TaskItem, string, bool) {
	task := domain.NewTask(page.RawMap(), page.FileMetadata, page.Content)

	rawStatus := task.GetString("status")
	status := task.Status()
	if rawStatus != "" && status == "" {
		return TaskItem{}, "unknown status " + rawStatus, false
	}

	// A page whose phase is not a normalised task phase is still a real task.
	// Legacy pages carry the STATUS value here (`completed`, `aborted`, `ready`,
	// `backlog`), and dropping them hid 33 pages from the index on 2026-12-11 —
	// every page with `phase: completed` (27), `aborted` (4), `ready` (1) and
	// `backlog` (1), while the valid-phase control was 99.93% served. The page is
	// served with an empty normalised phase and the raw value kept, so a consumer
	// can still read what the page said.
	//
	// The sibling `status` rule above is deliberately unchanged: no page is
	// currently dropped by it, so widening it would be a guess rather than a fix.
	phase, phaseRaw := normalizeTaskPhase(task)

	id := task.TaskIdentifier()
	if id == "" {
		id = slugify(page.Name)
	}
	goals := task.Goals()
	if goals == nil {
		goals = []string{}
	}
	item := TaskItem{
		ID:                     id,
		TaskIdentifierPrevious: task.GetString("task_identifier_previous"),
		Title:                  page.Name,
		Path:                   relPath(root, page.FilePath),
		Status:                 string(status),
		Phase:                  phase,
		PhaseRaw:               phaseRaw,
		PhaseSet:               task.Get("phase") != nil,
		TaskType:               task.GetString("task_type"),
		ShortID:                task.GetString("short_id"),
		Stage:                  task.GetString("stage"),
		Assignee:               task.Assignee(),
		Goals:                  goals,
		Cluster:                optionalString(task.GetString("cluster")),
		Flag:                   task.Flag(),
		FlagYAML:               flagYAML(page),
		// GetBool, not the typed Running() accessor: this repo pins a released
		// vault-cli, and the promoted FrontmatterMap reader already exists there.
		Running: task.GetBool("running"),
		// Presence, not value — same as goalItem/topicItem: Get returns nil for
		// an absent key, so an explicit `running: false` and a page with no
		// `running` key stay distinguishable.
		RunningSet: task.Get("running") != nil,
		// The approval record and the recorded attention card id, projected from
		// the same parsed page so the readers that gate on them (flagged-blockers'
		// ActionFor, the close path's uncarded gate) no longer read the record
		// endpoint's untyped frontmatter map.
		ApprovedAt: task.GetString("approved_at"),
		ApprovedBy: task.GetString("approved_by"),
		CardID:     task.GetString("card_id"),
		// The task's topics list (raw, non-nil) and two more approval-record
		// scalars, projected from the same parsed page so the inbox, decision-park
		// and approved-not-started readers read them typed.
		Topics:            nonNilStrings(task.GetStringSlice("topics")),
		ReapprovedAt:      task.GetString("reapproved_at"),
		ManagerAtApproval: task.GetString("manager_at_approval"),
		Repo:              task.GetString("repo"),
		Vault:             i.cfg.VaultName,
		UpdatedAt:         page.ModifiedDate,
		CompletedDate:     dateString(task.CompletedDate()),
		// Raw frontmatter, uncoerced: the gauge maps an empty value onto its
		// sentinel (JobNone / PRStateUnknown), so the two readings stay distinct
		// here and one mapping site owns the coercion.
		CurrentJob:       task.GetString("current_job"),
		PRState:          task.GetString("pr_state"),
		DeferDate:        deferDate(task),
		DeferDateRaw:     rawDeferDate(task),
		DeferDateInvalid: deferDateInvalid(task),
		// The board's fields. Every one is projected from frontmatter the page
		// already parsed, so carrying them costs no additional read.
		BlockedBy:       nonNilStrings(task.BlockedBy()),
		BlockedByScalar: domain.BlockedByIsScalar(task.Get("blocked_by")),
		BlockedByRaw:    blockedByRaw(task.Get("blocked_by")),
		Priority:        int(task.Priority()),
		PrioritySet:     task.Get("priority") != nil,
		DueDate:         dateString(task.DueDate()),
		PlannedDate:     dateString(task.PlannedDate()),
		ClaudeSessionID: optionalString(task.ClaudeSessionID()),
		Jira:            optionalString(task.GetString("jira")),
		Mode:            optionalString(task.GetString("mode")),
		Role:            optionalString(task.GetString("role")),
		Stopped:         task.GetBool("stopped"),
		StopDate:        task.GetTime("stop_date"),
		FlagSetBy:       task.GetString("flag_set_by"),
		FlagSetAt:       task.GetTime("flag_set_at"),
		OpenQuestions:   nonNilOpenQuestions(openQuestions),
	}
	applyTaskRecordAndSweepFields(&item, task, body)
	i.applyLockFields(&item, task)
	return item, "", true
}

// applyTaskRecordAndSweepFields fills the trailing TaskItem fields: the ones a
// consumer would otherwise read out of the record endpoint's untyped frontmatter
// map, the body-derived sweep-gate fields, and the fields claude-supervisor's
// unclaimable / expired-defer readers parse locally today. Projected from the
// same parsed page, so carrying them costs no additional read.
//
// body is passed in rather than read from page.Content: the page index drops
// every body it parses, so a page handed over by ListEntries carries an EMPTY
// Content. Hashing that would serve the empty-string hash for every page and
// silently report "no progress recorded" for the whole vault.
func applyTaskRecordAndSweepFields(item *TaskItem, task *domain.Task, body string) {
	item.Cwd = optionalString(task.GetString("cwd"))
	item.ManagedBy = managedByValue(task)
	item.Launcher = optionalString(task.GetString("launcher"))
	item.GoalLoop = task.GetBool("goal_loop")
	item.Target = optionalString(task.GetString("target"))
	item.Shipping = task.GetBool("shipping")
	item.MetricsSessions = metricsSessionIDs(task.MetricsSessions())
	item.ProgressHash = ProgressHash(body)
	item.Met = CheckboxCount(body, "")
	item.DeclaredWait = task.GetString("declared_wait")
	// The two dates are passed through as written rather than parsed: the
	// consumer only needs their first ten characters, and a parse would
	// introduce a failure mode the raw value does not have.
	item.TargetVault = task.GetString("target_vault")
	item.CreatedBy = task.GetString("created_by")
	item.Recurring = task.GetString("recurring")
	item.CreatedDate = optionalString(task.GetString("created_date"))
	item.JobStartedAt = optionalString(task.GetString("job_started_at"))
	// The three task-page fields pkg/decisionresolve reads; TaskIdentifier is
	// the raw frontmatter value, not ID.
	item.TaskIdentifier = task.GetString("task_identifier")
	item.RequiredDecision = task.GetString("required_decision")
	item.WideReachDecision = task.GetString("wide_reach_decision")
}

// normalizeTaskPhase returns the task's normalised phase and the raw value when
// it does not normalise. A page whose phase is not a normalised task phase keeps
// the raw value in phaseRaw so a consumer can still read what the page said.
func normalizeTaskPhase(task *domain.Task) (string, string) {
	rawPhase := task.GetString("phase")
	if rawPhase == "" {
		return "", ""
	}
	normalized, ok := domain.NormalizeTaskPhase(rawPhase)
	if !ok {
		return "", rawPhase
	}
	return string(normalized), ""
}

// taskBody returns the body of one task page, for the two sweep fields the list
// projection derives from it.
//
// It is a second read of a file the page index has just parsed, because that
// index keeps only the metadata — `pageReader.ReadEntry` sets `Content` to "" —
// so the body is not reachable from the entry. The cost is one file read and one
// frontmatter parse per task page per BUILD, and builds are floored at one per
// ten minutes; the list route itself reads nothing, which is what keeps it inside
// its speed guard.
//
// A read failure fails the build rather than serving an empty hash: the empty
// hash is a real value meaning "this page recorded no progress", so a silent
// fallback would turn an unreadable page into a stuck verdict.
func (i *Index) taskBody(
	ctx context.Context,
	pages pageindex.PageIndex,
	root string,
	page *domain.Page,
) (string, error) {
	full, err := pages.ReadPage(ctx, root, i.cfg.TasksDir, page.Name)
	if err == nil {
		return string(full.Content), nil
	}
	// vault-cli's index ReadPage rejects any bare name containing "..", so a
	// page the index already listed — e.g. a title quoting "go test ./pkg/..." —
	// would fail the whole build. Read that listed file directly when the name
	// is a safe base name; the content is returned raw, as ReadPage does.
	if strings.Contains(page.Name, "..") && isBarePageBaseName(page.Name) {
		content, readErr := readContainedTaskFile(ctx, root, i.cfg.TasksDir, page.Name)
		if readErr == nil {
			return string(content), nil
		}
		return "", errors.Wrapf(ctx, readErr, "read body of task page %q", page.Name)
	}
	return "", errors.Wrapf(ctx, err, "read body of task page %q", page.Name)
}

// isBarePageBaseName reports whether name is a safe file base name: non-empty,
// not a relative-path segment, and free of path separators.
func isBarePageBaseName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `/\`)
}

// readContainedTaskFile reads one task page file and rejects a symlink that
// resolves outside the vault, matching the storage layer's containment check.
func readContainedTaskFile(ctx context.Context, root, tasksDir, name string) ([]byte, error) {
	path := filepath.Join(root, tasksDir, name+".md")
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(resolvedRoot, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, errors.Errorf(ctx, "task page %q resolves outside the vault", name)
	}
	return os.ReadFile(resolved)
}

// metricsSessionIDs returns the session id of every recorded metrics session, in
// page order, or an empty non-nil slice. Entries carrying no id are skipped
// rather than appended as "", so a caller joining on the set never matches the
// empty string.
func metricsSessionIDs(sessions []domain.MetricsSession) []string {
	ids := make([]string, 0, len(sessions))
	for _, session := range sessions {
		if session.SessionID == "" {
			continue
		}
		ids = append(ids, session.SessionID)
	}
	return ids
}

// degradedTaskItem builds a task row for a page the page index could not parse.
// It reads the file directly and takes only what a plain line scan can recover —
// `status` and `phase` — so a page whose YAML is malformed but whose status is
// legible is still served. Every other field is absent, which is the honest
// reading: the page's frontmatter did not parse, so nothing else in it is known.
//
// ok is false when the page yields no readable status, which is the case for a
// file with no frontmatter fence at all (a zero-byte page) or one whose status
// line is missing. Such a page is not a task and stays in the warnings.
func (i *Index) degradedTaskItem(name, root string) (TaskItem, bool) {
	path := filepath.Join(root, i.cfg.TasksDir, name+".md")
	content, err := os.ReadFile(path)
	if err != nil {
		return TaskItem{}, false
	}
	var updatedAt *time.Time
	if info, statErr := os.Stat(path); statErr == nil {
		modified := info.ModTime()
		updatedAt = &modified
	}
	return i.degradedTaskItemFromContent(name, root, content, updatedAt)
}

// degradedTaskItemFromContent builds the degraded row from a page's bytes,
// which the export path already holds in memory.
func (i *Index) degradedTaskItemFromContent(
	name, root string,
	content []byte,
	updatedAt *time.Time,
) (TaskItem, bool) {
	path := filepath.Join(root, i.cfg.TasksDir, name+".md")
	fields := scanFrontmatterFields(string(content))
	rawStatus := fields["status"]
	if rawStatus == "" {
		return TaskItem{}, false
	}
	status, ok := domain.NormalizeTaskStatus(rawStatus)
	if !ok {
		return TaskItem{}, false
	}
	phase := ""
	phaseRaw := ""
	rawPhase := fields["phase"]
	if rawPhase != "" {
		if normalized, valid := domain.NormalizeTaskPhase(rawPhase); valid {
			phase = string(normalized)
		} else {
			phaseRaw = rawPhase
		}
	}
	item := TaskItem{
		ID:             name,
		Title:          name,
		Path:           relPath(root, path),
		Status:         string(status),
		Phase:          phase,
		PhaseRaw:       phaseRaw,
		PhaseSet:       frontmatterPhaseSet(content),
		Goals:          []string{},
		Topics:         []string{},
		Vault:          i.cfg.VaultName,
		UpdatedAt:      updatedAt,
		OpenQuestions:  []domain.OpenQuestion{},
		BlockedBy:      []string{},
		Degraded:       true,
		DegradedReason: "unparseable frontmatter",
	}
	i.applyDegradedLockFields(&item, fields, string(content))
	return item, true
}

// frontmatterPhaseSet reports whether a degraded page's `phase:` line carries a
// value, matching the parsed path's `task.Get("phase") != nil`: a bare `phase:`
// or an explicit null parses to nil and reads as absent, while a quoted empty
// string (`phase: ""`) is a value and reads as set.
func frontmatterPhaseSet(content []byte) bool {
	lines := strings.Split(string(content), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return false
	}
	for _, line := range lines[1:] {
		trimmed := strings.TrimSpace(line)
		if trimmed == "---" {
			break
		}
		if line != trimmed || strings.HasPrefix(trimmed, "#") {
			continue
		}
		key, value, found := strings.Cut(trimmed, ":")
		if !found || strings.TrimSpace(key) != "phase" {
			continue
		}
		trimmedValue := strings.TrimSpace(value)
		return trimmedValue != "" && trimmedValue != "null" && trimmedValue != "~"
	}
	return false
}

// scanFrontmatterFields reads the top-level `key: value` pairs of a page's
// frontmatter without a YAML parser, so it works on exactly the pages a parser
// rejects. It stops at the closing fence and ignores indented lines, which are
// nested values rather than top-level keys. Values keep their scalar form with
// surrounding quotes trimmed.
func scanFrontmatterFields(content string) map[string]string {
	fields := map[string]string{}
	lines := strings.Split(content, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return fields
	}
	for _, line := range lines[1:] {
		trimmed := strings.TrimSpace(line)
		if trimmed == "---" {
			break
		}
		if line != trimmed || strings.HasPrefix(trimmed, "#") {
			continue
		}
		key, value, found := strings.Cut(trimmed, ":")
		if !found {
			continue
		}
		fields[strings.TrimSpace(key)] = strings.Trim(strings.TrimSpace(value), `"'`)
	}
	return fields
}

// dateString renders a frontmatter date the way vault-cli's own JSON does:
// YYYY-MM-DD for a date-only value, RFC3339 for one carrying a time, nil when the
// field is absent or unparseable. A string rather than a timestamp because the
// board's urgency tiers compare the date-only form against today.
func dateString(date *libtime.DateOrDateTime) *string {
	if date == nil {
		return nil
	}
	rendered := date.String()
	if rendered == "" {
		return nil
	}
	return &rendered
}

// nonNilStrings returns values, or an empty non-nil slice, so a projection field
// serialises as [] rather than null.
func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// nonNilOpenQuestions is the same []-not-null guarantee for the Open Questions
// list.
func nonNilOpenQuestions(
	questions []domain.OpenQuestion,
) []domain.OpenQuestion {
	if questions == nil {
		return []domain.OpenQuestion{}
	}
	return questions
}

// openQuestionsFromContent parses a page body's Open Questions section into the
// projection's shape. It is the incremental path's equivalent of the page
// index's pre-parsed Entry.OpenQuestions, which the full build reuses rather than
// re-reading the body.
func openQuestionsFromContent(
	ctx context.Context,
	content domain.Content,
) ([]domain.OpenQuestion, error) {
	items, err := storage.ParseOpenQuestions(ctx, string(content))
	if err != nil {
		return nil, err
	}
	questions := make([]domain.OpenQuestion, 0, len(items))
	for _, item := range items {
		questions = append(
			questions,
			domain.OpenQuestion{Index: item.Index, Text: item.Question},
		)
	}
	return questions, nil
}

func (i *Index) buildGoals(
	ctx context.Context,
	pages pageindex.PageIndex,
	root string,
) ([]GoalItem, map[string]string, int, map[string]int, error) {
	dir := filepath.Join(root, i.cfg.GoalsDir)
	files, err := listMarkdownFiles(dir)
	if err != nil {
		return nil, nil, 0, nil, err
	}
	listed, err := pages.ListPages(ctx, root, i.cfg.GoalsDir)
	if err != nil {
		return nil, nil, 0, nil, err
	}

	goals := make([]GoalItem, 0, len(listed))
	invalid := make(map[string]string)
	byID := make(map[string]int, len(listed))

	readable := make(map[string]struct{}, len(listed))
	for _, page := range listed {
		readable[page.Name] = struct{}{}
	}
	warnings := 0
	for _, name := range files {
		if _, ok := readable[name]; ok {
			continue
		}
		warnings++
		invalid[slugify(name)] = "unparseable frontmatter"
		invalid[name] = "unparseable frontmatter"
	}

	for _, page := range listed {
		slug := slugify(page.Name)
		rawStatus := page.GetString("status")
		if rawStatus != "" {
			if err := domain.GoalStatus(rawStatus).Validate(ctx); err != nil {
				warnings++
				invalid[slug] = "unknown status " + rawStatus
				invalid[page.Name] = "unknown status " + rawStatus
				continue
			}
		}
		item := i.goalItem(page, root)
		idx := len(goals)
		goals = append(goals, item)
		registerGoalKeys(byID, item, idx)
	}

	return goals, invalid, warnings, byID, nil
}

// goalItem projects one goal page. Build and UpsertGoal share it so an upserted
// goal describes a page exactly as a built one does.
func (i *Index) goalItem(page *domain.Page, root string) GoalItem {
	themes := page.GetStringSlice("themes")
	if themes == nil {
		themes = []string{}
	}
	goal := domain.NewGoal(page.RawMap(), page.FileMetadata, page.Content)
	topics := goal.Topics()
	if topics == nil {
		topics = []string{}
	}
	objective := page.GetStringSlice("objective")
	if objective == nil {
		objective = []string{}
	}
	objectives := page.GetStringSlice("objectives")
	if objectives == nil {
		objectives = []string{}
	}
	id := page.GetString("goal_identifier")
	if id == "" {
		id = slugify(page.Name)
	}
	return GoalItem{
		ID:              id,
		Title:           page.Name,
		Path:            relPath(root, page.FilePath),
		Status:          page.GetString("status"),
		Phase:           page.GetString("phase"),
		PhaseSet:        page.Get("phase") != nil,
		Themes:          themes,
		Topics:          topics,
		MetricsSessions: metricsSessionIDs(goal.MetricsSessions()),
		Assignee:        page.Assignee(),
		Priority:        int(page.Priority()),
		Vault:           i.cfg.VaultName,
		Flag:            page.Flag(),
		FlagYAML:        flagYAML(page),
		Running:         page.GetBool("running"),
		// Presence, not value: `page.Get` returns nil for an absent key, so an
		// explicit `running: false` and a page with no `running` key stay
		// distinguishable. GetBool collapses both to false.
		RunningSet:      page.Get("running") != nil,
		SessionID:       page.ClaudeSessionID(),
		Role:            page.GetString("role"),
		Mode:            page.GetString("mode"),
		DeferDate:       page.GetString("defer_date"),
		Completed:       page.GetString("completed"),
		BlockedBy:       page.BlockedBy(),
		BlockedByScalar: domain.BlockedByIsScalar(page.Get("blocked_by")),
		BlockedByRaw:    blockedByRaw(page.Get("blocked_by")),
		PrioritySet:     page.Get("priority") != nil,
		FlagSetBy:       page.GetString("flag_set_by"),
		ApprovedAt:      page.GetString("approved_at"),
		Jira:            optionalString(page.GetString("jira")),
		Stopped:         page.GetBool("stopped"),
		StopDate:        page.GetTime("stop_date"),
		FlagSetAt:       page.GetTime("flag_set_at"),
		// The quiet-check exemption reason and the recorded attention card id,
		// projected from the same parsed page so managerquiet and the close path's
		// uncarded gate read them typed instead of from a frontmatter map.
		QuietCheckExempt: page.GetString("quiet_check_exempt"),
		CardID:           page.GetString("card_id"),
		ManagerLauncher:  page.GetString("manager_launcher"),
		Objective:        objective,
		Objectives:       objectives,
	}
}

func registerGoalKeys(byID map[string]int, item GoalItem, idx int) {
	byID[item.ID] = idx
	byID[item.Title] = idx
	byID[slugify(item.Title)] = idx
}

// topicItem projects one topic page; shared by Build and UpsertTopic.
func (i *Index) topicItem(page *domain.Page, root string) TopicItem {
	id := page.GetString("topic_identifier")
	if id == "" {
		id = slugify(page.Name)
	}
	goals := page.GetStringSlice("goals")
	if goals == nil {
		goals = []string{}
	}
	themes := page.GetStringSlice("themes")
	if themes == nil {
		themes = []string{}
	}
	topic := domain.NewTopic(page.RawMap(), page.FileMetadata, page.Content)
	return TopicItem{
		ID:              id,
		Title:           page.Name,
		Path:            relPath(root, page.FilePath),
		Status:          page.GetString("status"),
		Phase:           page.GetString("phase"),
		PhaseSet:        page.Get("phase") != nil,
		Goals:           goals,
		Themes:          themes,
		MetricsSessions: metricsSessionIDs(topic.MetricsSessions()),
		Assignee:        page.Assignee(),
		Priority:        int(page.Priority()),
		Vault:           i.cfg.VaultName,
		Flag:            page.Flag(),
		FlagYAML:        flagYAML(page),
		// RunningSet is presence, not value — see goalItem for why GetBool cannot
		// answer it.
		Running:         page.GetBool("running"),
		RunningSet:      page.Get("running") != nil,
		SessionID:       page.ClaudeSessionID(),
		Role:            page.GetString("role"),
		Mode:            page.GetString("mode"),
		DeferDate:       page.GetString("defer_date"),
		Completed:       page.GetString("completed"),
		BlockedBy:       page.BlockedBy(),
		BlockedByScalar: domain.BlockedByIsScalar(page.Get("blocked_by")),
		BlockedByRaw:    blockedByRaw(page.Get("blocked_by")),
		PrioritySet:     page.Get("priority") != nil,
		FlagSetBy:       page.GetString("flag_set_by"),
		ApprovedAt:      page.GetString("approved_at"),
		FlagSetAt:       page.GetTime("flag_set_at"),
		Jira:            optionalString(page.GetString("jira")),
		// Same fields GoalItem carries, for the same reason.
		QuietCheckExempt: page.GetString("quiet_check_exempt"),
		CardID:           page.GetString("card_id"),
		ManagerLauncher:  page.GetString("manager_launcher"),
		PageType:         page.GetString("page_type"),
	}
}

func registerTopicKeys(byID map[string]int, item TopicItem, idx int) {
	byID[item.ID] = idx
	byID[item.Title] = idx
	byID[slugify(item.Title)] = idx
}

// UpsertGoal applies one edited goal page in place, replacing the entry at the
// same Path or appending. It spares a full Build for a goal flag/unflag. A page
// the full build would reject (unknown status) is not indexed: its entry is
// dropped and recorded invalid, as Build would.
func (i *Index) UpsertGoal(ctx context.Context, page *domain.Page) {
	i.upsertGoalPage(ctx, page, nil)
}

// upsertGoalPage is UpsertGoal's body; a non-nil batch defers the mutation to
// the refresh tick's single commit.
func (i *Index) upsertGoalPage(ctx context.Context, page *domain.Page, batch *refreshBatch) {
	item := i.goalItem(page, i.cfg.VaultPath)
	rejected := false
	if item.Status != "" {
		rejected = domain.GoalStatus(item.Status).Validate(ctx) != nil
	}
	if batch != nil {
		batch.upsertGoal(page.Name, item, rejected)
		return
	}
	i.mu.Lock()
	goals := make([]GoalItem, 0, len(i.goals)+1)
	replaced := false
	for _, existing := range i.goals {
		if existing.Path == item.Path {
			replaced = true
			if !rejected {
				goals = append(goals, item)
			}
			continue
		}
		goals = append(goals, existing)
	}
	if !replaced && !rejected {
		goals = append(goals, item)
	}
	byID := make(map[string]int, len(goals)*3)
	for idx, goal := range goals {
		registerGoalKeys(byID, goal, idx)
	}
	invalid := make(map[string]string, len(i.invalidGoals)+2)
	for key, reason := range i.invalidGoals {
		invalid[key] = reason
	}
	slug := slugify(page.Name)
	_, wasInvalid := invalid[page.Name]
	if rejected {
		reason := "unknown status " + item.Status
		invalid[slug] = reason
		invalid[page.Name] = reason
		if !wasInvalid {
			i.goalWarnings++
		}
	} else if wasInvalid {
		delete(invalid, slug)
		delete(invalid, page.Name)
		if i.goalWarnings > 0 {
			i.goalWarnings--
		}
	}
	i.generation++
	i.goals = goals
	i.goalByID = byID
	i.invalidGoals = invalid
	i.mu.Unlock()

	// A rejected page is excluded from the index. When it replaced a previously
	// indexed row, the row just left the index, so the consumer must be told to
	// drop it; a rejected page that was never indexed announces nothing.
	switch {
	case rejected && replaced:
		i.publishChange(stream.Event{Kind: "goal", ID: item.ID, Path: item.Path, Deleted: true})
	case !rejected:
		i.publishChange(stream.Event{Kind: "goal", ID: item.ID, Path: item.Path, Item: item})
	}
}

// RemoveGoal removes the goal whose Path is path and announces the deletion.
func (i *Index) RemoveGoal(path string) (GoalItem, bool) {
	i.mu.Lock()
	i.forgetRemovedPathStatLocked(path)
	goals, removed, at := removeByPath(i.goals, func(g GoalItem) string { return g.Path }, path)
	if at < 0 {
		i.mu.Unlock()
		return GoalItem{}, false
	}
	byID := make(map[string]int, len(goals)*3)
	for idx, goal := range goals {
		registerGoalKeys(byID, goal, idx)
	}
	if clearInvalidEntry(i.invalidGoals, removed.Title) && i.goalWarnings > 0 {
		i.goalWarnings--
	}
	i.generation++
	i.goals = goals
	i.goalByID = byID
	i.mu.Unlock()

	i.publishChange(stream.Event{Kind: "goal", ID: removed.ID, Path: removed.Path, Deleted: true})
	return removed, true
}

// ClearInvalidTask drops the invalid-bookkeeping entry for a page that failed to
// parse, so a deleted invalid page stops being counted as a warning. It is the
// no-row counterpart of RemoveTask's own clearing.
func (i *Index) ClearInvalidTask(name string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if clearInvalidEntry(i.invalidTasks, name) && i.taskWarnings > 0 {
		i.taskWarnings--
	}
}

// ClearInvalidTopic is ClearInvalidTask for topics.
func (i *Index) ClearInvalidTopic(name string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if clearInvalidEntry(i.invalidTopics, name) && i.topicWarnings > 0 {
		i.topicWarnings--
	}
}

// ClearInvalidGoal is ClearInvalidTask for goals.
func (i *Index) ClearInvalidGoal(name string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if clearInvalidEntry(i.invalidGoals, name) && i.goalWarnings > 0 {
		i.goalWarnings--
	}
}

// clearInvalidEntry deletes the name and slug keys an invalid page was recorded
// under and reports whether anything was removed. The count is incremented once
// per page even though it records two keys, so the caller decrements once.
func clearInvalidEntry(invalid map[string]string, name string) bool {
	cleared := false
	for _, key := range []string{name, slugify(name)} {
		if _, present := invalid[key]; present {
			delete(invalid, key)
			cleared = true
		}
	}
	return cleared
}

// nonNilStringMap returns in, or an empty map when in is nil, so a published
// invalid map is never nil for a reader that ranges over it.
func nonNilStringMap(in map[string]string) map[string]string {
	if in == nil {
		return map[string]string{}
	}
	return in
}

// UpsertTopic applies one edited topic page in place, replacing the entry at the
// same Path or appending.
func (i *Index) UpsertTopic(_ context.Context, page *domain.Page) {
	i.upsertTopicPage(page, nil)
}

// upsertTopicPage is UpsertTopic's body; a non-nil batch defers the mutation to
// the refresh tick's single commit.
func (i *Index) upsertTopicPage(page *domain.Page, batch *refreshBatch) {
	item := i.topicItem(page, i.cfg.VaultPath)
	if batch != nil {
		batch.upsertTopic(page.Name, item)
		return
	}
	// A page that failed to parse is indexed now, so its warning entry has to go —
	// the counterpart of the refresh path's invalid marking, and the reason topics carry an invalid map
	// rather than a bare count.
	i.mu.Lock()
	topics := make([]TopicItem, 0, len(i.topics)+1)
	replaced := false
	for _, existing := range i.topics {
		if existing.Path == item.Path {
			replaced = true
			topics = append(topics, item)
			continue
		}
		topics = append(topics, existing)
	}
	if !replaced {
		topics = append(topics, item)
	}
	byID := make(map[string]int, len(topics)*3)
	for idx, topic := range topics {
		registerTopicKeys(byID, topic, idx)
	}
	if clearInvalidEntry(i.invalidTopics, page.Name) && i.topicWarnings > 0 {
		i.topicWarnings--
	}
	i.generation++
	i.topics = topics
	i.topicByID = byID
	i.mu.Unlock()

	i.publishChange(stream.Event{Kind: "topic", ID: item.ID, Path: item.Path, Item: item})
}

// RemoveTopic removes the topic whose Path is path and announces the deletion.
func (i *Index) RemoveTopic(path string) (TopicItem, bool) {
	i.mu.Lock()
	i.forgetRemovedPathStatLocked(path)
	topics, removed, at := removeByPath(i.topics, func(t TopicItem) string { return t.Path }, path)
	if at < 0 {
		i.mu.Unlock()
		return TopicItem{}, false
	}
	byID := make(map[string]int, len(topics)*3)
	for idx, topic := range topics {
		registerTopicKeys(byID, topic, idx)
	}
	i.generation++
	i.topics = topics
	i.topicByID = byID
	i.mu.Unlock()

	i.publishChange(stream.Event{Kind: "topic", ID: removed.ID, Path: removed.Path, Deleted: true})
	return removed, true
}

// QueryTasks returns the tasks matching filter, the current warning count and
// the index age in seconds.
//
// The attached vaults' rows are collected first and the combined slice is grown
// once: appending them one index at a time made the slice grow and copy through
// every capacity step on the full unfiltered list (0.75 s growslice + 0.39 s
// typedslicecopy over a 30 s driven load, measured 2026-12-20).
func (i *Index) QueryTasks(ctx context.Context, filter TaskFilter) ([]TaskItem, int, int64) {
	items, warnings, age, _ := i.queryTasksChecked(ctx, filter)
	return items, warnings, age
}

// QueryTasksChecked is QueryTasks plus whether every archived non-terminal row
// could be built across the served indexes. ok is false when the context is
// done or an archived page could not be read; the returned items then omit the
// archived rows that failed, so a caller that must never serve an incomplete
// list reads ok and fails closed.
func (i *Index) QueryTasksChecked(
	ctx context.Context,
	filter TaskFilter,
) ([]TaskItem, int, int64, bool) {
	return i.queryTasksChecked(ctx, filter)
}

// queryTasksChecked is the checked task query behind QueryTasks and
// QueryTasksChecked. ok is false when the context is done or an archived page
// could not be read; the returned items then omit the archived rows that
// failed.
func (i *Index) queryTasksChecked(
	ctx context.Context,
	filter TaskFilter,
) ([]TaskItem, int, int64, bool) {
	items, warnings, age, ok := i.queryOwnTasksChecked(ctx, filter)
	extras := i.attachedIndexes()
	if len(extras) == 0 {
		return items, warnings, age, ok
	}
	parts := make([][]TaskItem, 0, len(extras))
	total := len(items)
	for _, extra := range extras {
		extraItems, extraWarnings, extraAge, extraOK := extra.queryOwnTasksChecked(ctx, filter)
		ok = ok && extraOK
		parts = append(parts, extraItems)
		total += len(extraItems)
		warnings += extraWarnings
		age = max(age, extraAge)
	}
	items = slices.Grow(items, total-len(items))
	for _, part := range parts {
		items = append(items, part...)
	}
	return items, warnings, age, ok
}

// TaskPart is one index's share of a task list query: the rows one vault
// matched, the generation they were read at, and the index age that vault
// reported. The list handler caches each part's serialised JSON separately, so
// an index change in one vault re-encodes only that vault's rows instead of the
// whole merged list.
type TaskPart struct {
	Vault      string
	Generation uint64
	Items      []TaskItem
	AgeSeconds int64
}

// TaskParts returns one TaskPart per served index — the primary first, then
// each attached vault in order. Each part's rows and generation are read under
// that index's own read lock, so the generation a part carries always describes
// the rows it holds.
func (i *Index) TaskParts(ctx context.Context, filter TaskFilter) []TaskPart {
	extras := i.attachedIndexes()
	items, age, gen := i.queryOwnTasksWithGeneration(ctx, filter)
	parts := make([]TaskPart, 0, len(extras)+1)
	parts = append(parts, TaskPart{
		Vault:      i.cfg.VaultName,
		Generation: gen,
		Items:      items,
		AgeSeconds: age,
	})
	for _, extra := range extras {
		items, age, gen := extra.queryOwnTasksWithGeneration(ctx, filter)
		parts = append(parts, TaskPart{
			Vault:      extra.cfg.VaultName,
			Generation: gen,
			Items:      items,
			AgeSeconds: age,
		})
	}
	return parts
}

// queryOwnTasksWithGeneration is queryOwnTasks plus the generation the rows
// were read at, both under the same read lock so a concurrent change cannot
// pair old rows with a new generation.
func (i *Index) queryOwnTasksWithGeneration(
	ctx context.Context,
	filter TaskFilter,
) ([]TaskItem, int64, uint64) {
	i.mu.RLock()
	items := i.filterTasks(filter)
	entries := i.nonTerminalArchiveEntriesLocked()
	age := ageSeconds(i.verifiedAt)
	gen := i.generation
	archiveReady := i.archiveState == ArchiveReady
	i.mu.RUnlock()
	if !archiveReady {
		// Live rows stay served and the archive gap is named in excluded/warnings;
		// the generation stays real so a cached part is not invalidated for a gap
		// that does not change its rows (spec 003 Desired Behavior 4).
		return items, age, gen
	}
	if len(entries) > 0 {
		archived, failed, complete := i.archiveListItems(ctx, entries, filter)
		items = append(items, archived...)
		if (len(failed) > 0 || !complete) && ctx.Err() != nil {
			return items, age, 0
		}
	}
	return items, age, gen
}

// TaskPartVersion names one served index's row-set generation and index age
// without copying its rows. The list handler checks the per-part cache with
// these and reads a part's rows only when its entry is missing, so a cache hit
// costs one lock read instead of copying every matching row.
type TaskPartVersion struct {
	Vault      string
	Generation uint64
	GapVersion uint64
	AgeSeconds int64
}

// TaskPartVersions returns one TaskPartVersion per served index — the primary
// first, then each attached vault in order — reading only the generation and
// age under each index's own read lock.
func (i *Index) TaskPartVersions() []TaskPartVersion {
	extras := i.attachedIndexes()
	versions := make([]TaskPartVersion, 0, len(extras)+1)
	versions = append(versions, i.ownPartVersion())
	for _, extra := range extras {
		versions = append(versions, extra.ownPartVersion())
	}
	return versions
}

// ownPartVersion reads one index's generation and age under its read lock.
func (i *Index) ownPartVersion() TaskPartVersion {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return TaskPartVersion{
		Vault:      i.cfg.VaultName,
		Generation: i.generation,
		GapVersion: i.archiveGapVersion,
		AgeSeconds: ageSeconds(i.verifiedAt),
	}
}

// TaskPartRows returns the matching rows of the served index at position pos
// as the published immutable tasks slice plus the matching positions, the
// index age and the generation read under the same read lock. The slice is
// never mutated in place (Build and every upsert publish a fresh slice), so a
// caller may read it after the lock is released and encode outside the lock
// without copying every row. ok is false when pos names no served index.
func (i *Index) TaskPartRows(
	ctx context.Context,
	filter TaskFilter,
	pos int,
) ([]TaskItem, []int, int64, uint64, bool) {
	if pos < 0 {
		return nil, nil, 0, 0, false
	}
	target := i
	if pos > 0 {
		extras := i.attachedIndexes()
		if pos > len(extras) {
			return nil, nil, 0, 0, false
		}
		target = extras[pos-1]
	}
	target.mu.RLock()
	liveTasks := target.tasks
	indexes := target.matchingTaskIndexes(filter)
	entries := target.nonTerminalArchiveEntriesLocked()
	age := ageSeconds(target.verifiedAt)
	gen := target.generation
	archiveReady := target.archiveState == ArchiveReady
	target.mu.RUnlock()
	if !archiveReady {
		// The cached live rows stay served and the archive gap is named in
		// excluded/warnings per request; the task list never answers 503 because
		// of the archive (spec 003 Desired Behavior 4). Recovery bumps the
		// generation (retryArchiveScan), which invalidates this cached part.
		return liveTasks, indexes, age, gen, true
	}
	if len(entries) == 0 {
		return liveTasks, indexes, age, gen, true
	}
	archived, failed, complete := target.archiveListItems(ctx, entries, filter)
	if len(failed) > 0 || !complete {
		if ctx.Err() != nil {
			// A cancelled read is not a gap: do not cache a row set cut short.
			return nil, nil, 0, 0, false
		}
		// The readable rows stay cached and the unreadable archived entry is
		// named in excluded/warnings per request (archiveGaps bumps the
		// generation when the gap changes, invalidating this cached part).
		combined := make([]TaskItem, 0, len(liveTasks)+len(archived))
		combined = append(combined, liveTasks...)
		combined = append(combined, archived...)
		allIndexes := make([]int, 0, len(indexes)+len(archived))
		allIndexes = append(allIndexes, indexes...)
		for idx := range archived {
			allIndexes = append(allIndexes, len(liveTasks)+idx)
		}
		return combined, allIndexes, age, gen, true
	}
	if len(archived) == 0 {
		return liveTasks, indexes, age, gen, true
	}
	combined := make([]TaskItem, 0, len(liveTasks)+len(archived))
	combined = append(combined, liveTasks...)
	combined = append(combined, archived...)
	allIndexes := make([]int, 0, len(indexes)+len(archived))
	allIndexes = append(allIndexes, indexes...)
	for idx := range archived {
		allIndexes = append(allIndexes, len(liveTasks)+idx)
	}
	return combined, allIndexes, age, gen, true
}

// QueryTaskPart returns the matching rows of the served index at position pos
// in TaskPartVersions order (0 is the primary, then each attached vault), the
// index age and the generation read under the same read lock. ok is false when
// pos names no served index.
func (i *Index) QueryTaskPart(
	ctx context.Context,
	filter TaskFilter,
	pos int,
) ([]TaskItem, int64, uint64, bool) {
	if pos < 0 {
		return nil, 0, 0, false
	}
	target := i
	if pos > 0 {
		extras := i.attachedIndexes()
		if pos > len(extras) {
			return nil, 0, 0, false
		}
		target = extras[pos-1]
	}
	items, age, gen := target.queryOwnTasksWithGeneration(ctx, filter)
	return items, age, gen, true
}

// ExcludedTasks names every page this index dropped from the task set, with the
// reason it was dropped, narrowed to the given vaults. An empty vaults means
// every vault this index serves — the primary first, then each attached one.
//
// It exists because the bare warning count is not attributable. A page carrying
// an open status whose frontmatter fails to parse is excluded exactly like a
// completed page with a retired phase, and the API reported both as one integer,
// so an open task could vanish with nothing naming it. Measured 2026-12-11: an
// open `next` task was missing from 15,527 served titles behind `warnings: 46`.
func (i *Index) ExcludedTasks(vaults []string) []ExcludedPage {
	wanted := make(map[string]struct{}, len(vaults))
	for _, vault := range vaults {
		if vault != "" {
			wanted[vault] = struct{}{}
		}
	}
	include := func(vault string) bool {
		if len(wanted) == 0 {
			return true
		}
		_, ok := wanted[vault]
		return ok
	}
	var excluded []ExcludedPage
	i.mu.RLock()
	if include(i.cfg.VaultName) {
		excluded = append(excluded, excludedPagesOf(i.cfg.VaultName, i.invalidTasks)...)
		excluded = append(
			excluded,
			archiveExcludedPages(i.cfg.VaultName, i.archiveUnreadableList)...,
		)
	}
	i.mu.RUnlock()
	for _, extra := range i.attachedIndexes() {
		if !include(extra.cfg.VaultName) {
			continue
		}
		extra.mu.RLock()
		excluded = append(excluded, excludedPagesOf(extra.cfg.VaultName, extra.invalidTasks)...)
		excluded = append(
			excluded,
			archiveExcludedPages(extra.cfg.VaultName, extra.archiveUnreadableList)...,
		)
		extra.mu.RUnlock()
	}
	sort.Slice(excluded, func(a, b int) bool {
		if excluded[a].Vault != excluded[b].Vault {
			return excluded[a].Vault < excluded[b].Vault
		}
		return excluded[a].Name < excluded[b].Name
	})
	return excluded
}

// excludedPagesOf turns one index's invalid map into one row per excluded page.
// The map holds each page under its name AND its slug, so a reader counting rows
// must drop the slug duplicate or it reports two pages where the index dropped
// one. A page whose real name already is its slug is kept: only a key that
// differs from its own slug can be the duplicate.
func excludedPagesOf(vault string, invalid map[string]string) []ExcludedPage {
	keys := make([]string, 0, len(invalid))
	for key := range invalid {
		keys = append(keys, key)
	}
	slugOwner := make(map[string]string, len(keys))
	for _, key := range keys {
		if slug := slugify(key); slug != key {
			slugOwner[slug] = key
		}
	}
	excluded := make([]ExcludedPage, 0, len(keys))
	for _, key := range keys {
		if _, duplicated := slugOwner[key]; duplicated {
			continue
		}
		excluded = append(excluded, ExcludedPage{Vault: vault, Name: key, Reason: invalid[key]})
	}
	return excluded
}

// queryOwnTasksChecked answers the task query from this index alone, without
// the attached vaults: readable non-terminal archived rows are built on demand
// from the same source their entries came from and appended after the live
// rows. ok is false when the context is done or an archived page cannot be
// read; the returned items then hold the live rows only.
func (i *Index) queryOwnTasksChecked(
	ctx context.Context,
	filter TaskFilter,
) ([]TaskItem, int, int64, bool) {
	i.mu.RLock()
	items := i.filterTasks(filter)
	warnings := i.taskWarnings + i.archiveUnreadable
	age := ageSeconds(i.verifiedAt)
	entries := i.nonTerminalArchiveEntriesLocked()
	archiveReady := i.archiveState == ArchiveReady
	i.mu.RUnlock()
	if !archiveReady {
		// The archive gap is named by the list answer (excluded/warnings); the
		// live rows stay served, because the list must never answer 503 because
		// of the archive (spec 003 Desired Behavior 4).
		return items, warnings, age, false
	}
	if len(entries) > 0 {
		archived, failed, complete := i.archiveListItems(ctx, entries, filter)
		items = append(items, archived...)
		if len(failed) > 0 || !complete {
			glog.Warningf(
				"task list: %d archived non-terminal row(s) could not be read for vault %q",
				len(failed),
				i.cfg.VaultName,
			)
			return items, warnings + len(failed), age, false
		}
	}
	return items, warnings, age, true
}

// archiveGaps names the archive gap a list answer carries: while the archive is
// not ready the whole archive is unnamed, and each archived non-terminal page
// that could not be read is named by its path. The list must never go to 503
// because of the archive (spec 003 Desired Behavior 4 limits the closed answer
// to an id that is not among the live rows and to create/reopen; the
// constraints keep the live task path untouched), so a gap is reported in
// warnings/excluded instead of being silent. The probe runs once per
// archiveGeneration; later requests read the cached gap rows without touching
// the archived pages, and a cancelled pass leaves the recorded gap unchanged.
func (i *Index) archiveGaps(ctx context.Context, filter TaskFilter) []ExcludedPage {
	i.mu.RLock()
	state := i.archiveState
	gen := i.archiveGeneration
	if i.archiveGapReady && i.archiveGapForGeneration == gen {
		gaps := append([]ExcludedPage(nil), i.archiveGapExcluded...)
		i.mu.RUnlock()
		return gaps
	}
	entries := i.nonTerminalArchiveEntriesLocked()
	vault := i.cfg.VaultName
	tasksDir := i.cfg.TasksDir
	i.mu.RUnlock()

	var gaps []ExcludedPage
	complete := true
	switch {
	case state != ArchiveReady:
		reason := "archive index unavailable"
		if state == ArchiveNotLoaded {
			reason = "archive not scanned yet"
		}
		gaps = []ExcludedPage{{
			Vault:  vault,
			Name:   filepath.ToSlash(filepath.Join(tasksDir, "archive")),
			Reason: reason,
		}}
	case len(entries) > 0:
		_, failed, _ := i.archiveListItems(ctx, entries, filter)
		// archiveListItems reports complete=false for a failed entry as well as
		// for cancellation; only cancellation makes the failed list untrustworthy.
		complete = ctx.Err() == nil
		for _, entry := range failed {
			gaps = append(gaps, ExcludedPage{
				Vault:  vault,
				Name:   entry.Path,
				Reason: "archived page could not be read",
			})
		}
	}
	if !complete {
		// The pass did not finish: never clear or replace a recorded gap.
		return nil
	}
	key := archiveGapKey(gaps)
	i.mu.Lock()
	if i.archiveGeneration == gen {
		if !i.archiveGapReady || i.archiveGapKey != key {
			i.archiveGapKey = key
			i.archiveGapExcluded = gaps
			i.archiveGapReady = true
			i.archiveGapVersion++
		}
		i.archiveGapForGeneration = gen
		cached := append([]ExcludedPage(nil), i.archiveGapExcluded...)
		i.mu.Unlock()
		return cached
	}
	i.mu.Unlock()
	return gaps
}

// archiveGapKey is the stable signature of one gap row set: a change in vault,
// path or reason changes the signature and invalidates the cached list parts.
func archiveGapKey(gaps []ExcludedPage) string {
	parts := make([]string, 0, len(gaps))
	for _, gap := range gaps {
		parts = append(parts, gap.Vault+"\x00"+gap.Name+"\x00"+gap.Reason)
	}
	sort.Strings(parts)
	return strings.Join(parts, "\x01")
}

// ListExcluded names every row a list answer leaves out: the index's excluded
// pages plus the archive gaps (archive not ready, or an archived non-terminal
// page that could not be read). A gap is visible in warnings/excluded instead
// of failing the list or vanishing silently.
func (i *Index) ListExcluded(
	ctx context.Context,
	filter TaskFilter,
	vaults []string,
) []ExcludedPage {
	excluded := i.ExcludedTasks(vaults)
	wanted := make(map[string]struct{}, len(vaults))
	for _, vault := range vaults {
		if vault != "" {
			wanted[vault] = struct{}{}
		}
	}
	for _, target := range i.allIndexes() {
		if len(wanted) > 0 {
			if _, ok := wanted[target.cfg.VaultName]; !ok {
				continue
			}
		}
		excluded = append(excluded, target.archiveGaps(ctx, filter)...)
	}
	return excluded
}

// QueryTasksForList answers the task list without failing on an archive gap:
// live rows plus every readable archived non-terminal row, with the gap named in
// the returned excluded rows. The task list must never answer 503 because of the
// archive (spec 003 Desired Behavior 4 limits the closed answer to an id lookup
// and a create/reopen, and the constraints keep the live task path untouched).
func (i *Index) QueryTasksForList(
	ctx context.Context,
	filter TaskFilter,
	vaults []string,
) ([]TaskItem, []ExcludedPage, int64) {
	items, _, age, _ := i.queryTasksChecked(ctx, filter)
	return items, i.ListExcluded(ctx, filter, vaults), age
}

// allIndexes returns the primary index followed by every attached index.
func (i *Index) allIndexes() []*Index {
	return append([]*Index{i}, i.attachedIndexes()...)
}

// archiveExcludedPages turns one index's unreadable archived entries (the
// pre-sorted list, empty when there are none) into excluded-page rows, one per
// archived path.
func archiveExcludedPages(vault string, entries []ArchiveEntry) []ExcludedPage {
	if len(entries) == 0 {
		return nil
	}
	excluded := make([]ExcludedPage, 0, len(entries))
	for _, entry := range entries {
		excluded = append(excluded, ExcludedPage{
			Vault:  vault,
			Name:   entry.Path,
			Reason: "unreadable frontmatter",
		})
	}
	return excluded
}

func (i *Index) filterTasks(filter TaskFilter) []TaskItem {
	indexes := i.matchingTaskIndexes(filter)
	items := make([]TaskItem, 0, len(indexes))
	for _, idx := range indexes {
		items = append(items, i.tasks[idx])
	}
	return items
}

// matchingTaskIndexes returns the positions of the tasks matching filter, in
// slice order. The caller holds i.mu (read or write).
func (i *Index) matchingTaskIndexes(filter TaskFilter) []int {
	indexes := i.matchingIndexes(i.filterSets(filter))
	return i.filterTaskIndexes(indexes, filter)
}

// filterSets collects the lookup sets filter narrows by; matchingIndexes
// intersects them.
func (i *Index) filterSets(filter TaskFilter) []map[int]struct{} {
	sets := make([]map[int]struct{}, 0, 8)
	if filter.Assignee != "" {
		sets = append(sets, i.taskSets.assignee[filter.Assignee])
	}
	if filter.Vault != "" {
		sets = append(sets, i.taskSets.vault[filter.Vault])
	}
	if len(filter.Statuses) > 0 {
		sets = append(sets, i.unionStatuses(filter.Statuses))
	}
	if len(filter.Phases) > 0 {
		sets = append(sets, i.unionPhases(filter.Phases))
	}
	if filter.Goal != "" {
		sets = append(sets, i.taskSets.goal[goalKey(filter.Goal)])
	}
	if filter.Cluster != "" {
		sets = append(sets, i.taskSets.cluster[filter.Cluster])
	}
	if len(filter.TaskTypes) > 0 {
		sets = append(sets, i.unionTaskTypes(filter.TaskTypes))
	}
	if filter.ShortID != "" {
		sets = append(sets, i.taskSets.shortID[filter.ShortID])
	}
	return sets
}

// filterTaskIndexes applies the per-row predicates matchingIndexes cannot
// answer from lookup sets. The caller holds i.mu (read or write).
func (i *Index) filterTaskIndexes(indexes []int, filter TaskFilter) []int {
	if filter.UpdatedSince == nil && filter.Flag == nil && filter.Running == nil && !filter.DueNow {
		return indexes
	}
	matched := make([]int, 0, len(indexes))
	for _, idx := range indexes {
		if !updatedSince(i.tasks[idx], filter.UpdatedSince) {
			continue
		}
		if filter.Flag != nil && i.tasks[idx].Flag != *filter.Flag {
			continue
		}
		if filter.Running != nil && i.tasks[idx].Running != *filter.Running {
			continue
		}
		if filter.DueNow && !dueAt(i.tasks[idx], filter.Now) {
			continue
		}
		matched = append(matched, idx)
	}
	return matched
}

// dueAt reports whether a task is due at now: its defer_date is absent, or it has
// arrived. An absent defer_date is due by definition — nothing postpones the row.
func dueAt(item TaskItem, now time.Time) bool {
	if item.DeferDate == nil {
		return true
	}
	return !item.DeferDate.After(now)
}

// deferDate projects a task's defer_date to a *time.Time. An absent field is nil,
// which the due filter reads as "not postponed" rather than "unknown".
// managedByValue projects the page's `managed_by` to the single subject string
// the row carries. The field is written both as a scalar (`managed_by: '[[X]]'`)
// and as a one-item list (`managed_by:\n    - '[[X]]'`); GetString on the list
// shape yields Go's `%v` formatting of the slice, so the first list entry is
// taken instead.
func managedByValue(task *domain.Task) *string {
	switch typed := task.Get("managed_by").(type) {
	case nil:
		return nil
	case string:
		return optionalString(typed)
	case []any:
		if len(typed) == 0 {
			return nil
		}
		return optionalString(fmt.Sprintf("%v", typed[0]))
	case []string:
		if len(typed) == 0 {
			return nil
		}
		return optionalString(typed[0])
	default:
		return optionalString(fmt.Sprintf("%v", typed))
	}
}

// rawDeferDate returns the page's `defer_date` as the string a defer-date
// parser expects (see TaskItem.DeferDateRaw). Empty when the key is absent.
func rawDeferDate(task *domain.Task) string {
	if !slices.Contains(task.Keys(), "defer_date") {
		return ""
	}
	switch typed := task.Get("defer_date").(type) {
	case nil:
		// YAML parses both an explicit `null` and a bare `defer_date:` to nil;
		// the parsed map cannot tell them apart, so both read as "no defer".
		return ""
	case string:
		return typed
	case time.Time:
		return renderDeferInstant(typed)
	case libtime.DateOrDateTime:
		return renderDeferInstant(typed.Time())
	default:
		return fmt.Sprintf("%v", typed)
	}
}

// renderDeferInstant renders a parsed defer instant as date-only when it is a
// midnight value and RFC3339 otherwise.
func renderDeferInstant(t time.Time) string {
	if t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 && t.Nanosecond() == 0 {
		return t.Format("2006-01-02")
	}
	return t.Format(time.RFC3339)
}

// blockedByRaw returns the text of a legacy SCALAR `blocked_by` (the shape
// BlockedBy projects as an empty list), and "" for a list or absent value. A
// consumer that extracts `[[...]]` targets from the scalar reads it from here.
func blockedByRaw(raw any) string {
	if !domain.BlockedByIsScalar(raw) {
		return ""
	}
	if value, ok := raw.(string); ok {
		return value
	}
	return fmt.Sprintf("%v", raw)
}

// flagYAML reports whether the page's `flag:` is a strict YAML boolean true.
//
// It differs from page.Flag() (GetBool), which reads a quoted `"true"` as set
// and rejects `on`/`y`. This matches claude-supervisor's pkg.FlagAdmits(block,
// "task") truthiness: a parsed bool true, or an unquoted YAML-1.1 boolean string
// (`yes`/`on`/`y` and their capitalised spellings — a quoted `"true"` parses to
// the string "true", which is NOT in the set, so it reads false).
func flagYAML(page *domain.Page) bool {
	switch value := page.Get("flag").(type) {
	case bool:
		return value
	case string:
		switch value {
		case "yes", "Yes", "YES", "on", "On", "ON", "y", "Y":
			return true
		default:
			return false
		}
	default:
		return false
	}
}

// deferDateInvalid reports a non-empty `defer_date` the index could not parse.
func deferDateInvalid(task *domain.Task) bool {
	if !slices.Contains(task.Keys(), "defer_date") {
		return false
	}
	if task.Get("defer_date") == nil {
		return false
	}
	if raw, ok := task.Get("defer_date").(string); ok && strings.TrimSpace(raw) == "" {
		return false
	}
	return deferDate(task) == nil
}

// deferDate projects a task's defer_date to a *time.Time.
//
// A zone-less ISO datetime is read in the host zone, not time.Local: inside
// vault-api time.Local is UTC (bborbe/service's service.Main sets it), while a
// zone-less value is the operator's wall clock. Every other shape keeps
// vault-cli's parse.
func deferDate(task *domain.Task) *time.Time {
	if raw := rawDeferDate(task); isZoneLessDeferDate(raw) {
		return parseZoneLessDeferDate(raw, hostLocation())
	}
	d := task.DeferDate()
	if d == nil {
		return nil
	}
	t := time.Time(*d)
	return &t
}

// unionTaskTypes returns every task whose type is any one of types. It is a union
// rather than an intersection because the values are alternatives, not
// constraints: a caller asking for two types wants both populations, while the
// other filters still narrow by intersection.
func (i *Index) unionTaskTypes(types []string) map[int]struct{} {
	return unionIndexSets(types, i.taskSets.taskType)
}

// unionStatuses returns every task whose status is any one of statuses.
func (i *Index) unionStatuses(statuses []string) map[int]struct{} {
	return unionIndexSets(statuses, i.taskSets.status)
}

// unionPhases returns every task whose phase is any one of phases.
func (i *Index) unionPhases(phases []string) map[int]struct{} {
	return unionIndexSets(phases, i.taskSets.phase)
}

// unionIndexSets returns every task index present under any of values. It is the
// union the multi-value filters share, so status, phase and task_type cannot
// disagree about what "several values" means.
func unionIndexSets(values []string, byValue indexSet) map[int]struct{} {
	combined := make(map[int]struct{})
	for _, value := range values {
		for idx := range byValue[value] {
			combined[idx] = struct{}{}
		}
	}
	return combined
}

// matchingIndexes returns the task indexes present in every set, or all of them
// when no set was named. It walks the smallest set, so a narrow query costs the
// narrow set rather than the whole vault.
func (i *Index) matchingIndexes(sets []map[int]struct{}) []int {
	if len(sets) == 0 {
		indexes := make([]int, 0, len(i.tasks))
		for idx := range i.tasks {
			indexes = append(indexes, idx)
		}
		sort.Ints(indexes)
		return indexes
	}

	smallest := sets[0]
	for _, set := range sets[1:] {
		if len(set) < len(smallest) {
			smallest = set
		}
	}
	indexes := make([]int, 0, len(smallest))
	for idx := range smallest {
		matched := true
		for _, set := range sets {
			if _, found := set[idx]; !found {
				matched = false
				break
			}
		}
		if matched {
			indexes = append(indexes, idx)
		}
	}
	sort.Ints(indexes)
	return indexes
}

// updatedSince reports whether an item falls inside the time bound. A task whose
// page reported no modification time cannot be shown to be inside it, so it is
// excluded rather than guessed at — a silently included stale task is the
// failure a time filter exists to prevent.
func updatedSince(item TaskItem, since *time.Time) bool {
	if since == nil {
		return true
	}
	return item.UpdatedAt != nil && !item.UpdatedAt.Before(*since)
}

// QueryGoals returns every indexed goal, the warning count and the index age.
func (i *Index) QueryGoals() ([]GoalItem, int, int64) {
	items, warnings, age := i.queryOwnGoals()
	for _, extra := range i.attachedIndexes() {
		extraItems, extraWarnings, extraAge := extra.queryOwnGoals()
		items = append(items, extraItems...)
		warnings += extraWarnings
		age = max(age, extraAge)
	}
	return items, warnings, age
}

// queryOwnGoals answers the goal list from this index alone.
func (i *Index) queryOwnGoals() ([]GoalItem, int, int64) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return append([]GoalItem(nil), i.goals...), i.goalWarnings, ageSeconds(i.verifiedAt)
}

// QueryTopics returns every indexed topic, the warning count and the index age.
// The slice is never nil: a vault with no topics answers an empty JSON array,
// matching every other list endpoint, rather than null.
func (i *Index) QueryTopics() ([]TopicItem, int, int64) {
	items, warnings, age := i.queryOwnTopics()
	for _, extra := range i.attachedIndexes() {
		extraItems, extraWarnings, extraAge := extra.queryOwnTopics()
		items = append(items, extraItems...)
		warnings += extraWarnings
		age = max(age, extraAge)
	}
	return items, warnings, age
}

// queryOwnTopics answers the topic list from this index alone.
func (i *Index) queryOwnTopics() ([]TopicItem, int, int64) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return append([]TopicItem{}, i.topics...), i.topicWarnings, ageSeconds(i.verifiedAt)
}

// buildTopics projects the topic pages. A missing topic directory is not an
// error: a vault that has none simply serves an empty list, and failing the whole
// build over it would take the task read path down with it.
func (i *Index) buildTopics(
	ctx context.Context,
	pages pageindex.PageIndex,
	root string,
) ([]TopicItem, map[string]string, int, map[string]int, error) {
	if i.cfg.TopicsDir == "" {
		return []TopicItem{}, map[string]string{}, 0, map[string]int{}, nil
	}
	dir := filepath.Join(root, i.cfg.TopicsDir)
	files, err := listMarkdownFiles(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []TopicItem{}, map[string]string{}, 0, map[string]int{}, nil
		}
		return nil, nil, 0, nil, err
	}
	listed, err := pages.ListPages(ctx, root, i.cfg.TopicsDir)
	if err != nil {
		return nil, nil, 0, nil, err
	}

	readable := make(map[string]struct{}, len(listed))
	for _, page := range listed {
		readable[page.Name] = struct{}{}
	}
	invalid := map[string]string{}
	for _, name := range files {
		if _, ok := readable[name]; !ok {
			invalid[name] = "unparseable frontmatter"
		}
	}
	warnings := len(invalid)

	topics := make([]TopicItem, 0, len(listed))
	byID := make(map[string]int, len(listed))
	for _, page := range listed {
		topics = append(topics, i.topicItem(page, root))
		idx := len(topics) - 1
		registerTopicKeys(byID, topics[idx], idx)
	}
	return topics, invalid, warnings, byID, nil
}

// GetTask resolves one task by identifier or filename slug. found is false when
// the id is absent; invalid carries the exclusion reason for a file that was
// refused rather than served.
func (i *Index) GetTask(id string) (TaskItem, bool, string) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	if idx, ok := i.taskByID[id]; ok {
		return i.tasks[idx], true, ""
	}
	return TaskItem{}, false, i.invalidTasks[id]
}

// GetGoal resolves one goal by identifier or filename slug.
func (i *Index) GetGoal(id string) (GoalItem, bool, string) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	if idx, ok := i.goalByID[id]; ok {
		return i.goals[idx], true, ""
	}
	return GoalItem{}, false, i.invalidGoals[id]
}

// GetTopic resolves one topic by identifier or filename slug. There is no
// invalid-topic map: buildTopics does not refuse a page for an unknown status the
// way buildGoals does, so an unknown id is simply not found.
func (i *Index) GetTopic(id string) (TopicItem, bool) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	if idx, ok := i.topicByID[id]; ok {
		return i.topics[idx], true
	}
	return TopicItem{}, false
}

// HasVault reports whether this instance serves a vault with that name: the
// primary when it matches, otherwise an attached vault. The comparison is
// case-insensitive, matching every other vault-name lookup.
func (i *Index) HasVault(vault string) bool {
	if strings.EqualFold(vault, i.cfg.VaultName) {
		return true
	}
	for _, extra := range i.attachedIndexes() {
		if strings.EqualFold(extra.cfg.VaultName, vault) {
			return true
		}
	}
	return false
}

// GetGoalInVault resolves a goal id inside ONE named vault — the primary when
// the name matches it, otherwise the attached vault carrying that name — and
// returns the item with that vault's config so a caller can read the page from
// its own tree. found is false both for a vault this instance does not serve
// and for an id that vault does not hold; invalid carries that vault's
// frontmatter verdict for a page it refused to index.
func (i *Index) GetGoalInVault(vault, id string) (
	item GoalItem, cfg Config, invalid string, found bool,
) {
	if strings.EqualFold(vault, i.cfg.VaultName) {
		item, found, invalid = i.GetGoal(id)
		if !found {
			return GoalItem{}, Config{}, invalid, false
		}
		return item, i.cfg, "", true
	}
	for _, extra := range i.attachedIndexes() {
		if !strings.EqualFold(extra.cfg.VaultName, vault) {
			continue
		}
		item, found, invalid = extra.GetGoal(id)
		if !found {
			return GoalItem{}, Config{}, invalid, false
		}
		return item, extra.cfg, "", true
	}
	return GoalItem{}, Config{}, "", false
}

// GetTopicInVault resolves a topic id inside ONE named vault on the same terms
// as GetGoalInVault.
func (i *Index) GetTopicInVault(vault, id string) (
	item TopicItem, cfg Config, found bool,
) {
	if strings.EqualFold(vault, i.cfg.VaultName) {
		item, found = i.GetTopic(id)
		if !found {
			return TopicItem{}, Config{}, false
		}
		return item, i.cfg, true
	}
	for _, extra := range i.attachedIndexes() {
		if !strings.EqualFold(extra.cfg.VaultName, vault) {
			continue
		}
		item, found = extra.GetTopic(id)
		if !found {
			return TopicItem{}, Config{}, false
		}
		return item, extra.cfg, true
	}
	return TopicItem{}, Config{}, false
}

// GoalVaults returns every vault this instance serves that holds a goal with
// the given id, the primary first and then each attached vault in attach order.
// An empty result means no served vault holds the id. It is what an unqualified
// read answers its 409 candidates from, so the list is never a guess.
func (i *Index) GoalVaults(id string) []string {
	vaults := make([]string, 0, 2)
	if _, found, _ := i.GetGoal(id); found {
		vaults = append(vaults, i.cfg.VaultName)
	}
	for _, extra := range i.attachedIndexes() {
		if _, found, _ := extra.GetGoal(id); found {
			vaults = append(vaults, extra.cfg.VaultName)
		}
	}
	return vaults
}

// TopicVaults returns every vault this instance serves that holds a topic with
// the given id, on the same terms as GoalVaults.
func (i *Index) TopicVaults(id string) []string {
	vaults := make([]string, 0, 2)
	if _, found := i.GetTopic(id); found {
		vaults = append(vaults, i.cfg.VaultName)
	}
	for _, extra := range i.attachedIndexes() {
		if _, found := extra.GetTopic(id); found {
			vaults = append(vaults, extra.cfg.VaultName)
		}
	}
	return vaults
}

// Readiness reports whether the index is usable and how stale it is.
//
// Ready answers a narrower question than "did a build succeed once": it also
// requires both freshness signals to be inside the staleness window, so a pod
// whose index stopped being confirmed, or whose tree stopped being fetched from
// its remote, reports not-ready instead of serving stale data behind a green
// light. The two signals are separate because they fail independently: a rebuild
// can fail on a live tree, and a tree can freeze under a perfectly healthy loop.
func (i *Index) Readiness() Readiness {
	i.mu.RLock()
	indexAge := ageSeconds(i.verifiedAt)
	readiness := Readiness{
		Ready:           i.built && i.fresh(indexAge),
		Vault:           i.cfg.VaultName,
		IndexAgeSeconds: indexAge,
		Head:            i.head,
		ExportError:     i.exportErr,
		ExportHead:      i.exportHead,
		Warnings:        i.taskWarnings + i.goalWarnings + i.topicWarnings,
	}
	if treeAge, known := FetchAge(i.cfg.VaultPath); known {
		readiness.TreeAgeSeconds = &treeAge
		readiness.Ready = readiness.Ready && i.fresh(treeAge)
	}
	readiness.UnavailableVaults, readiness.IndexingVaults = i.unservedAttached()
	writeHealth := i.writeHealth
	i.mu.RUnlock()

	// Resolved after the lock is released on purpose: this shells out to git, and
	// holding the index read lock across a subprocess would stall every concurrent
	// read for the duration of the call. The head is re-read under the lock above,
	// so a rebuild landing in between can only make the reported lag conservative.
	readiness.RepoHead = ResolveHead(i.cfg.VaultPath)
	readiness.IndexLagging = readiness.RepoHead != "" &&
		readiness.Head != "" &&
		readiness.RepoHead != readiness.Head
	// A stalled git-rest write path is a separate signal, not a readiness
	// failure: vault-api runs one replica per vault with its index in memory, so
	// a 503 drains the only Service endpoint and turns a git-rest slowdown into
	// caller timeouts while the pod still serves reads. Ready keeps answering
	// the index/tree freshness question; the stall is reported in the body
	// (write_stall, write_stall_reason), on the vault_api_gitrest_write_stalled
	// gauge and as a warning log when it crosses the sustained threshold.
	if writeHealth != nil {
		stalled, reason := writeHealth.Stalled()
		if stalled {
			readiness.WriteStall = true
			readiness.WriteStallReason = reason
		}
		i.metrics.SetGitRestWriteStalled(stalled)
	}
	return readiness
}

// ReadinessFor reports the readiness of one named vault this instance serves:
// the primary when the name matches its own, otherwise the attached vault
// carrying that name. The bool is false when no served vault has that name, so
// a caller can answer a named read for an unknown vault without falling back to
// the primary. The name comparison is case-insensitive, matching the list
// queries and the named write lookup.
func (i *Index) ReadinessFor(vault string) (Readiness, bool) {
	if strings.EqualFold(vault, i.cfg.VaultName) {
		return i.Readiness(), true
	}
	for _, extra := range i.attachedIndexes() {
		if strings.EqualFold(extra.cfg.VaultName, vault) {
			return extra.Readiness(), true
		}
	}
	return Readiness{}, false
}

// Attach registers secondary vault indexes whose rows the list queries merge
// with this index's own. It is the multi-vault mode's only seam: lookups by id,
// writes and change events stay with this (the primary) vault, so a caller that
// never attaches anything — every cluster deployment — behaves exactly as before.
func (i *Index) Attach(extras ...*Index) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.attached = append(i.attached, extras...)
}

// VaultName is the vault this index reports on its rows.
func (i *Index) VaultName() string {
	return i.cfg.VaultName
}

// GoalsDir is the configured goals directory. It is exposed so a writer can
// resolve a goal's page path without threading the config through every caller.
func (i *Index) GoalsDir() string {
	return i.cfg.GoalsDir
}

// TopicsDir is the configured topics directory, on the same terms as GoalsDir.
func (i *Index) TopicsDir() string {
	return i.cfg.TopicsDir
}

// ObjectivesDir is the configured objectives directory, on the same terms as
// TopicsDir. Empty means the objectives read route is not mounted.
func (i *Index) ObjectivesDir() string {
	return i.cfg.ObjectivesDir
}

// DailyDir is the configured daily-note directory, on the same terms as
// GoalsDir. Empty means the daily-note write route is not mounted.
func (i *Index) DailyDir() string {
	return i.cfg.DailyDir
}

// DecisionsDir is the configured decision-record directory, on the same terms as
// DailyDir. Empty means the decisions read route is not mounted.
func (i *Index) DecisionsDir() string {
	return i.cfg.DecisionsDir
}

// IndexedVaults names every vault this instance serves — the primary first,
// then each attached vault in attach order. It is the coverage signal a
// consumer joins against its own configured set: a list query cannot express
// coverage, because a vault this instance does not index and a vault it does
// index but which has no matching rows both answer with an empty list.
//
// It is the CONFIGURED set, not a liveness claim. An attached vault whose last
// build failed still appears here — its last-good rows keep being merged into
// the list queries — and so does one still waiting for its first build, which has
// no rows yet. A consumer that needs "served and fresh" must also read
// Readiness().UnavailableVaults and Readiness().IndexingVaults. Names are as configured and may repeat if two
// indexes share a VaultName; a caller joining them into a set is unaffected.
//
// It reads the attached list through attachedIndexes, so a caller never holds
// this index's lock while it walks another index's config.
func (i *Index) IndexedVaults() []string {
	extras := i.attachedIndexes()
	names := make([]string, 0, len(extras)+1)
	names = append(names, i.cfg.VaultName)
	for _, extra := range extras {
		names = append(names, extra.cfg.VaultName)
	}
	return names
}

// Assignees returns every distinct assignee across this index and its attached
// vaults, sorted, plus whether any task carries no assignee. It reads the same
// rows the task list does, so the board's assignee dropdown can be built without
// holding every row: a name a `?assignee=` filter could match is a name this
// returns, including names that appear only on completed or aborted rows.
func (i *Index) Assignees(vaults []string) ([]string, bool) {
	seen := map[string]struct{}{}
	hasUnassigned := false
	i.collectAssignees(seen, &hasUnassigned, vaults)
	for _, extra := range i.attachedIndexes() {
		extra.collectAssignees(seen, &hasUnassigned, vaults)
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, hasUnassigned
}

// collectAssignees adds one index's assignees to seen, narrowed to vaults when
// the caller named any. The empty assignee is reported through hasUnassigned
// rather than as a name, because it is not a person a filter can select.
func (i *Index) collectAssignees(seen map[string]struct{}, hasUnassigned *bool, vaults []string) {
	i.mu.RLock()
	defer i.mu.RUnlock()
	for _, task := range i.tasks {
		if !matchesAnyVault(task.Vault, vaults) {
			continue
		}
		if task.Assignee == "" {
			*hasUnassigned = true
			continue
		}
		seen[task.Assignee] = struct{}{}
	}
}

// matchesAnyVault reports whether v is one of vaults, case-insensitively, or
// whether vaults is empty. The folding matches how the board's display names
// relate to vault-api's raw vault names.
func matchesAnyVault(v string, vaults []string) bool {
	if len(vaults) == 0 {
		return true
	}
	for _, want := range vaults {
		if strings.EqualFold(v, want) {
			return true
		}
	}
	return false
}

// GetAttachedTask resolves id in the attached vaults, in attach order, and
// returns the task with the config of the vault that holds it, so the caller can
// read the page from that vault's own tree.
//
// ⚠️ It resolves by id alone, which is ambiguous when two vaults hold the same
// identifier, so it serves the READ that follows a list row. A write names its
// vault and resolves through GetAttachedTaskInVault instead.
//
// A miss is fail-closed: when an attached vault's archive is not ready, or a
// matching archived page is unreadable or cannot be read, invalid carries a
// non-empty reason and found is false, so a caller never mistakes "cannot tell"
// for "no such task".
func (i *Index) GetAttachedTask(
	ctx context.Context,
	id string,
) (TaskItem, Config, string, bool) {
	extras := i.attachedIndexes()
	if item, cfg, invalid, found := attachedLiveTask(extras, id); found || invalid != "" {
		return item, cfg, invalid, found
	}
	return attachedArchivedTask(ctx, extras, id)
}

// attachedLiveTask resolves id against the attached vaults' live rows in attach
// order. invalid carries the first frontmatter verdict so a caller never sees a
// broken live page as free.
func attachedLiveTask(extras []*Index, id string) (TaskItem, Config, string, bool) {
	invalid := ""
	var invalidCfg Config
	for _, extra := range extras {
		item, found, verdict := extra.GetTask(id)
		if found {
			return item, extra.cfg, "", true
		}
		if verdict != "" && invalid == "" {
			invalid, invalidCfg = verdict, extra.cfg
		}
	}
	if invalid != "" {
		return TaskItem{}, invalidCfg, invalid, false
	}
	return TaskItem{}, Config{}, "", false
}

// attachedArchivedTask resolves id against the attached vaults' archive tables.
// A vault whose archive is not ready, or a matching archived page that is
// unreadable or cannot be read, is a fail-closed miss with a reason rather than
// a silent "not found".
func attachedArchivedTask(
	ctx context.Context,
	extras []*Index,
	id string,
) (TaskItem, Config, string, bool) {
	miss := ""
	for _, extra := range extras {
		entry, state, found := extra.LookupArchivedTask(id)
		if state != ArchiveReady {
			if miss == "" {
				miss = "archive_index_unavailable"
			}
			continue
		}
		if !found {
			continue
		}
		if entry.Unreadable {
			if miss == "" {
				miss = "unreadable frontmatter"
			}
			continue
		}
		if item, ok := extra.archivedTaskItemFromEntry(ctx, entry); ok {
			return item, extra.cfg, "", true
		}
		if miss == "" {
			miss = "the archived page could not be read"
		}
	}
	if miss != "" {
		return TaskItem{}, Config{}, miss, false
	}
	return TaskItem{}, Config{}, "", false
}

// GetAttachedTaskInVault resolves id inside the ONE named attached vault and
// returns that vault's config, so a caller can read and write the page in its
// own tree.
//
// It is the write-side lookup. A write must name its vault: the same task
// identifier can exist in two vaults, and resolving by id alone would land the
// write in whichever vault the attach order happens to put first — the one
// mistake a write must never make. found is false both for a vault name this
// instance does not serve and for an id that vault does not hold, so a caller
// cannot mistake a typo'd vault for the primary; it must not fall back there in
// either case. invalid carries the attached index's own frontmatter verdict, so
// a write answers 422 exactly as it does for the primary vault.
//
// The name comparison is case-insensitive, matching the list queries: a caller
// that derives the name from a config key sends the title-cased spelling, and the
// reads it already makes succeed with it.
func (i *Index) GetAttachedTaskInVault(ctx context.Context, vault, id string) (
	item TaskItem, cfg Config, invalid string, found bool,
) {
	for _, extra := range i.attachedIndexes() {
		if !strings.EqualFold(extra.cfg.VaultName, vault) {
			continue
		}
		if foundItem, ok, invalidFrontmatter := extra.GetTask(id); ok {
			return foundItem, extra.cfg, "", true
		} else if invalidFrontmatter != "" {
			return TaskItem{}, Config{}, invalidFrontmatter, false
		}
		entry, state, archived := extra.LookupArchivedTask(id)
		if state != ArchiveReady {
			return TaskItem{}, extra.cfg, "archive_index_unavailable", false
		}
		if archived {
			if entry.Unreadable {
				return TaskItem{}, extra.cfg, "unreadable frontmatter", false
			}
			if item, ok := extra.archivedTaskItemFromEntry(ctx, entry); ok {
				return item, extra.cfg, "", true
			}
			return TaskItem{}, extra.cfg, "the archived page could not be read", false
		}
		return TaskItem{}, Config{}, "", false
	}
	return TaskItem{}, Config{}, "", false
}

// AttachedIndexes returns a copy of the attached vault indexes in attach order.
func (i *Index) AttachedIndexes() []*Index {
	return i.attachedIndexes()
}

// VaultIndex returns the index serving the named vault: the primary when the
// name matches it, otherwise the attached vault carrying that name. The name
// comparison is case-insensitive, matching every other vault-name lookup.
func (i *Index) VaultIndex(vault string) (*Index, bool) {
	if strings.EqualFold(vault, i.cfg.VaultName) {
		return i, true
	}
	for _, extra := range i.attachedIndexes() {
		if strings.EqualFold(extra.cfg.VaultName, vault) {
			return extra, true
		}
	}
	return nil, false
}

// Config returns a copy of the configuration this index was built for.
func (i *Index) Config() Config {
	return i.cfg
}

// attachedIndexes snapshots the attached list under the lock, so a query never
// holds this index's lock while it reads another index.
func (i *Index) attachedIndexes() []*Index {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return append([]*Index(nil), i.attached...)
}

// unservedAttached names every attached vault whose rows are missing or frozen,
// split by whether anything went wrong: unavailable vaults failed their last build
// or were denied their last page scan, indexing vaults are still waiting for their
// first build. Called under i.mu's read lock, so it reads i.attached directly and
// asks each attached index for its own state through that index's own lock.
func (i *Index) unservedAttached() (unavailable []string, indexing []string) {
	for _, extra := range i.attached {
		extra.mu.RLock()
		built, failed := extra.built, extra.buildFailed || extra.scanUnavailable
		extra.mu.RUnlock()
		switch {
		case failed:
			unavailable = append(unavailable, extra.cfg.VaultName)
		case !built:
			indexing = append(indexing, extra.cfg.VaultName)
		}
	}
	return unavailable, indexing
}

// fresh reports whether one age is inside the staleness window. A zero
// StaleAfter disables the rule, which is the local-run case: a caller serving a
// tree nothing fetches has no remote-freshness claim to make, and inventing one
// would make every local instance report not-ready.
func (i *Index) fresh(ageSeconds int64) bool {
	limit := int64(i.cfg.StaleAfter.Seconds())
	if limit <= 0 {
		return true
	}
	return ageSeconds <= limit
}

// Head returns the working-tree commit the current index was built from.
func (i *Index) Head() string {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.head
}

// LiveLocks returns the primary index's live lock rows at now, sorted by path.
// Only rows whose lock_id is non-empty are considered; a row whose
// lock_valid_until is absent or unparseable is live (fail closed). lock_keys is
// always non-nil. It reads only this index's own task slice — never attached
// vaults, git-rest or disk.
func (i *Index) LiveLocks(now time.Time) []LockItem {
	i.mu.RLock()
	defer i.mu.RUnlock()
	locks := make([]LockItem, 0)
	for _, task := range i.tasks {
		if !LockLive(task.LockID, task.LockValidUntil, now) {
			continue
		}
		keys := make([]string, len(task.LockKeys))
		copy(keys, task.LockKeys)
		locks = append(locks, LockItem{
			TaskID:         task.ID,
			Title:          task.Title,
			Path:           task.Path,
			LockCluster:    task.LockCluster,
			LockJob:        task.LockJob,
			LockID:         task.LockID,
			LockValidUntil: task.LockValidUntil,
			LockKeys:       keys,
		})
	}
	sort.Slice(locks, func(a, b int) bool {
		return locks[a].Path < locks[b].Path
	})
	return locks
}

// LastConfirmed returns the instant the index was last confirmed to match the
// working tree — the instant index_age_seconds counts from. Zero before the
// first build.
func (i *Index) LastConfirmed() time.Time {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.verifiedAt
}

// IndexedHead returns the commit the index CONTENT corresponds to — the base the
// changed-set refresh diffs from. Empty means no build has published yet.
func (i *Index) IndexedHead() string {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.indexedHead
}

// idleFingerprintBackstop bounds how long a recorded fingerprint may vouch for
// the tree without a fresh diff. A page edited in a way that preserves its
// mtime and size (and so moves no fingerprint field) would otherwise be skipped
// forever; after this interval Idle() answers false and the loop runs a real
// diff, bounding staleness to the backstop.
const idleFingerprintBackstop = 10 * time.Minute

// Idle reports whether the working tree's page directories carry the fingerprint
// the last changed-set refresh applied, so a refresh tick can skip its diff even
// when HEAD has moved since. It is false until a refresh has recorded a
// fingerprint — a warm start from a snapshot, or a build with no refresh yet,
// must still run one diff — and false once the recorded fingerprint is older
// than idleFingerprintBackstop, so a change the fingerprint cannot see is
// picked up by a real diff within that bound.
//
// The fingerprint is what makes the skip independent of HEAD: on a git-ai-sync
// vault a commit moves HEAD every few seconds while the tree it committed is
// already indexed, so a HEAD comparison (`IndexedHead() == HEAD`) is false on
// most ticks and never skips. Comparing the page directories instead asks the
// question that matters — has anything been written since the last refresh.
func (i *Index) Idle(ctx context.Context) bool {
	idle, err := i.IdleContext(ctx)
	if err != nil {
		return false
	}
	return idle
}

// IdleContext is Idle under a deadline: the fingerprint walk stops when ctx is
// done and reports ctx.Err() instead of comparing a partial walk. A caller that
// hits the deadline knows the tree state is unknown for this tick.
func (i *Index) IdleContext(ctx context.Context) (bool, error) {
	idle, _, _, err := i.IdleContextFingerprint(ctx)
	return idle, err
}

// IdleContextFingerprint is IdleContext returning the fingerprint it walked
// (fpSet true) so a caller that goes on to RefreshChanged reuses it instead of
// walking the page directories a second time in the same tick. fpSet is false
// when the check returned without walking (no recorded fingerprint, or the
// recorded one is past idleFingerprintBackstop): the caller must then walk
// itself.
func (i *Index) IdleContextFingerprint(ctx context.Context) (bool, Fingerprint, bool, error) {
	i.mu.RLock()
	fp, at, ok := i.appliedFingerprint, i.appliedFingerprintAt, i.appliedFingerprintSet
	now := i.clock.Now().Time()
	i.mu.RUnlock()
	if !ok || now.Sub(at) >= idleFingerprintBackstop {
		return false, Fingerprint{}, false, nil
	}
	current, err := PageFingerprintContext(ctx, i.cfg)
	if err != nil {
		return false, Fingerprint{}, false, err
	}
	return current == fp, current, true, nil
}

// IdleWith is Idle against a fingerprint the caller already computed. The
// attached refresh tick computes the page-directory fingerprint once (under
// refreshTickDeadline) and uses it both for the skip decision and, when the
// tick does not skip, as the pre-scan fingerprint attachedTick records —
// instead of walking the directories twice per tick.
func (i *Index) IdleWith(fp Fingerprint) bool {
	i.mu.RLock()
	applied, at, ok := i.appliedFingerprint, i.appliedFingerprintAt, i.appliedFingerprintSet
	now := i.clock.Now().Time()
	i.mu.RUnlock()
	if !ok || now.Sub(at) >= idleFingerprintBackstop {
		return false
	}
	return fp == applied
}

// RememberFingerprint records the fingerprint the index content now corresponds
// to, so the next tick's Idle check can tell an unchanged tree from a changed
// one without spawning git. It must be the fingerprint captured BEFORE the tick
// read the pages: a write that lands while the tick applies therefore leaves a
// mismatch on the next tick and is applied there, instead of being silently
// folded into the recorded value.
//
// Both refresh paths call it: RefreshChanged after applying its diff, and the
// attached loop's incremental tick after applying its page changes — the latter
// does not go through RefreshChanged (that runs only on the 10-minute backstop),
// so without this call the attached idle skip would stay false until the
// backstop and never fire.
func (i *Index) RememberFingerprint(fp Fingerprint) {
	i.mu.Lock()
	i.appliedFingerprint = fp
	i.appliedFingerprintAt = i.clock.Now().Time()
	i.appliedFingerprintSet = true
	i.mu.Unlock()
}

// MarkHeadCurrent records head as the commit the index content corresponds to
// for readiness purposes, without moving the diff base (indexedHead). The idle
// skip calls it: the working-tree fingerprint proves nothing was written since
// the last refresh, so the index content already matches HEAD even though a
// commit moved it — without this, /readiness would report index_lagging on
// every skipped tick while the index is current.
func (i *Index) MarkHeadCurrent(head string) {
	i.mu.Lock()
	i.head = head
	i.mu.Unlock()
}

// markRefreshed records that the changed-set refresh brought the index up to the
// content of head. It is written only after every path in the set was applied, so
// an interrupted refresh leaves the previous base in place and re-diffs it.
//
// Both heads move: indexedHead is the base the next diff starts from, and head is
// what Readiness reports as "the commit the index was built from". Advancing only
// the first made /readiness report index_lagging forever after the first refresh,
// because it compared an old head against the repository's current one while the
// index was in fact current.
//
// It also clears an unbuilt mark left by an earlier failed build. Without that, a
// pod whose only failure was one build would answer not-ready forever even though
// the diff kept it current.
func (i *Index) markRefreshed(head string) {
	i.mu.Lock()
	i.indexedHead = head
	i.head = head
	i.built = true
	i.buildFailed = false
	i.mu.Unlock()
	// Verify restamps verifiedAt under its own lock, so a refresh adds no second
	// time source to this file: the index is confirmed against the tree at this
	// moment, which is exactly what Verify records.
	i.Verify()
}

func ageSeconds(at time.Time) int64 {
	if at.IsZero() {
		return 0
	}
	return int64(time.Since(at).Seconds())
}

func listMarkdownFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		names = append(names, strings.TrimSuffix(entry.Name(), ".md"))
	}
	return names, nil
}

// Slugify derives the path-based identifier: lowercase, runs of spaces,
// underscores and hyphens collapse to one hyphen, and every other character is
// dropped. "Broken Frontmatter Probe" becomes "broken-frontmatter-probe".
func Slugify(name string) string {
	return slugify(name)
}

// slugify derives the path-based identifier: lowercase, runs of spaces,
// underscores and hyphens collapse to one hyphen, and every other character is
// dropped. "Broken Frontmatter Probe" becomes "broken-frontmatter-probe".
func slugify(name string) string {
	var builder strings.Builder
	previousDash := false
	for _, char := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case char >= 'a' && char <= 'z', char >= '0' && char <= '9':
			builder.WriteRune(char)
			previousDash = false
		case char == ' ' || char == '-' || char == '_' || char == '/':
			if !previousDash && builder.Len() > 0 {
				builder.WriteRune('-')
				previousDash = true
			}
		}
	}
	return strings.Trim(builder.String(), "-")
}

func relPath(vaultPath, filePath string) string {
	rel, err := filepath.Rel(vaultPath, filePath)
	if err != nil {
		return filepath.ToSlash(filePath)
	}
	return filepath.ToSlash(rel)
}

func optionalString(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func goalKey(value string) string {
	return strings.TrimSpace(strings.Trim(strings.TrimSpace(value), "[]"))
}

// newBuildPageIndex returns a fresh vault-cli metadata page index over store.
// Each Build gets its own, so a rebuild always reads the tree as it is now and
// carries no snapshot over from an earlier one; per-request body reads keep
// going through store's ReadPage, never through this index.
func newBuildPageIndex(store storage.PageStorage) pageindex.PageIndex {
	idx := pageindex.NewPageIndex(
		pageindex.NewPageReader(store),
		pageindex.NewDirectoryLister(),
		libtime.NewCurrentDateTime(),
		libtime.NewWaiterDuration(),
		nil,
	)
	pageindex.SetWarnf(idx, glog.Warningf)
	return idx
}
