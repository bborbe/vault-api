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
	// listCacheMaxEntries bounds how many distinct list queries one handler keeps
	// serialised. A client polls a handful of fixed queries, so this leaves ample
	// room for every consumer while an adversarial query set cannot grow the map
	// without bound.
	listCacheMaxEntries = 32
	// listCacheMaxEntryBytes skips caching a response larger than this. A full
	// unfiltered list at a huge corpus is not worth holding in memory; recomputing
	// it is cheaper than retaining it.
	listCacheMaxEntryBytes = 32 << 20
	// listCacheMaxTotalBytes bounds the memory all cached entries together hold.
	listCacheMaxTotalBytes = 64 << 20
)

// listCache memoises the serialised items of one task list query, keyed on the
// query and the index version the items were built from. A hit skips both the
// row projection and the JSON encoding of every row, which is where a polled list
// spends its CPU. The envelope fields that move without a row change
// (index_age_seconds) are written fresh on every request, so a hit is as fresh as
// an uncached read for everything the index version does not cover.
type listCache struct {
	mu         sync.RWMutex
	entries    map[string]listCacheEntry
	order      []string
	totalBytes int
}

// listCacheEntry is one cached items payload and the version it was built from.
type listCacheEntry struct {
	version vaultapi.ListVersion
	body    []byte
	total   int
}

func newListCache() *listCache {
	return &listCache{entries: make(map[string]listCacheEntry)}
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
	if len(body) > listCacheMaxEntryBytes {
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
		(c.totalBytes+len(body) > listCacheMaxTotalBytes && len(c.order) > 0) {
		oldest := c.order[0]
		c.order = c.order[1:]
		entry, found := c.entries[oldest]
		if !found {
			continue
		}
		c.totalBytes -= len(entry.body)
		delete(c.entries, oldest)
	}
	if c.totalBytes+len(body) > listCacheMaxTotalBytes {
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

// writeCachedTaskList answers a task list read through the cache. The version is
// read BEFORE the rows are queried: an index change landing during the query
// leaves the entry under the older version, which the next request misses, so a
// hit can never serve a row set older than the version it reports.
func writeCachedTaskList(
	w http.ResponseWriter,
	index *vaultapi.Index,
	cache *listCache,
	filter vaultapi.TaskFilter,
	fields map[string]struct{},
	query url.Values,
) {
	version := index.ListVersion()
	key := taskListCacheKey(query, filter)
	excluded := index.ExcludedTasks(vaultValues(query))
	if body, total, hit := cache.get(key, version); hit {
		writeTaskListBody(w, index, body, total, excluded, index.ListAgeSeconds())
		return
	}
	items, _, age := index.QueryTasks(filter)
	var rows any = items
	if fields != nil {
		rows = projectRows(items, fields)
	}
	body, err := json.Marshal(rows)
	if err != nil {
		glog.Warningf("task list cache marshal failed: %v", err)
		writeTaskList(w, index, items, excluded, age, fields)
		return
	}
	cache.put(key, version, body, len(items))
	writeTaskListBody(w, index, body, len(items), excluded, age)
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

// rawListResponse mirrors vaultapi.ListResponse with its items already encoded.
// It exists because ListResponse[T] carries a []T items field, so
// ListResponse[json.RawMessage] would wrap the pre-encoded array in a second
// array. The tags and field order match ListResponse exactly, keeping the wire
// shape unchanged.
type rawListResponse struct {
	Items           json.RawMessage         `json:"items"`
	Total           int                     `json:"total"`
	Warnings        int                     `json:"warnings"`
	IndexAgeSeconds int64                   `json:"index_age_seconds"`
	Excluded        []vaultapi.ExcludedPage `json:"excluded,omitempty"`
	Vaults          []string                `json:"vaults,omitempty"`
}

// writeTaskListBody answers a task list from serialised items, reusing the exact
// bytes the list encodes to while writing the envelope fields that move without a
// row change fresh.
func writeTaskListBody(
	w http.ResponseWriter,
	index *vaultapi.Index,
	itemsJSON []byte,
	total int,
	excluded []vaultapi.ExcludedPage,
	age int64,
) {
	writeJSON(w, http.StatusOK, rawListResponse{
		Items:           json.RawMessage(itemsJSON),
		Total:           total,
		Warnings:        len(excluded),
		Excluded:        excluded,
		IndexAgeSeconds: age,
		Vaults:          index.IndexedVaults(),
	})
}
