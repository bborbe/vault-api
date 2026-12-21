// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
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
		maxEntryBytes: listCacheMaxEntryBytes,
		maxTotalBytes: listCacheMaxTotalBytes,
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
	w http.ResponseWriter,
	index *vaultapi.Index,
	cache *listCache,
	filter vaultapi.TaskFilter,
	fields map[string]struct{},
	query url.Values,
) {
	key := taskListCacheKey(query, filter)
	excluded := index.ExcludedTasks(vaultValues(query))
	versions := index.TaskPartVersions()
	fragments := make([][]byte, 0, len(versions))
	total := 0
	var age int64
	for pos, version := range versions {
		age = max(age, version.AgeSeconds)
		partKey := taskPartCacheKey(key, pos)
		if body, count, hit := cache.get(partKey, vaultapi.NewListVersion(version.Generation)); hit {
			fragments = append(fragments, body)
			total += count
			continue
		}
		items, partAge, gen, ok := index.QueryTaskPart(filter, pos)
		if !ok {
			items, _, queryAge := index.QueryTasks(filter)
			writeTaskList(w, index, items, excluded, queryAge, fields)
			return
		}
		age = max(age, partAge)
		body, ok := marshalTaskPart(cache, items, gen, partKey, fields)
		if !ok {
			items, _, queryAge := index.QueryTasks(filter)
			writeTaskList(w, index, items, excluded, queryAge, fields)
			return
		}
		fragments = append(fragments, body)
		total += len(items)
	}
	writeTaskListBody(w, index, fragments, total, excluded, age)
}

// taskPartCacheKey is the cache key of one index's part of a query. The key
// carries the part's position because two indexes may share a VaultName and
// the position is the only stable identity.
func taskPartCacheKey(key string, pos int) string {
	return key + "\x00" + strconv.Itoa(pos)
}

// marshalTaskPart serialises one index's rows for the query and stores the
// fragment under the generation the rows were read at.
func marshalTaskPart(
	cache *listCache,
	items []vaultapi.TaskItem,
	generation uint64,
	partKey string,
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
	cache.put(partKey, vaultapi.NewListVersion(generation), body, len(items))
	return body, true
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
