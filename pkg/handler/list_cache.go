// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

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
		maxEntryBytes: listCacheMaxEntryBytes,
		maxTotalBytes: listCacheMaxTotalBytes,
		current:       make(map[int]uint64),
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
	c.entries[key] = listCacheEntry{version: version, body: body, total: total}
	c.order = append(c.order, key)
	c.totalBytes += len(body)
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

// listPartBuild builds one cache part: the rows of one index for the query,
// serialised, with the generation and index age they were read at.
type listPartBuild func() (body []byte, total int, generation uint64, partAge int64, ok bool)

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
	cache.retain(versions)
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
				tasks, indexes, partAge, gen, ok := index.TaskPartRows(filter, pos)
				if !ok {
					return nil, 0, 0, 0, false
				}
				body, ok := marshalTaskPartRows(tasks, indexes, fields)
				if !ok {
					return nil, 0, 0, 0, false
				}
				return body, len(indexes), gen, partAge, true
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
