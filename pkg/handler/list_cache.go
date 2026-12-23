// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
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
	// listCacheMaxTotalBytes bounds the memory all cached entries together hold.
	// It exceeds the per-entry cap so one large part does not evict the small
	// polled queries.
	listCacheMaxTotalBytes = 192 << 20
	// listCacheMaxRowBytes bounds the per-row JSON bytes kept for reuse across
	// part rebuilds, counting each row's key and map overhead as well as its
	// body. A page change bumps a vault's generation and the part is rebuilt;
	// rows whose page mtime did not move are reused byte-for-byte, so only the
	// changed rows are encoded. 64 MiB holds the largest current part
	// (private-agent, 38k rows, ~42 MB) with headroom while remaining bounded.
	listCacheMaxRowBytes = 64 << 20
	// listCacheMaxRowSets bounds how many distinct row sets the cache keeps —
	// one per (vault position, projection) — so a stream of tiny or empty sets
	// cannot grow the map without bound even when their bytes fit the budget.
	listCacheMaxRowSets = listCacheMaxEntries
	// rowCacheEntryOverhead charges each cached row for its map key, its
	// cachedRow header and the row-set key, so the byte budget reflects the
	// memory the row cache actually holds.
	rowCacheEntryOverhead = 64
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

	// flightsMu guards flights, the in-progress encodes keyed by part key. A
	// page change invalidates a vault's part and every request arriving before
	// the first encode finishes used to encode the same rows again; a miss now
	// joins the flight for its part key and generation instead.
	flightsMu sync.Mutex
	flights   map[string]*listFlight

	// rowsMu guards rowSets, rowOrder, rowTotalBytes and rowMarshals. A part
	// rebuild reuses the encoded bytes of every row whose page mtime
	// (UpdatedAt) did not move, so only the changed rows are marshalled.
	rowsMu        sync.Mutex
	rowSets       map[string]*rowSet
	rowOrder      []string
	rowTotalBytes int
	maxRowBytes   int
	rowMarshals   int64
}

// cachedRow is one task row's encoded JSON plus the page mtime it was encoded
// at. UpdatedAt is the page's last-modified time, so an unchanged value means
// the row's projection cannot have changed.
type cachedRow struct {
	hasUpdatedAt bool
	updatedAt    int64
	body         []byte
}

// rowSet holds the cached rows of one part key, keyed by the row's page path.
type rowSet struct {
	rows map[string]cachedRow
	size int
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
	version vaultapi.ListVersion
	body    []byte
	total   int
}

func newListCache() *listCache {
	return &listCache{
		entries:       make(map[string]listCacheEntry),
		flights:       make(map[string]*listFlight),
		rowSets:       make(map[string]*rowSet),
		maxEntryBytes: listCacheMaxEntryBytes,
		maxTotalBytes: listCacheMaxTotalBytes,
		maxRowBytes:   listCacheMaxRowBytes,
	}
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
	if len(body) > c.maxEntryBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, found := c.entries[key]; found {
		// ⚠️ A slow encode that began before an index change must not overwrite
		// the fresher entry with its older rows.
		if newGen, ok := version.Generation(); ok {
			if oldGen, oldOK := existing.version.Generation(); oldOK && oldGen > newGen {
				return
			}
		}
		c.totalBytes -= len(existing.body)
		delete(c.entries, key)
		c.dropOrderLocked(key)
	}
	for len(c.order) >= listCacheMaxEntries ||
		(c.totalBytes+len(body) > c.maxTotalBytes && len(c.order) > 0) {
		oldest := c.order[0]
		c.order = c.order[1:]
		entry, found := c.entries[oldest]
		if !found {
			continue
		}
		c.totalBytes -= len(entry.body)
		delete(c.entries, oldest)
	}
	if c.totalBytes+len(body) > c.maxTotalBytes {
		return
	}
	c.entries[key] = listCacheEntry{version: version, body: body, total: total}
	c.order = append(c.order, key)
	c.totalBytes += len(body)
}

// listPartBuild builds one cache part: the rows of one index for the query,
// serialised, with the generation and index age they were read at.
type listPartBuild func() (body []byte, total int, generation uint64, partAge int64, ok bool)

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
		body, total, generation, partAge, ok := build()
		if ok {
			c.put(key, vaultapi.NewListVersion(generation), body, total)
		}
		return body, total, partAge, ok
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
		body, total, generation, partAge, ok := build()
		if ok && generation >= requested {
			c.put(key, vaultapi.NewListVersion(generation), body, total)
		}
		flight.body, flight.total = body, total
		flight.generation, flight.partAge, flight.ok = generation, partAge, ok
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
	body, total, generation, partAge, ok := build()
	if !ok || generation < requested {
		return nil, 0, 0, false
	}
	c.put(key, vaultapi.NewListVersion(generation), body, total)
	return body, total, partAge, true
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
	excluded := index.ExcludedTasks(vaultValues(query))
	versions := index.TaskPartVersions()
	fragments := make([][]byte, 0, len(versions))
	total := 0
	var age int64
	for pos, version := range versions {
		age = max(age, version.AgeSeconds)
		partKey := taskPartCacheKey(key, pos)
		body, count, partAge, ok := cache.getOrBuild(
			ctx,
			partKey,
			vaultapi.NewListVersion(version.Generation),
			func() ([]byte, int, uint64, int64, bool) {
				items, partAge, gen, ok := index.QueryTaskPart(filter, pos)
				if !ok {
					return nil, 0, 0, 0, false
				}
				body, ok := cache.marshalTaskPart(
					taskRowCacheKey(pos, fields),
					items,
					fields,
				)
				if !ok {
					return nil, 0, 0, 0, false
				}
				return body, len(items), gen, partAge, true
			},
		)
		if !ok {
			// A caller whose request was cancelled stops waiting without falling
			// back to a full query; the shared flight still serves the others.
			if ctx.Err() != nil {
				return
			}
			items, _, queryAge := index.QueryTasks(filter)
			writeTaskList(w, index, items, excluded, queryAge, fields)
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
func taskPartCacheKey(key string, pos int) string {
	return key + "\x00" + strconv.Itoa(pos)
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

// marshalTaskPart serialises one index's rows for the query as a JSON array.
// The caller stores the fragment under the generation the rows were read at.
//
// Rows whose page mtime (UpdatedAt) matches the previous build for the same
// row-cache key reuse their encoded bytes, so a vault's generation bump — one
// page changed — re-encodes that row instead of every row of the vault. An
// empty result caches nothing, so a query that matches no rows never grows the
// row cache.
func (c *listCache) marshalTaskPart(
	key string,
	items []vaultapi.TaskItem,
	fields map[string]struct{},
) ([]byte, bool) {
	if len(items) == 0 {
		return []byte("[]"), true
	}
	var selected []projectionField
	if fields != nil {
		selected = selectedProjectionFields[vaultapi.TaskItem](fields)
	}
	c.rowsMu.Lock()
	var previous map[string]cachedRow
	previousSize := 0
	if set, ok := c.rowSets[key]; ok {
		previous = set.rows
		previousSize = set.size
	}
	c.rowsMu.Unlock()

	rows := make(map[string]cachedRow, len(previous)+len(items))
	for rowKey, row := range previous {
		rows[rowKey] = row
	}
	size := previousSize
	bodySize := 0
	bodies := make([][]byte, len(items))
	values := reflect.ValueOf(items)
	for idx := range items {
		item := &items[idx]
		rowKey := item.Path
		if rowKey == "" {
			rowKey = item.ID
		}
		hasTime, updatedAt := rowVersion(item.UpdatedAt)
		if rowKey != "" {
			if old, ok := rows[rowKey]; ok &&
				hasTime && old.hasUpdatedAt && old.updatedAt == updatedAt {
				bodies[idx] = old.body
				bodySize += len(old.body)
				continue
			}
		}
		var row any = item
		if fields != nil {
			row = projectRowValue(values.Index(idx), selected)
		}
		body, err := json.Marshal(row)
		if err != nil {
			glog.Warningf("task list cache marshal failed: %v", err)
			return nil, false
		}
		c.rowsMu.Lock()
		c.rowMarshals++
		c.rowsMu.Unlock()
		bodies[idx] = body
		bodySize += len(body)
		if rowKey != "" {
			if old, ok := rows[rowKey]; ok {
				size -= len(old.body) + len(rowKey) + rowCacheEntryOverhead
			}
			rows[rowKey] = cachedRow{hasUpdatedAt: hasTime, updatedAt: updatedAt, body: body}
			size += len(body) + len(rowKey) + rowCacheEntryOverhead
		}
	}

	buf := make([]byte, 0, bodySize+len(items)+1)
	buf = append(buf, '[')
	for idx := range items {
		if idx > 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, bodies[idx]...)
	}
	buf = append(buf, ']')

	c.storeRowSet(key, &rowSet{rows: rows, size: size})
	return buf, true
}

// rowVersion returns the page-mtime token a cached row is valid for. A page
// without an mtime never matches a cached row, so its row is always re-encoded.
func rowVersion(updatedAt *time.Time) (bool, int64) {
	if updatedAt == nil {
		return false, 0
	}
	return true, updatedAt.UnixNano()
}

// storeRowSet keeps one row cache under the byte and entry-count budgets,
// evicting the oldest row sets when either is exceeded. A set larger than the
// whole budget is not kept; its rows are simply encoded again on the next build.
func (c *listCache) storeRowSet(key string, set *rowSet) {
	if c.maxRowBytes <= 0 || set.size > c.maxRowBytes {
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
	for (c.rowTotalBytes+set.size > c.maxRowBytes || len(c.rowOrder) >= listCacheMaxRowSets) &&
		len(c.rowOrder) > 0 {
		oldest := c.rowOrder[0]
		c.rowOrder = c.rowOrder[1:]
		old, ok := c.rowSets[oldest]
		if !ok {
			continue
		}
		c.rowTotalBytes -= old.size
		delete(c.rowSets, oldest)
	}
	if c.rowTotalBytes+set.size > c.maxRowBytes || len(c.rowOrder) >= listCacheMaxRowSets {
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
