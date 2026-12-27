// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/maphash"
	"math"
	"net/http"
	"net/url"
	"reflect"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang/glog"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

const (
	// listCacheMaxEntries bounds how many distinct list-query parts one handler
	// keeps serialised. One query holds one entry per served index (10 at the
	// current vault set), so this leaves room for roughly 25 distinct queries
	// while an adversarial query set cannot grow the map without bound.
	listCacheMaxEntries = 256
	// listCacheMaxEntryBytes caps one cached part. A full unfiltered task list at
	// the current corpus (68k rows across 10 vaults) is ~76 MB; its largest part
	// (private-agent, 38k rows) is ~42 MB, so the former 32 MiB cap skipped the
	// whole response and every request re-ran QueryTasks + json.Marshal (~0.37 s
	// CPU per request, measured 2026-12-20 under the pinned driven load). 128 MiB
	// holds the largest part with headroom while remaining bounded.
	listCacheMaxEntryBytes = 128 << 20
	// listCacheMaxTotalBytes bounds the memory all cached entries together hold
	// when the process has no Go memory limit. It exceeds the per-entry cap so
	// one large part does not evict the small polled queries.
	//
	// With a memory limit set the part cache holds at most listCacheLimitShare
	// percent of it instead: the row cache (128 MiB) and the document cache
	// (128 MiB) were sized to their working sets (the row budget was 256 MiB
	// and the document budget 512 MiB before the 2026-12-25 cut), so the three
	// response caches together took 960 MiB of a 1 GiB GOMEMLIMIT — the live
	// heap sat at the limit and the collector never idled (measured 2026-12-25
	// on v0.97.0: heap 900 MB, 3.5 GC/s, gcBgMarkWorker 91 % of one core). The
	// part cache is derived data rebuilt from the row cache, so it is the cache
	// that yields.
	listCacheMaxTotalBytes = 192 << 20
	// listCacheLimitShare is the share of the process memory limit the part
	// cache may hold when a limit is set. 10 % of 1 GiB (≈102 MiB) holds the
	// largest part (~42 MB) while keeping the response caches plus the ~250 MB
	// index well under the limit so the collector has headroom again.
	listCacheLimitShare = 10
	// listCacheMaxRowBytes bounds the per-row JSON bytes kept for reuse across
	// part rebuilds, counting each row's key and header as well as its body. A
	// vault generation bump rebuilds the part; rows whose content did not change
	// reuse their encoded bytes, so only the changed rows are marshalled. The
	// bound was 256 MiB from 2026-12-24 (task card f83d6f47f849c353426e81f3c2a4b5c5),
	// which held the full-row and projected row sets of the current corpus
	// (71,864 rows across 10 vaults; full-row sets alone ≈ 79 MB) together; the
	// operator cut it to 128 MiB on 2026-12-25 (card
	// f22846e5f8196295ea6c5668cb905fbe) to restore GC headroom under the 1 GiB
	// GOMEMLIMIT: with the row cache at 301 MB (214.71 MB bodies + 86.53 MB
	// row-set maps) the live heap sat at 871.82 MB and the GC ran 6.0
	// collections a second. 128 MiB still holds the full-row set (~79 MB
	// bodies) and part of a projection; a set that no longer fits is re-encoded
	// on its next rebuild.
	listCacheMaxRowBytes = 128 << 20
	// listCacheMaxRowSets bounds how many distinct row sets the cache keeps —
	// one per (vault position, projection) — so a stream of tiny sets cannot
	// grow the map without bound even when their bytes fit the budget.
	listCacheMaxRowSets = 256
	// rowCacheEntryOverhead charges each cached row for its map slot — the
	// key's string header, the cachedRow value and the map's bucket overhead —
	// so the byte budget reflects the memory the row cache actually holds.
	// Measured on v0.98.0 (2026-12-25): the row-set maps alone held 103.94 MB
	// (the make(map[string]cachedRow, len(indexes)+len(previous)) allocation)
	// while the 64-byte charge left ~58 MB of it uncounted; a 200k-entry
	// map[string]cachedRow measures ~195 B/entry including a 37-byte key, so
	// ~121 B/row of map structure remains once the path string is shared with
	// the index. 128 covers that with headroom, so the 128 MiB row budget holds
	// the rows the budget actually pays for instead of ~365 MB of real memory.
	rowCacheEntryOverhead = 128
	// updatedAtFieldName is the one served field the content hash excludes: the
	// git-export build stamps every row with one shared extraction time as
	// UpdatedAt, so hashing it would re-encode every row on every rebuild.
	updatedAtFieldName = "updated_at"
)

// listCache memoises the serialised items of one task list query, keyed on the
// query and the index version the items were built from. A hit skips both the
// row projection and the JSON encoding of every row, which is where a polled list
// spends its CPU. The envelope fields that move without a row change
// (index_age_seconds) are written fresh on every request, so a hit is as fresh as
// an uncached read for everything the index version does not cover.
type listCache struct {
	mu            sync.RWMutex
	entries       map[string]listCacheEntry
	order         []string
	totalBytes    int
	maxEntryBytes int
	maxTotalBytes int
	// current is the generation each served index position is at. retain
	// records it on every list request and drops entries whose generation is
	// not the current one: a superseded body can never be served again (get
	// requires the exact version) and retaining it would keep up to the whole
	// cache budget alive after a refresh.
	current map[int]uint64

	// flightsMu guards flights, the in-progress encodes keyed by part key. A
	// page change invalidates a vault's part and every request arriving before
	// the first encode finishes used to encode the same rows again; a miss now
	// joins the flight for its part key and generation instead.
	flightsMu sync.Mutex
	flights   map[string]*listFlight

	// rowsMu guards rowSets, rowOrder, rowTotalBytes, rowSeed and
	// rowSeedReady. A part rebuild reuses the encoded bytes of every row whose
	// content did not change, so only the changed rows are marshalled. A stored
	// rowSet is immutable: a rebuild builds a new map and replaces the entry, so
	// a reader may hold the previous map without the lock.
	rowsMu        sync.Mutex
	rowSets       map[string]*rowSet
	rowOrder      []string
	rowTotalBytes int
	maxRowBytes   int
	maxRowSets    int
	rowSeed       maphash.Seed
	rowSeedReady  bool
	// rowMarshals and rowReuses count the rows encoded and the rows served from
	// the row cache, so tests can observe reuse.
	rowMarshals atomic.Int64
	rowReuses   atomic.Int64

	// superseded holds the last snapshot dropped from entries, keyed by part
	// key, so the next generation can splice only the changed rows into the
	// previous body instead of walking every row. Guarded by mu, bounded by
	// supersededOrder and supersededBytes.
	superseded      map[string]*partSnapshot
	supersededOrder []string
	supersededBytes int
	// partRebuilds and partSplices count full part rebuilds (every row walked)
	// and incremental updates (only changed rows re-encoded), so tests can
	// assert a burst of generation changes does not rebuild from scratch.
	partRebuilds atomic.Int64
	partSplices  atomic.Int64
}

// partRow is one row of a cached list part: its cache key and the byte span of
// its JSON object inside the part body.
type partRow struct {
	key      string
	start    int
	end      int
	fromPrev bool
	body     []byte
}

// partSnapshot is the row-level state behind one cached part body. The rows are
// the part's JSON objects in body order; a later generation updates the body by
// re-encoding only the rows the index reports as changed instead of walking and
// hashing every row. A stored snapshot is immutable.
type partSnapshot struct {
	taskGen      uint64
	generation   uint64
	archiveGen   uint64
	archiveState vaultapi.ArchiveState
	rows         []partRow
	keyIndex     map[string]int
	body         []byte
	total        int
	// incremental is false when this snapshot cannot seed an incremental update
	// (archived rows, rows without a key, duplicate keys or a failed encode).
	incremental bool
}

// listFlight is one in-progress encode of a cache part, shared by every caller
// that missed on the same part key and generation.
type listFlight struct {
	// requested is the generation the callers waiting on this flight asked for.
	// It is set before the flight is published and never changes.
	requested uint64
	// waiters counts the callers that joined this flight instead of building.
	// The caller holds c.flightsMu for every read and write.
	waiters int
	// done is closed once the result fields below are written.
	done chan struct{}
	// generation is the generation the rows were actually read at; total, body,
	// partAge and ok are the result. They are written before done is closed and
	// read only after it.
	generation uint64
	partAge    int64
	body       []byte
	total      int
	ok         bool
}

// listCacheEntry is one cached items payload and the version it was built from.
type listCacheEntry struct {
	version  vaultapi.ListVersion
	body     []byte
	total    int
	snapshot *partSnapshot
}

// cachedRow is one task row's encoded JSON plus the content hash it was encoded
// from. When the encoded row carries an updated_at field, updatedAtStart and
// updatedAtEnd mark the byte span of its JSON value so a reused row carries the
// current updated_at without re-encoding the rest of the row.
type cachedRow struct {
	hash           uint64
	body           []byte
	updatedAtStart int
	updatedAtEnd   int
	hasUpdatedAt   bool
	size           int
}

// rowSet holds the cached rows of one (vault position, projection), keyed by
// the row's path (or its id when the path is empty). It keeps the rows of
// every query for that position and projection: a filtered build adds its
// matching rows and leaves the others in place, so the next query reuses them.
//
// A set is an immutable base map plus an overlay of the rows encoded since the
// base was built: a rebuild that re-encodes a few rows adds only those to the
// overlay instead of copying the whole set into a fresh map, and a build whose
// rows all match stores nothing at all. The overlay is folded into a fresh base
// once it outgrows its share of the set, so the copy is amortized across many
// changes. Both maps are immutable once stored: a reader never sees a write.
type rowSet struct {
	base    map[string]cachedRow
	overlay map[string]cachedRow
	size    int
}

// get returns the cached row for rowKey, preferring the overlay: an encoded
// row replaces its base entry.
func (s *rowSet) get(rowKey string) (cachedRow, bool) {
	if old, ok := s.overlay[rowKey]; ok {
		return old, true
	}
	old, ok := s.base[rowKey]
	return old, ok
}

// has reports whether the set holds a cached row for rowKey.
func (s *rowSet) has(rowKey string) bool {
	_, ok := s.get(rowKey)
	return ok
}

// len returns how many rows the set holds.
func (s *rowSet) len() int {
	n := len(s.base)
	for rowKey := range s.overlay {
		if _, ok := s.base[rowKey]; !ok {
			n++
		}
	}
	return n
}

// overlayCompactionDivisor is the share of the base map's size the overlay may
// reach before the next change folds it into a fresh base: a set of 40,000
// rows copies itself once every ~5,000 changed rows instead of on every change.
const overlayCompactionDivisor = 8

// withEncoded returns the set that holds the encoded rows in addition to this
// set's rows. The rows are added to an overlay copy (the base map is shared,
// never mutated) and folded into a fresh base when the overlay has outgrown
// its share of the set. A nil receiver starts from the encoded rows as its base.
func (s *rowSet) withEncoded(encoded map[string]cachedRow) *rowSet {
	if s == nil {
		size := 0
		for _, cached := range encoded {
			size += cached.size
		}
		return &rowSet{base: encoded, size: size}
	}
	overlay := make(map[string]cachedRow, len(s.overlay)+len(encoded))
	for rowKey, old := range s.overlay {
		overlay[rowKey] = old
	}
	size := s.size
	for rowKey, cached := range encoded {
		// A row encoded again shadows its previous entry. When that entry sits
		// in the overlay it is dropped with this copy, so its charge goes; when
		// it sits in the base the base map keeps its body and slot until the
		// overlay is folded into a fresh base, so the budget charges both.
		if old, ok := s.overlay[rowKey]; ok {
			size -= old.size
		}
		overlay[rowKey] = cached
		size += cached.size
	}
	if len(overlay) > len(s.base)/overlayCompactionDivisor+64 {
		merged := make(map[string]cachedRow, len(s.base)+len(overlay))
		for rowKey, old := range s.base {
			merged[rowKey] = old
		}
		for rowKey, old := range overlay {
			merged[rowKey] = old
		}
		compacted := 0
		for _, row := range merged {
			compacted += row.size
		}
		return &rowSet{base: merged, size: compacted}
	}
	return &rowSet{base: s.base, overlay: overlay, size: size}
}

func newListCache() *listCache {
	return &listCache{
		entries:       make(map[string]listCacheEntry),
		flights:       make(map[string]*listFlight),
		maxEntryBytes: listCacheMaxEntryBytes,
		maxTotalBytes: listCacheBudgetForLimit(debug.SetMemoryLimit(-1)),
		current:       make(map[int]uint64),
		rowSets:       make(map[string]*rowSet),
		maxRowBytes:   listCacheMaxRowBytes,
		maxRowSets:    listCacheMaxRowSets,
		rowSeed:       maphash.MakeSeed(),
		rowSeedReady:  true,
		superseded:    make(map[string]*partSnapshot),
	}
}

// listCacheBudgetForLimit returns the part cache's total byte budget for a
// process memory limit (debug.SetMemoryLimit(-1), which is math.MaxInt64 when
// no limit is set). Without a limit the full default applies; with a limit the
// part cache takes at most listCacheLimitShare percent of it, never more than
// the default.
func listCacheBudgetForLimit(limit int64) int {
	if limit <= 0 || limit == math.MaxInt64 {
		return listCacheMaxTotalBytes
	}
	budget := int(limit / 100 * listCacheLimitShare)
	if budget <= 0 || budget > listCacheMaxTotalBytes {
		return listCacheMaxTotalBytes
	}
	return budget
}

// get returns the cached payload only when the entry was built from version.
// A version mismatch is a miss: the caller recomputes and replaces the entry.
func (c *listCache) get(key string, version vaultapi.ListVersion) ([]byte, int, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry, found := c.entries[key]
	if !found || !entry.version.Equal(version) {
		return nil, 0, false
	}
	return entry.body, entry.total, true
}

// put stores one payload, replacing any previous entry for key and evicting the
// oldest entries until the count and byte budgets hold. A payload larger than the
// per-entry budget is not stored.
func (c *listCache) put(key string, version vaultapi.ListVersion, body []byte, total int) {
	c.putPart(key, version, body, total, nil)
}

// putPart is put plus the row snapshot that produced body, so the next
// generation can update the part incrementally.
func (c *listCache) putPart(
	key string,
	version vaultapi.ListVersion,
	body []byte,
	total int,
	snapshot *partSnapshot,
) {
	if len(body) > c.maxEntryBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.admitGenerationLocked(key, version) {
		return
	}
	if existing, found := c.entries[key]; found {
		if entryIsNewer(existing, version) {
			return
		}
		c.totalBytes -= len(existing.body)
		delete(c.entries, key)
		c.dropOrderLocked(key)
	}
	c.evictLocked(len(body))
	if c.totalBytes+len(body) > c.maxTotalBytes {
		return
	}
	c.entries[key] = listCacheEntry{
		version:  version,
		body:     body,
		total:    total,
		snapshot: snapshot,
	}
	c.order = append(c.order, key)
	c.totalBytes += len(body)
	// The stored entry's snapshot supersedes any stashed snapshot for key.
	if stale, ok := c.superseded[key]; ok {
		c.supersededBytes -= len(stale.body)
		delete(c.superseded, key)
		c.dropSupersededOrderLocked(key)
	}
}

// previousSnapshot returns the most recent snapshot for key — from the current
// entry or from a superseded one — so a rebuild can splice only the changed
// rows into the previous body.
func (c *listCache) previousSnapshot(key string) *partSnapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var best *partSnapshot
	if entry, ok := c.entries[key]; ok && entry.snapshot != nil {
		best = entry.snapshot
	}
	if stale, ok := c.superseded[key]; ok && stale != nil {
		if best == nil || stale.generation > best.generation {
			best = stale
		}
	}
	return best
}

// stashSnapshotLocked keeps entry's snapshot for the next incremental rebuild
// and bounds the stashed snapshots by count and bytes. The caller holds c.mu.
func (c *listCache) stashSnapshotLocked(key string, entry listCacheEntry) {
	if entry.snapshot == nil {
		return
	}
	if c.superseded == nil {
		c.superseded = make(map[string]*partSnapshot)
	}
	if existing, ok := c.superseded[key]; ok {
		c.supersededBytes -= len(existing.body)
		delete(c.superseded, key)
		c.dropSupersededOrderLocked(key)
	}
	c.superseded[key] = entry.snapshot
	c.supersededOrder = append(c.supersededOrder, key)
	c.supersededBytes += len(entry.snapshot.body)
	for len(c.supersededOrder) > 0 &&
		(len(c.supersededOrder) > listCacheMaxEntries ||
			c.supersededBytes > c.maxTotalBytes) {
		oldest := c.supersededOrder[0]
		c.supersededOrder = c.supersededOrder[1:]
		stale, ok := c.superseded[oldest]
		if !ok {
			continue
		}
		c.supersededBytes -= len(stale.body)
		delete(c.superseded, oldest)
	}
}

// dropSupersededOrderLocked removes key from the stashed-snapshot order. The
// caller holds c.mu for writing.
func (c *listCache) dropSupersededOrderLocked(key string) {
	for i, entry := range c.supersededOrder {
		if entry == key {
			c.supersededOrder = append(c.supersededOrder[:i], c.supersededOrder[i+1:]...)
			return
		}
	}
}

// admitGenerationLocked records version as the current generation for key's
// index position and drops superseded bodies. A flight that started before the
// index moved can finish after retain dropped its generation; an older body
// could never be served (get requires the exact version) and would just hold
// memory until the next request pruned it, so it is refused.
func (c *listCache) admitGenerationLocked(key string, version vaultapi.ListVersion) bool {
	pos, ok := partPosOf(key)
	if !ok {
		return true
	}
	gen, has := version.Generation()
	if !has {
		return true
	}
	cur, known := c.current[pos]
	if known && gen < cur {
		return false
	}
	if !known || gen > cur {
		c.current[pos] = gen
		c.dropSupersededLocked(pos, gen)
	}
	return true
}

// entryIsNewer reports whether the stored entry already carries a generation
// newer than version, so a slow encode from before an index change must not
// overwrite the fresher rows.
func entryIsNewer(existing listCacheEntry, version vaultapi.ListVersion) bool {
	newGen, ok := version.Generation()
	if !ok {
		return false
	}
	oldGen, oldOK := existing.version.Generation()
	return oldOK && oldGen > newGen
}

// evictLocked drops the oldest entries until the entry and byte budgets hold
// for a payload of bodyLen bytes.
func (c *listCache) evictLocked(bodyLen int) {
	for len(c.order) >= listCacheMaxEntries ||
		(c.totalBytes+bodyLen > c.maxTotalBytes && len(c.order) > 0) {
		oldest := c.order[0]
		c.order = c.order[1:]
		entry, found := c.entries[oldest]
		if !found {
			continue
		}
		c.totalBytes -= len(entry.body)
		delete(c.entries, oldest)
	}
}

// listPartResult is the outcome of one cache part build: the serialised rows,
// the generation and index age they were read at, and the row snapshot that
// lets a later generation update the part incrementally.
type listPartResult struct {
	body       []byte
	total      int
	generation uint64
	partAge    int64
	ok         bool
	snapshot   *partSnapshot
}

// listPartBuild builds one cache part: the rows of one index for the query,
// serialised, with the generation and index age they were read at.
type listPartBuild func() listPartResult

// retain records the current generation of every served index position and
// drops cached bodies from any other generation. A body already handed to an
// in-flight request stays alive through that request's own slice reference;
// removing the map entry only releases the cache's reference.
func (c *listCache) retain(versions []vaultapi.TaskPartVersion) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for pos, version := range versions {
		gen := version.Generation
		// A request that read the versions before a concurrent refresh can call
		// retain after a newer request already stored the new generation. Never
		// move the recorded generation backwards: take the highest generation
		// seen for this position (recorded, requested, or already cached), keep
		// its entries and drop only the older ones.
		if cur, known := c.current[pos]; known && cur > gen {
			gen = cur
		}
		for key, entry := range c.entries {
			keyPos, ok := partPosOf(key)
			if !ok || keyPos != pos {
				continue
			}
			if entryGen, has := entry.version.Generation(); has && entryGen > gen {
				gen = entryGen
			}
		}
		c.current[pos] = gen
		c.dropSupersededLocked(pos, gen)
	}
}

// dropSupersededLocked removes every cached entry for pos whose generation is
// not gen. The caller holds c.mu.
func (c *listCache) dropSupersededLocked(pos int, gen uint64) {
	for key, entry := range c.entries {
		keyPos, ok := partPosOf(key)
		if !ok || keyPos != pos {
			continue
		}
		entryGen, has := entry.version.Generation()
		if has && entryGen == gen {
			continue
		}
		c.stashSnapshotLocked(key, entry)
		c.dropEntryLocked(key, entry)
	}
}

// dropEntryLocked removes one entry and keeps totalBytes and order consistent.
// The caller holds c.mu.
func (c *listCache) dropEntryLocked(key string, entry listCacheEntry) {
	c.totalBytes -= len(entry.body)
	delete(c.entries, key)
	c.dropOrderLocked(key)
}

// partPosOf reads the served-index position off a part key. The position is
// the last NUL-separated segment; keys not carrying one are left alone.
func partPosOf(key string) (int, bool) {
	at := strings.LastIndexByte(key, 0)
	if at < 0 || at == len(key)-1 {
		return 0, false
	}
	pos, err := strconv.Atoi(key[at+1:])
	if err != nil || pos < 0 {
		return 0, false
	}
	return pos, true
}

// getOrBuild returns the cached part for version, or shares ONE encode with
// every other caller that missed on the same part key and generation.
//
// ⚠️ A waiter is never served rows older than the generation it asked for: the
// flight records the generation its rows were read at, and a waiter whose
// requested generation is newer than that (or whose flight failed) builds for
// itself instead. The encode runs on its own goroutine, not the leading
// request's, so a cancelled request cannot fail the requests sharing its
// flight; the leader waits on the flight's completion like every waiter.
func (c *listCache) getOrBuild(
	ctx context.Context,
	key string,
	version vaultapi.ListVersion,
	build listPartBuild,
) ([]byte, int, int64, bool) {
	if body, total, hit := c.get(key, version); hit {
		return body, total, 0, true
	}
	requested, single := version.Generation()
	if !single {
		result := build()
		if result.ok {
			c.putPart(
				key,
				vaultapi.NewListVersion(result.generation),
				result.body,
				result.total,
				result.snapshot,
			)
		}
		return result.body, result.total, result.partAge, result.ok
	}
	c.flightsMu.Lock()
	if flight, running := c.flights[key]; running && flight.requested >= requested {
		flight.waiters++
		c.flightsMu.Unlock()
		return c.awaitFlight(ctx, flight, requested, key, build)
	}
	// A flight may have completed and stored its entry between the cache check
	// above and this lock; re-check so that completion cannot start a duplicate.
	if body, total, hit := c.get(key, version); hit {
		c.flightsMu.Unlock()
		return body, total, 0, true
	}
	flight := &listFlight{requested: requested, done: make(chan struct{})}
	c.flights[key] = flight
	c.flightsMu.Unlock()
	go func() {
		// ⚠️ A detached goroutine is outside net/http's panic recovery: a panic in
		// build would crash the whole server process and leave flight.done unclosed,
		// stranding every waiter. Recover it as a failed flight so the waiters build
		// for themselves in their own (handler) goroutines, where net/http recovers.
		defer func() {
			if recovered := recover(); recovered != nil {
				glog.Errorf("task list cache encode panicked: %v", recovered)
				flight.ok = false
			}
			// Remove the flight before closing done: a caller arriving after this
			// point must not join a finished flight (and race waiters).
			c.flightsMu.Lock()
			if c.flights[key] == flight {
				delete(c.flights, key)
			}
			waiters := flight.waiters
			c.flightsMu.Unlock()
			if waiters > 0 {
				glog.V(2).Infof("task list cache flight %q shared by %d waiter(s)", key, waiters)
			}
			close(flight.done)
		}()
		result := build()
		if result.ok && result.generation >= requested {
			c.putPart(
				key,
				vaultapi.NewListVersion(result.generation),
				result.body,
				result.total,
				result.snapshot,
			)
		}
		flight.body, flight.total = result.body, result.total
		flight.generation, flight.partAge, flight.ok = result.generation, result.partAge, result.ok
	}()
	return c.awaitFlight(ctx, flight, requested, key, build)
}

// awaitFlight waits for a shared flight and returns its result when the rows
// are at least the generation the caller asked for; otherwise it builds for
// itself so a waiter never receives older rows.
//
// ⚠️ A cancelled caller stops waiting on its own ctx; the flight runs on its own
// goroutine and its result still reaches the other waiters, so one cancelled
// request cannot fail the requests sharing its flight.
func (c *listCache) awaitFlight(
	ctx context.Context,
	flight *listFlight,
	requested uint64,
	key string,
	build listPartBuild,
) ([]byte, int, int64, bool) {
	select {
	case <-flight.done:
	case <-ctx.Done():
		return nil, 0, 0, false
	}
	if flight.ok && flight.generation >= requested {
		return flight.body, flight.total, flight.partAge, true
	}
	// The shared flight failed or read rows older than the generation this caller
	// asked for; build for itself, and refuse the result too if the rows are
	// still older than requested so a caller never receives stale rows.
	result := build()
	if !result.ok || result.generation < requested {
		return nil, 0, 0, false
	}
	c.putPart(
		key,
		vaultapi.NewListVersion(result.generation),
		result.body,
		result.total,
		result.snapshot,
	)
	return result.body, result.total, result.partAge, true
}

// dropOrderLocked removes key from the insertion-order list. The caller holds
// c.mu for writing.
func (c *listCache) dropOrderLocked(key string) {
	for i, entry := range c.order {
		if entry == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			return
		}
	}
}

// writeCachedTaskList answers a task list read through the cache, one cached
// entry per served index: each vault's serialised rows are keyed on that
// vault's own generation, so an index change in one vault re-encodes only that
// vault's rows instead of the whole merged list.
//
// The per-index versions are read first (TaskPartVersions — generations only,
// no row copy), so a cache hit costs no row copy at all; a part's rows are
// queried (QueryTaskPart) only when its entry is missing, and the rows are
// stored under the generation read with them, so a hit can never serve a row
// set older than the version it reports.
func writeCachedTaskList(
	ctx context.Context,
	w http.ResponseWriter,
	index *vaultapi.Index,
	cache *listCache,
	filter vaultapi.TaskFilter,
	fields map[string]struct{},
	query url.Values,
) {
	// The key is derived from the request's query, so escape it before it
	// reaches the cache: the key then carries no raw request text, and the
	// cached fragment is a response built by json.Marshal, never echoed input.
	key := url.QueryEscape(taskListCacheKey(query, filter))
	// The build may run on a shared flight goroutine or fill the generation-keyed
	// cache, so it must not inherit the leader request's cancellation: a
	// cancelled leader would otherwise drop archived rows from a body that is
	// then cached for every later request, or clear the recorded archive-gap
	// signature and bump the generation.
	buildCtx := context.WithoutCancel(ctx)
	excluded := index.ListExcluded(buildCtx, filter, vaultValues(query))
	versions := index.TaskPartVersions()
	cache.retain(versions)
	fragments := make([][]byte, 0, len(versions))
	total := 0
	var age int64
	for pos, version := range versions {
		age = max(age, version.AgeSeconds)
		partKey := taskPartCacheKey(key, pos, version.GapVersion)
		body, count, partAge, ok := cache.getOrBuild(
			ctx,
			partKey,
			vaultapi.NewListVersion(version.Generation),
			func() listPartResult {
				return cache.buildTaskPart(buildCtx, index, filter, pos, fields, partKey)
			},
		)
		if !ok {
			// A caller whose request was cancelled stops waiting without falling
			// back to a full query; the shared flight still serves the others.
			if ctx.Err() != nil {
				return
			}
			// The task list never answers 503 because of the archive: spec 003
			// Desired Behavior 4 limits the closed answer to an id lookup and a
			// create/reopen, and the constraints keep the live task path untouched.
			// An archive gap is named in excluded/warnings instead.
			items, listExcluded, queryAge := index.QueryTasksForList(
				buildCtx, filter, vaultValues(query),
			)
			writeTaskList(w, index, items, listExcluded, queryAge, fields)
			return
		}
		age = max(age, partAge)
		fragments = append(fragments, body)
		total += count
	}
	writeTaskListBody(w, index, fragments, total, excluded, age)
}

// taskPartCacheKey is the cache key of one index's part of a query. The key
// carries the part's position because two indexes may share a VaultName and
// the position is the only stable identity.
func taskPartCacheKey(key string, pos int, gapVersion uint64) string {
	return key + "\x00g" + strconv.FormatUint(gapVersion, 10) + "\x00" + strconv.Itoa(pos)
}

// taskRowCacheKey names the row cache for one index position and projection.
// Rows are the same regardless of the query's filter or clock, so keying by the
// position and the projection — not by the query — lets every filter and every
// due=now instant reuse the same encoded rows and keeps the key space small.
func taskRowCacheKey(pos int, fields map[string]struct{}) string {
	if fields == nil {
		return strconv.Itoa(pos) + "\x00*"
	}
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	sort.Strings(names)
	return strconv.Itoa(pos) + "\x00" + strings.Join(names, ",")
}

// partBufferCapacity estimates the encoded size of the part the build is about
// to append its rows into, so the buffer does not grow and recopy itself row by
// row: a row the previous set already holds contributes its cached body size
// (a changed row is still about that size), and a row without a cached body is
// estimated from the projection — a full row is larger than a projected one.
// The estimate covers only the rows this build appends, so a filtered query
// does not reserve the whole row set's bytes.
func partBufferCapacity(
	tasks []vaultapi.TaskItem,
	indexes []int,
	previous *rowSet,
	plan rowEncodePlan,
) int {
	capacity := len(indexes)*16 + 2
	missing := 0
	for _, idx := range indexes {
		rowKey := rowCacheKey(&tasks[idx])
		if rowKey != "" && previous != nil {
			if old, ok := previous.get(rowKey); ok {
				capacity += len(old.body) + 1
				continue
			}
		}
		missing++
	}
	if plan.fields != nil {
		return capacity + missing*256
	}
	return capacity + missing*1024
}

// marshalTaskPartRows serialises the rows at indexes of tasks for one part,
// reusing the cached encoded bytes of every row whose content did not change.
// The result is byte-for-byte the same JSON array marshalTaskPartRows returns.
//
// Reuse is keyed on a hash of the row's content fields, not on its mtime
// (UpdatedAt): the git-export build stamps every row with one shared extraction
// time, so an mtime key would re-encode every row on every rebuild, and a
// changed row whose mtime did not move would be served stale. UpdatedAt is the
// one served field excluded from the hash; a reused row carries the current
// updated_at spliced into its cached bytes. An empty result caches nothing.
//
// The row set is shared by every query for the same position and projection,
// so a filtered build keeps the previous rows it did not match: a build that
// replaced the set with its own matching subset would make the next query
// re-encode every row missing from that subset.
func (c *listCache) marshalTaskPartRows(
	key string,
	tasks []vaultapi.TaskItem,
	indexes []int,
	fields map[string]struct{},
) ([]byte, bool) {
	body, _, ok := c.marshalTaskPartSnapshot(key, tasks, indexes, fields)
	return body, ok
}

// marshalTaskPartSnapshot is marshalTaskPartRows plus the row snapshot the
// incremental update reads: every row's key and byte span inside the body.
func (c *listCache) marshalTaskPartSnapshot(
	key string,
	tasks []vaultapi.TaskItem,
	indexes []int,
	fields map[string]struct{},
) ([]byte, *partSnapshot, bool) {
	c.partRebuilds.Add(1)
	if len(indexes) == 0 {
		snapshot := &partSnapshot{
			body:        []byte("[]"),
			incremental: true,
		}
		return snapshot.body, snapshot, true
	}
	rowPlan := newRowEncodePlan(fields)
	previous := c.previousRowSet(key)
	values := reflect.ValueOf(tasks)
	hasher := c.newRowHasher()
	buf := make([]byte, 0, partBufferCapacity(tasks, indexes, previous, rowPlan))
	buf = append(buf, '[')
	var encoded map[string]cachedRow
	rows := make([]partRow, 0, len(indexes))
	keyIndex := make(map[string]int, len(indexes))
	incremental := true
	for n, idx := range indexes {
		if n > 0 {
			buf = append(buf, ',')
		}
		start := len(buf)
		var result rowAppend
		var ok bool
		buf, result, ok = c.appendRow(
			buf, rowPlan, previous, &hasher, values.Index(idx), &tasks[idx],
		)
		if !ok {
			return nil, nil, false
		}
		if result.rowKey == "" {
			incremental = false
		} else {
			if _, duplicate := keyIndex[result.rowKey]; duplicate {
				incremental = false
			}
			keyIndex[result.rowKey] = len(rows)
		}
		rows = append(rows, partRow{key: result.rowKey, start: start, end: len(buf)})
		if result.encoded {
			if encoded == nil {
				encoded = make(map[string]cachedRow)
			}
			encoded[result.rowKey] = result.cached
		}
	}
	buf = append(buf, ']')
	if encoded == nil {
		// Every row matched its cached content: the stored set already holds
		// exactly these rows, so the rebuild stores nothing and allocates no
		// map — only its eviction order is refreshed, as a store would.
		c.touchRowSet(key)
	} else {
		c.storeRowSet(key, previous.withEncoded(encoded))
	}
	snapshot := &partSnapshot{
		rows:        rows,
		keyIndex:    keyIndex,
		body:        buf,
		total:       len(indexes),
		incremental: incremental,
	}
	return buf, snapshot, true
}

// buildTaskPart builds one part of a task list query for the index at position
// pos. It reuses the previous snapshot when no task row changed, and splices
// only the rows the index reports as changed when the change log covers the
// gap; otherwise it falls back to the full row walk.
func (c *listCache) buildTaskPart(
	ctx context.Context,
	index *vaultapi.Index,
	filter vaultapi.TaskFilter,
	pos int,
	fields map[string]struct{},
	partKey string,
) listPartResult {
	prev := c.previousSnapshot(partKey)
	if prev == nil || !prev.incremental {
		return c.coldTaskPart(ctx, index, filter, pos, fields)
	}
	if state, ok := index.TaskPartState(pos); ok && partStateUnchanged(state, prev) {
		// No task row changed since the part was built (a goal or topic change
		// moved the generation only): the body is byte-identical and is re-keyed
		// to the current generation without reading any row.
		snapshot := *prev
		snapshot.generation = state.Generation
		return listPartResult{
			body:       snapshot.body,
			total:      snapshot.total,
			generation: state.Generation,
			partAge:    state.AgeSeconds,
			ok:         true,
			snapshot:   &snapshot,
		}
	}
	update := index.TaskPartUpdate(ctx, filter, pos, prev.taskGen)
	if !update.OK {
		return listPartResult{ok: false}
	}
	splices := update.Covered &&
		update.ArchiveGen == prev.archiveGen &&
		update.ArchiveState == prev.archiveState &&
		!update.HasArchiveRows
	if splices {
		if body, snapshot, ok := c.applyPartChanges(prev, update, fields); ok {
			c.partSplices.Add(1)
			return listPartResult{
				body:       body,
				total:      len(update.Indexes),
				generation: update.Generation,
				partAge:    update.AgeSeconds,
				ok:         true,
				snapshot:   snapshot,
			}
		}
	}
	return c.fullTaskPart(update, fields, pos)
}

// partStateUnchanged reports whether the index's task rows and archive view
// still match the snapshot's, so its body can be reused without reading rows.
func partStateUnchanged(state vaultapi.TaskPartState, prev *partSnapshot) bool {
	return state.TaskGen == prev.taskGen &&
		state.ArchiveGen == prev.archiveGen &&
		state.ArchiveState == prev.archiveState &&
		!state.HasArchiveRows
}

// coldTaskPart builds a part with no usable snapshot: it reads the rows and
// walks every one of them.
func (c *listCache) coldTaskPart(
	ctx context.Context,
	index *vaultapi.Index,
	filter vaultapi.TaskFilter,
	pos int,
	fields map[string]struct{},
) listPartResult {
	update := index.TaskPartUpdate(ctx, filter, pos, math.MaxUint64)
	if !update.OK {
		return listPartResult{ok: false}
	}
	return c.fullTaskPart(update, fields, pos)
}

// fullTaskPart builds a part from every matching row (the cold path) and
// attaches the snapshot that lets a later generation splice it.
func (c *listCache) fullTaskPart(
	update vaultapi.TaskPartUpdate,
	fields map[string]struct{},
	pos int,
) listPartResult {
	body, snapshot, ok := c.marshalTaskPartSnapshot(
		taskRowCacheKey(pos, fields), update.Tasks, update.Indexes, fields,
	)
	if !ok {
		return listPartResult{ok: false}
	}
	snapshot.taskGen = update.TaskGen
	snapshot.generation = update.Generation
	snapshot.archiveGen = update.ArchiveGen
	snapshot.archiveState = update.ArchiveState
	if update.HasArchiveRows {
		snapshot.incremental = false
	}
	return listPartResult{
		body:       body,
		total:      len(update.Indexes),
		generation: update.Generation,
		partAge:    update.AgeSeconds,
		ok:         true,
		snapshot:   snapshot,
	}
}

// applyPartChanges rebuilds a part body from its previous snapshot and the
// index's change set, encoding only the rows the index reports as changed. It
// returns false when the change set does not account for the new matching set
// exactly, so the caller falls back to a full rebuild rather than serve a body
// that could be stale or torn.
func (c *listCache) applyPartChanges(
	prev *partSnapshot,
	update vaultapi.TaskPartUpdate,
	fields map[string]struct{},
) ([]byte, *partSnapshot, bool) {
	if len(prev.rows) != prev.total || len(prev.keyIndex) != len(prev.rows) {
		return nil, nil, false
	}
	changed, inserts, ok := partChangeInserts(update, fields)
	if !ok {
		return nil, nil, false
	}
	newRows, ok := mergePartRows(prev, changed, inserts, len(update.Indexes))
	if !ok {
		return nil, nil, false
	}
	buf, keyIndex := renderPartBody(prev, newRows, changed, len(inserts))
	snapshot := &partSnapshot{
		taskGen:      update.TaskGen,
		generation:   update.Generation,
		archiveGen:   update.ArchiveGen,
		archiveState: update.ArchiveState,
		rows:         newRows,
		keyIndex:     keyIndex,
		body:         buf,
		total:        len(newRows),
		incremental:  true,
	}
	return buf, snapshot, true
}

// partChangeInserts resolves the last change per key and encodes every changed
// row that still matches the query, keyed by its rank in the new matching
// order. A changed row that no longer matches leaves the part and is not
// inserted.
func partChangeInserts(
	update vaultapi.TaskPartUpdate,
	fields map[string]struct{},
) (map[string]vaultapi.TaskRowChange, map[int]partRow, bool) {
	// The last change per key wins: a row changed twice in the window is
	// encoded once from its final state.
	changed := make(map[string]vaultapi.TaskRowChange, len(update.Changes))
	for _, change := range update.Changes {
		if change.Key == "" {
			return nil, nil, false
		}
		changed[change.Key] = change
	}
	rowPlan := newRowEncodePlan(fields)
	inserts := make(map[int]partRow, len(changed))
	for key, change := range changed {
		if change.Removed {
			continue
		}
		idx := change.Index
		if idx < 0 || idx >= len(update.Tasks) {
			return nil, nil, false
		}
		item := &update.Tasks[idx]
		if vaultapi.TaskRowKey(*item) != key {
			return nil, nil, false
		}
		rank := sort.SearchInts(update.Indexes, idx)
		if rank >= len(update.Indexes) || update.Indexes[rank] != idx {
			continue
		}
		if _, duplicate := inserts[rank]; duplicate {
			return nil, nil, false
		}
		body, ok := encodeTaskRowItem(rowPlan, item)
		if !ok {
			return nil, nil, false
		}
		inserts[rank] = partRow{key: key, body: body}
	}
	return changed, inserts, true
}

// mergePartRows merges the previous rows that stayed in the part with the
// inserted changed rows at their new ranks, refusing when the counts do not
// account for the new matching set exactly.
func mergePartRows(
	prev *partSnapshot,
	changed map[string]vaultapi.TaskRowChange,
	inserts map[int]partRow,
	want int,
) ([]partRow, bool) {
	unchanged := 0
	for _, row := range prev.rows {
		if _, isChanged := changed[row.key]; !isChanged {
			unchanged++
		}
	}
	if unchanged+len(inserts) != want {
		return nil, false
	}
	newRows := make([]partRow, want)
	pos := 0
	for _, old := range prev.rows {
		if _, isChanged := changed[old.key]; isChanged {
			continue
		}
		for {
			inserted, ok := inserts[pos]
			if !ok {
				break
			}
			if pos >= len(newRows) {
				return nil, false
			}
			newRows[pos] = inserted
			pos++
		}
		if pos >= len(newRows) {
			return nil, false
		}
		newRows[pos] = partRow{key: old.key, start: old.start, end: old.end, fromPrev: true}
		pos++
	}
	for pos < len(newRows) {
		inserted, ok := inserts[pos]
		if !ok {
			return nil, false
		}
		newRows[pos] = inserted
		pos++
	}
	return newRows, true
}

// renderPartBody copies the merged rows into one JSON array, reusing the
// previous body's bytes for contiguous runs of unchanged rows, and returns the
// row-key index for the new body.
func renderPartBody(
	prev *partSnapshot,
	newRows []partRow,
	changed map[string]vaultapi.TaskRowChange,
	inserted int,
) ([]byte, map[string]int) {
	capacity := 2
	for _, row := range newRows {
		if row.fromPrev {
			capacity += row.end - row.start
		} else {
			capacity += len(row.body)
		}
		capacity++
	}
	buf := make([]byte, 0, capacity)
	buf = append(buf, '[')
	for i := 0; i < len(newRows); {
		if i > 0 {
			buf = append(buf, ',')
		}
		if newRows[i].fromPrev {
			var next int
			buf, next = appendPrevRowRun(buf, prev, newRows, i)
			i = next
			continue
		}
		start := len(buf)
		buf = append(buf, newRows[i].body...)
		newRows[i].start = start
		newRows[i].end = len(buf)
		newRows[i].body = nil
		i++
	}
	buf = append(buf, ']')
	return buf, partKeyIndex(prev, newRows, changed, inserted)
}

// appendPrevRowRun copies a contiguous run of previous rows starting at i as
// one segment of prev's body (the body already carries the commas between
// them), rewrites the run's spans for the new body and returns the next row.
func appendPrevRowRun(
	buf []byte,
	prev *partSnapshot,
	newRows []partRow,
	i int,
) ([]byte, int) {
	runStart := newRows[i].start
	runEnd := newRows[i].end
	j := i + 1
	for j < len(newRows) && newRows[j].fromPrev && newRows[j].start == runEnd+1 {
		runEnd = newRows[j].end
		j++
	}
	base := len(buf)
	buf = append(buf, prev.body[runStart:runEnd]...)
	for k := i; k < j; k++ {
		newRows[k].start = base + (newRows[k].start - runStart)
		newRows[k].end = base + (newRows[k].end - runStart)
		newRows[k].fromPrev = false
	}
	return buf, j
}

// partKeyIndex returns the row-key index for the new rows: the previous index
// is shared when the update only replaced rows in place, otherwise rebuilt.
func partKeyIndex(
	prev *partSnapshot,
	newRows []partRow,
	changed map[string]vaultapi.TaskRowChange,
	inserted int,
) map[string]int {
	if len(prev.rows) == len(newRows) && inserted == len(changed) &&
		allKeysInIndex(prev.keyIndex, changed) {
		return prev.keyIndex
	}
	keyIndex := make(map[string]int, len(newRows))
	for i := range newRows {
		keyIndex[newRows[i].key] = i
	}
	return keyIndex
}

// allKeysInIndex reports whether every changed key was already a row of the
// previous part.
func allKeysInIndex(
	keyIndex map[string]int,
	changed map[string]vaultapi.TaskRowChange,
) bool {
	for key := range changed {
		if _, ok := keyIndex[key]; !ok {
			return false
		}
	}
	return true
}

// encodeTaskRowItem encodes one task row with the part's projection, byte for
// byte the same JSON appendRow writes for a freshly encoded row.
func encodeTaskRowItem(plan rowEncodePlan, item *vaultapi.TaskItem) ([]byte, bool) {
	var body []byte
	var ok bool
	if plan.fields != nil {
		body, ok = appendTaskRowJSON(make([]byte, 0, 256), item, plan.selectedSorted)
	} else {
		body, ok = appendTaskRowJSON(make([]byte, 0, 1024), item, nil)
	}
	if !ok {
		glog.Warningf("task list cache encode failed for row %q", vaultapi.TaskRowKey(*item))
	}
	return body, ok
}

// touchRowSet moves key to the end of the row-set eviction order without
// replacing its set: a rebuild whose rows all matched still counts as a use,
// so an actively rebuilt set is not the next one evicted.
func (c *listCache) touchRowSet(key string) {
	c.rowsMu.Lock()
	defer c.rowsMu.Unlock()
	if _, ok := c.rowSets[key]; !ok {
		return
	}
	c.dropRowOrderLocked(key)
	c.rowOrder = append(c.rowOrder, key)
}

// rowAppend is one appendRow result: the row's cache key, the entry the row
// was encoded into (when encoded is true) and whether the row was encoded
// again rather than reused.
type rowAppend struct {
	rowKey  string
	cached  cachedRow
	encoded bool
}

// rowEncodePlan is the resolved projection one row build uses: the fields to
// project, the fields the content hash covers and whether the served row
// carries an updated_at field at all.
type rowEncodePlan struct {
	fields                 map[string]struct{}
	selected               []projectionField
	selectedSorted         []projectionField
	hashFields             []projectionField
	projectionHasUpdatedAt bool
}

// newRowEncodePlan resolves the projection once per part build. selectedSorted
// is the projection in the order a map marshal serves it: sorted by field name.
func newRowEncodePlan(fields map[string]struct{}) rowEncodePlan {
	plan := rowEncodePlan{fields: fields}
	if fields != nil {
		plan.selected = selectedProjectionFields[vaultapi.TaskItem](fields)
		plan.selectedSorted = make([]projectionField, len(plan.selected))
		copy(plan.selectedSorted, plan.selected)
		sort.Slice(plan.selectedSorted, func(i, j int) bool {
			return plan.selectedSorted[i].name < plan.selectedSorted[j].name
		})
	}
	plan.hashFields = contentHashFields(planFor[vaultapi.TaskItem](), plan.selected, fields)
	plan.projectionHasUpdatedAt = fields == nil || hasProjectedField(fields, updatedAtFieldName)
	return plan
}

// appendRow appends one row's JSON bytes to buf, reusing the cached bytes when
// the row's content hash matches the previous build. It returns the row's cache
// key and, when the row was encoded again, the entry to store for it.
func (c *listCache) appendRow(
	buf []byte,
	plan rowEncodePlan,
	previous *rowSet,
	hasher *maphash.Hash,
	value reflect.Value,
	item *vaultapi.TaskItem,
) ([]byte, rowAppend, bool) {
	rowKey := rowCacheKey(item)
	hash := rowContentHash(hasher, value, plan.hashFields)
	if rowKey != "" && previous != nil {
		if old, ok := previous.get(rowKey); ok && old.hash == hash {
			if reused, ok := appendReusedRow(buf, old, item, plan.projectionHasUpdatedAt); ok {
				c.rowReuses.Add(1)
				return reused, rowAppend{rowKey: rowKey}, true
			}
		}
	}
	// The row is written straight into its own buffer: the body is kept in the
	// row cache and copied into the part array, so encoding into a scratch
	// buffer and cloning it (what json.Marshal does) would pay the copy twice.
	// The bytes equal json.Marshal's for the full row or the projected map.
	var body []byte
	var ok bool
	if plan.fields != nil {
		body, ok = appendTaskRowJSON(make([]byte, 0, 256), item, plan.selectedSorted)
	} else {
		body, ok = appendTaskRowJSON(make([]byte, 0, 1024), item, nil)
	}
	if !ok {
		glog.Warningf("task list cache encode failed for row %q", rowKey)
		return buf, rowAppend{rowKey: rowKey}, false
	}
	c.rowMarshals.Add(1)
	buf = append(buf, body...)
	if rowKey == "" {
		return buf, rowAppend{rowKey: rowKey}, true
	}
	return buf, rowAppend{
		rowKey:  rowKey,
		cached:  newCachedRow(hash, rowKey, body),
		encoded: true,
	}, true
}

// rowCacheKey is the row's identity inside its row set: the page path, or the
// row id when the path is empty. A row with neither is never cached.
func rowCacheKey(item *vaultapi.TaskItem) string {
	return vaultapi.TaskRowKey(*item)
}

// newCachedRow wraps one encoded row, locating the span of its updated_at value
// so a later reuse can splice a fresh updated_at into the cached bytes.
func newCachedRow(hash uint64, rowKey string, body []byte) cachedRow {
	cached := cachedRow{
		hash: hash,
		body: body,
		size: len(body) + len(rowKey) + rowCacheEntryOverhead,
	}
	if start, end, ok := updatedAtSpan(body); ok {
		cached.updatedAtStart, cached.updatedAtEnd, cached.hasUpdatedAt = start, end, true
	}
	return cached
}

// appendReusedRow appends the cached row's bytes to buf when the row can be
// served from the cache: the projection omits updated_at, or the current row's
// updated_at is spliced fresh into the cached bytes. A row whose updated_at
// went nil or non-nil since it was encoded is not reused; it is encoded again.
func appendReusedRow(
	buf []byte,
	old cachedRow,
	item *vaultapi.TaskItem,
	projectionHasUpdatedAt bool,
) ([]byte, bool) {
	if !projectionHasUpdatedAt {
		return append(buf, old.body...), true
	}
	if !old.hasUpdatedAt {
		if item.UpdatedAt != nil {
			return buf, false
		}
		return append(buf, old.body...), true
	}
	if item.UpdatedAt == nil {
		return buf, false
	}
	buf = append(buf, old.body[:old.updatedAtStart]...)
	buf = appendJSONTime(buf, *item.UpdatedAt)
	return append(buf, old.body[old.updatedAtEnd:]...), true
}

// contentHashFields returns the fields whose values make up the row's content
// hash: the fields the projection serves, in plan order, without updated_at.
func contentHashFields(
	plan *projectionPlan,
	selected []projectionField,
	fields map[string]struct{},
) []projectionField {
	source := selected
	if fields == nil {
		source = plan.fields
	}
	out := make([]projectionField, 0, len(source))
	for _, field := range source {
		if field.name == updatedAtFieldName {
			continue
		}
		out = append(out, field)
	}
	return out
}

// hasProjectedField reports whether a projection names the given field.
func hasProjectedField(fields map[string]struct{}, name string) bool {
	_, ok := fields[name]
	return ok
}

// previousRowSet returns the cached row set for key, or nil when there is none.
// The returned set is immutable: a rebuild always stores a new set.
func (c *listCache) previousRowSet(key string) *rowSet {
	c.rowsMu.Lock()
	defer c.rowsMu.Unlock()
	return c.rowSets[key]
}

// newRowHasher returns a seeded hash reused across the rows of one build.
func (c *listCache) newRowHasher() maphash.Hash {
	c.rowsMu.Lock()
	ready := c.rowSeedReady
	seed := c.rowSeed
	c.rowsMu.Unlock()
	if !ready {
		seed = maphash.MakeSeed()
		c.rowsMu.Lock()
		if !c.rowSeedReady {
			c.rowSeed = seed
			c.rowSeedReady = true
		} else {
			seed = c.rowSeed
		}
		c.rowsMu.Unlock()
	}
	var hasher maphash.Hash
	hasher.SetSeed(seed)
	return hasher
}

// rowContentHash returns a hash of one row's content fields. Two rows with the
// same hash encode to the same JSON apart from updated_at.
func rowContentHash(hasher *maphash.Hash, value reflect.Value, fields []projectionField) uint64 {
	hasher.Reset()
	for _, field := range fields {
		_, _ = hasher.WriteString(field.name)
		hashFieldValue(hasher, value.Field(field.index))
	}
	return hasher.Sum64()
}

// hashFieldValue writes one field value into the hash in a form that depends
// only on the value, so equal values hash equal and different values hash
// differently.
func hashFieldValue(hasher *maphash.Hash, value reflect.Value) {
	switch value.Kind() {
	case reflect.String:
		hashString(hasher, value.String())
	case reflect.Bool:
		hashBool(hasher, value.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		hashInt64(hasher, value.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32,
		reflect.Uint64, reflect.Uintptr:
		hashUint64(hasher, value.Uint())
	case reflect.Float32, reflect.Float64:
		hashUint64(hasher, math.Float64bits(value.Float()))
	case reflect.Pointer, reflect.Interface:
		hashPointer(hasher, value)
	case reflect.Slice, reflect.Array:
		hashLen(hasher, value.Len())
		for i := 0; i < value.Len(); i++ {
			hashFieldValue(hasher, value.Index(i))
		}
	case reflect.Struct:
		hashStruct(hasher, value)
	case reflect.Map:
		hashMap(hasher, value)
	default:
		_, _ = fmt.Fprint(hasher, value.Interface())
	}
}

// hashString writes a string with its length so two different field values
// cannot produce the same byte stream.
func hashString(hasher *maphash.Hash, s string) {
	hashLen(hasher, len(s))
	_, _ = hasher.WriteString(s)
}

// hashBool writes a bool as one byte.
func hashBool(hasher *maphash.Hash, b bool) {
	if b {
		_, _ = hasher.Write([]byte{1})
		return
	}
	_, _ = hasher.Write([]byte{0})
}

// hashLen writes a non-negative length.
func hashLen(hasher *maphash.Hash, n int) {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(n)) // #nosec G115 -- a length is non-negative
	_, _ = hasher.Write(buf[:])
}

// hashInt64 writes a signed integer as its bit pattern.
func hashInt64(hasher *maphash.Hash, v int64) {
	var buf [8]byte
	binary.LittleEndian.PutUint64(
		buf[:],
		uint64(v),
	) // #nosec G115 -- the hash keeps the bit pattern
	_, _ = hasher.Write(buf[:])
}

// hashUint64 writes an unsigned integer.
func hashUint64(hasher *maphash.Hash, v uint64) {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], v)
	_, _ = hasher.Write(buf[:])
}

// hashPointer writes a nil marker or the pointed-to value.
func hashPointer(hasher *maphash.Hash, value reflect.Value) {
	if value.IsNil() {
		_, _ = hasher.Write([]byte{0})
		return
	}
	_, _ = hasher.Write([]byte{1})
	hashFieldValue(hasher, value.Elem())
}

// hashStruct writes a time.Time as its instant and zone offset, and any other
// struct field by field in declaration order.
func hashStruct(hasher *maphash.Hash, value reflect.Value) {
	if t, ok := value.Interface().(time.Time); ok {
		hashTime(hasher, t)
		return
	}
	rt := value.Type()
	for i := 0; i < value.NumField(); i++ {
		if !rt.Field(i).IsExported() {
			continue
		}
		_, _ = hasher.WriteString(rt.Field(i).Name)
		hashFieldValue(hasher, value.Field(i))
	}
}

// hashMap hashes the keys in a stable order so an unexpected map field still
// hashes deterministically. TaskItem carries no maps.
func hashMap(hasher *maphash.Hash, value reflect.Value) {
	hashLen(hasher, value.Len())
	keys := value.MapKeys()
	sort.Slice(keys, func(i, j int) bool {
		return fmt.Sprint(keys[i].Interface()) < fmt.Sprint(keys[j].Interface())
	})
	for _, key := range keys {
		hashFieldValue(hasher, key)
		hashFieldValue(hasher, value.MapIndex(key))
	}
}

// hashTime writes the instant and zone offset that time.Time's JSON encoding
// depends on, so two times that marshal to the same RFC3339Nano text hash
// equal.
func hashTime(hasher *maphash.Hash, t time.Time) {
	var buf [16]byte
	binary.LittleEndian.PutUint64(
		buf[:8],
		uint64(t.UnixNano()),
	) // #nosec G115 -- the hash keeps the bit pattern
	_, offset := t.Zone()
	binary.LittleEndian.PutUint64(
		buf[8:],
		uint64(int64(offset)),
	) // #nosec G115 -- the hash keeps the bit pattern
	_, _ = hasher.Write(buf[:])
}

// updatedAtSpan returns the byte span of the updated_at JSON value in an
// encoded row. The literal `"updated_at":` cannot occur inside a JSON string
// value (its quotes are escaped there), so the first occurrence is the field.
func updatedAtSpan(body []byte) (int, int, bool) {
	const key = `"updated_at":`
	at := bytes.Index(body, []byte(key))
	if at < 0 {
		return 0, 0, false
	}
	start := at + len(key)
	if start >= len(body) || body[start] != '"' {
		return 0, 0, false
	}
	for end := start + 1; end < len(body); end++ {
		switch body[end] {
		case '\\':
			end++
		case '"':
			return start, end + 1, true
		}
	}
	return 0, 0, false
}

// storeRowSet keeps one row cache under the byte and row-set budgets, evicting
// the oldest row sets when either bound would be exceeded. A set larger than
// the whole byte budget is not kept; its rows are simply encoded again on the
// next build.
func (c *listCache) storeRowSet(key string, set *rowSet) {
	if c.maxRowBytes <= 0 || c.maxRowSets <= 0 || set.size > c.maxRowBytes {
		return
	}
	c.rowsMu.Lock()
	defer c.rowsMu.Unlock()
	if c.rowSets == nil {
		c.rowSets = make(map[string]*rowSet)
	}
	if existing, ok := c.rowSets[key]; ok {
		c.rowTotalBytes -= existing.size
		delete(c.rowSets, key)
		c.dropRowOrderLocked(key)
	}
	for len(c.rowOrder) > 0 &&
		(c.rowTotalBytes+set.size > c.maxRowBytes || len(c.rowOrder) >= c.maxRowSets) {
		oldest := c.rowOrder[0]
		c.rowOrder = c.rowOrder[1:]
		old, ok := c.rowSets[oldest]
		if !ok {
			continue
		}
		c.rowTotalBytes -= old.size
		delete(c.rowSets, oldest)
	}
	if c.rowTotalBytes+set.size > c.maxRowBytes || len(c.rowOrder) >= c.maxRowSets {
		return
	}
	c.rowSets[key] = set
	c.rowOrder = append(c.rowOrder, key)
	c.rowTotalBytes += set.size
}

// dropRowOrderLocked removes key from the row-set insertion-order list. The
// caller holds c.rowsMu for writing.
func (c *listCache) dropRowOrderLocked(key string) {
	for i, entry := range c.rowOrder {
		if entry == key {
			c.rowOrder = append(c.rowOrder[:i], c.rowOrder[i+1:]...)
			return
		}
	}
}

// marshalTaskPart serialises one index's rows for the query. The caller stores
// the fragment under the generation the rows were read at.
func marshalTaskPart(
	items []vaultapi.TaskItem,
	fields map[string]struct{},
) ([]byte, bool) {
	var rows any = items
	if fields != nil {
		rows = projectRows(items, fields)
	}
	body, err := json.Marshal(rows)
	if err != nil {
		glog.Warningf("task list cache marshal failed: %v", err)
		return nil, false
	}
	return body, true
}

// taskListEncodeChunk bounds the rows one json.Marshal call sees. A full
// 40k-row list marshalled in one call allocates several times the output size;
// encoding in fixed chunks keeps the transient allocation near one chunk.
const taskListEncodeChunk = 512

// marshalTaskPartRows serialises the rows at indexes of tasks without copying
// the full matching slice first. The result is byte-for-byte the same JSON
// array json.Marshal would produce for the projected matching rows.
func marshalTaskPartRows(
	tasks []vaultapi.TaskItem,
	indexes []int,
	fields map[string]struct{},
) ([]byte, bool) {
	return encodeTaskRows(tasks, indexes, fields, json.Marshal)
}

type taskRowMarshal func(any) ([]byte, error)

func encodeTaskRows(
	tasks []vaultapi.TaskItem,
	indexes []int,
	fields map[string]struct{},
	marshal taskRowMarshal,
) ([]byte, bool) {
	if len(indexes) == 0 {
		return []byte("[]"), true
	}
	var buf []byte
	first := true
	for start := 0; start < len(indexes); start += taskListEncodeChunk {
		end := min(start+taskListEncodeChunk, len(indexes))
		chunk := make([]vaultapi.TaskItem, 0, end-start)
		for _, idx := range indexes[start:end] {
			chunk = append(chunk, tasks[idx])
		}
		var rows any = chunk
		if fields != nil {
			rows = projectRows(chunk, fields)
		}
		encoded, err := marshal(rows)
		if err != nil {
			glog.Warningf("task list cache marshal failed: %v", err)
			return nil, false
		}
		inner := jsonArrayInner(encoded)
		if len(inner) == 0 {
			continue
		}
		if buf == nil {
			est := len(inner)*len(indexes)/(end-start) + 2
			buf = make([]byte, 0, est)
			buf = append(buf, '[')
		}
		if !first {
			buf = append(buf, ',')
		}
		buf = append(buf, inner...)
		first = false
	}
	if buf == nil {
		return []byte("[]"), true
	}
	buf = append(buf, ']')
	return buf, true
}

// taskListCacheKey builds the cache key for one task list query. The canonical
// query encoding separates every filter and projection spelling; for `due=now`
// the resolved instant is appended too, because the due filter compares against
// the request clock, so two requests with the same query and different instants
// can return different rows and must not share an entry.
func taskListCacheKey(query url.Values, filter vaultapi.TaskFilter) string {
	key := "tasks\x00" + query.Encode()
	if filter.DueNow {
		key += "\x00" + strconv.FormatInt(filter.Now.UnixNano(), 10)
	}
	return key
}

// rawListResponseTail is the envelope after the items array. Its tags and field
// order match vaultapi.ListResponse exactly, so the hand-written response in
// writeTaskListBody keeps the wire shape unchanged.
type rawListResponseTail struct {
	Total           int                     `json:"total"`
	Warnings        int                     `json:"warnings"`
	IndexAgeSeconds int64                   `json:"index_age_seconds"`
	Excluded        []vaultapi.ExcludedPage `json:"excluded,omitempty"`
	Vaults          []string                `json:"vaults,omitempty"`
}

// writeTaskListBody answers a task list from the per-index JSON fragments,
// reusing the exact bytes each part encodes to while writing the envelope
// fields that move without a row change fresh. Each fragment is one JSON array;
// the inner bytes are written between `[` and `]` with commas between them, so
// the response carries one flat items array without copying the parts into a
// combined buffer.
//
// The items are written as raw bytes instead of being wrapped in a json.RawMessage
// and passed through json.Encoder: the encoder's JSON v2 path reformats and
// re-encodes the value, scanning every byte of the items array (2.40 s of a 2.52 s
// writeJSON over a 30 s driven load, measured 2026-12-20) for bytes that are
// already valid JSON. Writing the envelope directly leaves only the socket write.
func writeTaskListBody(
	w http.ResponseWriter,
	index *vaultapi.Index,
	fragments [][]byte,
	total int,
	excluded []vaultapi.ExcludedPage,
	age int64,
) {
	tail, err := json.Marshal(rawListResponseTail{
		Total:           total,
		Warnings:        len(excluded),
		IndexAgeSeconds: age,
		Excluded:        excluded,
		Vaults:          index.IndexedVaults(),
	})
	if err != nil {
		glog.Warningf("task list envelope marshal failed: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "encode_failed"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"items":[`))
	first := true
	for _, fragment := range fragments {
		inner := jsonArrayInner(fragment)
		if len(inner) == 0 {
			continue
		}
		if !first {
			_, _ = w.Write([]byte{','})
		}
		_, _ = w.Write(inner)
		first = false
	}
	_, _ = w.Write([]byte(`],`))
	_, _ = w.Write(tail[1:])
}

// jsonArrayInner returns the bytes inside a JSON array fragment — the fragment
// without its outer brackets — or nil when the fragment is not an array. An
// empty array yields nil, which the writer skips so no stray comma appears.
func jsonArrayInner(fragment []byte) []byte {
	if len(fragment) < 2 || fragment[0] != '[' || fragment[len(fragment)-1] != ']' {
		return nil
	}
	return fragment[1 : len(fragment)-1]
}
