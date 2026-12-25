// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

const (
	// documentCacheMaxEntries bounds how many rendered task documents one
	// handler keeps.
	//
	// It is sized to the caller's working set, not to a few hundred pages:
	// attention-controller's task-index build reads GET /api/v1/tasks/{id} for
	// every anchored task (8,837 in private-personal on 2026-12-24), and a
	// cache smaller than that scan thrashes — every scan evicts what the
	// previous one cached, so every read re-reads the page and re-parses its
	// frontmatter (measured 3.52% of one core in a 30 s profile, 2026-12-24).
	// 16,384 entries leaves room for the anchored set plus ordinary detail
	// reads.
	documentCacheMaxEntries = 16384
	// documentCacheMaxEntryBytes skips caching a response larger than this.
	documentCacheMaxEntryBytes = 8 << 20
	// documentCacheMaxTotalBytes bounds the memory all cached documents together
	// hold. The 8,837 anchored task documents in private-personal render to
	// roughly 265 MB (mean ~30 KB each; their pages total 209 MB). The 512 MiB
	// budget that held the whole working set was cut to 128 MiB on 2026-12-25
	// (operator card f22846e5f8196295ea6c5668cb905fbe, "Approve the next cut —
	// lower the doc-cache and row-cache body budgets"): with the live heap at
	// 871.82 MB against the 1 GiB GOMEMLIMIT the GC goal was pinned to the live
	// heap (6.0 collections a second, gcBgMarkWorker 22.74 % of one core in the
	// 180 s profile), and the document cache was the largest single retainer
	// (242.14 MB, heap profile
	// /Users/bborbe/Library/Application Support/vault-api-gc-evidence/va-20261225-1913-heap.pb.gz).
	// 128 MiB keeps the hot half of the working set while restoring GC
	// headroom; a scan that misses re-reads the page (3.52 % of one core at the
	// pre-cache baseline).
	documentCacheMaxTotalBytes = 128 << 20
)

// documentPageStat is the page's size and modification time, captured no later
// than the moment its content was read.
type documentPageStat struct {
	size    int64
	modTime time.Time
	ok      bool
}

// statDocumentPage stats path when it is a regular file. ok is false for a
// missing path, a directory, or any stat error.
func statDocumentPage(path string) documentPageStat {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return documentPageStat{}
	}
	return documentPageStat{size: info.Size(), modTime: info.ModTime(), ok: true}
}

// documentCacheEntry is one rendered working-tree task document and the page
// stat it was rendered from.
type documentCacheEntry struct {
	path    string
	size    int64
	modTime time.Time
	body    []byte
}

// documentCache memoises the serialised response of GET /api/v1/tasks/{id} for
// the working-tree view, keyed on the vault and task id and validated against
// the page file's size and modification time.
//
// The task-document read was the top vault-api cost in the busy-fleet 30 s
// profile (2.19 s of 6.88 s = 32%): every request re-read the page through the
// page storage and re-encoded the whole document. A cached entry is served only
// while the page at the same path still has the cached size and mtime, so any
// edit — vault-api's own write or an external one — misses the cache and
// re-reads. Every API write also evicts its page's entry, which covers a
// same-size edit inside the filesystem's timestamp granularity. A missing or
// unreadable page never hits the cache. A hit skips the page read, so
// vault_api_file_reads_total{kind="page_read"} does not move on a repeat read of
// an unchanged page.
//
// The stat an entry is tagged with is taken BEFORE the page is read, never
// after: a body is therefore never paired with a stat newer than itself. If the
// page changes between the stat and the read, the entry carries the older stat
// and the next get sees a mismatch (a miss), never a stale hit.
//
// The budgets are sized to the caller's working set rather than to a few
// hundred pages: attention-controller's task-index build reads GET
// /api/v1/tasks/{id} for every anchored task (8,837 in private-personal on
// 2026-12-24, ~265 MB rendered), so a smaller cache evicts what the previous
// scan cached and the next scan re-reads every page again.
type documentCache struct {
	mu            sync.Mutex
	entries       map[string]documentCacheEntry
	order         []string
	totalBytes    int
	maxEntries    int
	maxEntryBytes int
	maxTotalBytes int
}

func newDocumentCache() *documentCache {
	return &documentCache{
		entries:       map[string]documentCacheEntry{},
		maxEntries:    documentCacheMaxEntries,
		maxEntryBytes: documentCacheMaxEntryBytes,
		maxTotalBytes: documentCacheMaxTotalBytes,
	}
}

// get returns the cached body when the page at path still has the cached size
// and modification time.
func (c *documentCache) get(key, path string) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	stat := statDocumentPage(path)
	if !stat.ok {
		return nil, false
	}
	c.mu.Lock()
	entry, ok := c.entries[key]
	c.mu.Unlock()
	if !ok || entry.path != path || entry.size != stat.size ||
		!entry.modTime.Equal(stat.modTime) {
		return nil, false
	}
	return entry.body, true
}

// put stores the rendered body under key tagged with the stat captured before
// the page was read. The caller supplies the stat; put never stats the page
// itself, so a change that lands after the read cannot tag the old body with a
// newer stat. A body without a stat or over the per-entry budget is not stored.
// Replacing a key charges only the new body, and the oldest entries are evicted
// until both budgets hold.
func (c *documentCache) put(key, path string, stat documentPageStat, body []byte) {
	if c == nil || !stat.ok || len(body) > c.maxEntryBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, found := c.entries[key]; found {
		c.totalBytes -= len(existing.body)
		delete(c.entries, key)
		c.dropOrderLocked(key)
	}
	for len(c.order) >= c.maxEntries ||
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
	c.entries[key] = documentCacheEntry{
		path:    path,
		size:    stat.size,
		modTime: stat.modTime,
		body:    body,
	}
	c.order = append(c.order, key)
	c.totalBytes += len(body)
}

// evict drops the entry stored under key, if any.
func (c *documentCache) evict(key string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, found := c.entries[key]
	if !found {
		return
	}
	c.totalBytes -= len(entry.body)
	delete(c.entries, key)
	c.dropOrderLocked(key)
}

// evictPath drops every entry rendered from the page at path, whatever key it
// was stored under — a re-addressed task keeps its path while its id changes,
// so the old id's key must go too.
func (c *documentCache) evictPath(path string) {
	if c == nil || path == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	kept := c.order[:0]
	for _, key := range c.order {
		entry, found := c.entries[key]
		if found && entry.path == path {
			c.totalBytes -= len(entry.body)
			delete(c.entries, key)
			continue
		}
		kept = append(kept, key)
	}
	c.order = kept
}

// evictDocument drops the cached working-tree response for a document the API
// has just written. The stat check would miss it anyway; eviction also covers a
// same-size write that leaves the page's mtime unchanged.
func evictDocument(deps writeDeps, document document) {
	if deps.docCache == nil {
		return
	}
	deps.docCache.evict(workingTreeDocumentKey(document.vault, document.item.ID))
	deps.docCache.evictPath(document.absPath)
}

// evictDocumentPath drops the cached working-tree response for a page written
// at a vault-relative path (a create or reopen, which have no loaded document).
func evictDocumentPath(deps writeDeps, vaultPath, relPath string) {
	if deps.docCache == nil {
		return
	}
	deps.docCache.evictPath(workingTreeDocumentAbsPath(vaultPath, relPath))
}

// dropOrderLocked removes key from the insertion-order list. The caller holds
// c.mu for writing.
func (c *documentCache) dropOrderLocked(key string) {
	for i, entry := range c.order {
		if entry == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			return
		}
	}
}

// workingTreeDocumentKey names a working-tree document read in the cache.
func workingTreeDocumentKey(vault, id string) string {
	return vault + "\x00" + id
}

// workingTreeDocumentAbsPath resolves the page path a cache lookup stats from
// the vault root and the index item's vault-relative path.
func workingTreeDocumentAbsPath(vaultPath, itemPath string) string {
	return filepath.Join(vaultPath, filepath.FromSlash(itemPath))
}

// cachedWorkingTreeDocument returns the cached response body for a working-tree
// task-document read when the page is unchanged since it was rendered. It
// resolves the task through the index without reading the page, so a hit skips
// the page read as well as the encoding.
func cachedWorkingTreeDocument(
	deps writeDeps,
	id, vault string,
) ([]byte, bool) {
	if deps.docCache == nil {
		return nil, false
	}
	item, vaultPath, vaultName, ok := resolveWorkingTreeTask(deps, id, vault)
	if !ok {
		return nil, false
	}
	return deps.docCache.get(
		workingTreeDocumentKey(vaultName, item.ID),
		workingTreeDocumentAbsPath(vaultPath, item.Path),
	)
}

// writeCachedDocument answers with a body the document cache already rendered.
func writeCachedDocument(w http.ResponseWriter, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// writeWorkingTreeDocument answers a working-tree task-document read from a
// freshly loaded document, rendering it once and caching the serialised body
// for the next read. The entry is tagged with the stat captured before the page
// was read, never a fresh stat of its own.
func writeWorkingTreeDocument(w http.ResponseWriter, deps writeDeps, document document) {
	// An archived document is never resolved by cachedWorkingTreeDocument (the
	// cache serves live rows only), so caching it would store a dead entry.
	if document.archivedPath == "" && deps.docCache != nil && document.absPath != "" &&
		document.absStat.ok {
		body, err := json.Marshal(document.view())
		if err == nil {
			body = append(body, '\n')
			deps.docCache.put(
				workingTreeDocumentKey(document.vault, document.item.ID),
				document.absPath,
				document.absStat,
				body,
			)
			writeCachedDocument(w, body)
			return
		}
	}
	writeJSON(w, http.StatusOK, document.view())
}

// resolveWorkingTreeTask finds the indexed task a working-tree read would serve,
// without reading its page. ok=false means the read does not resolve to an
// indexed task — the load path then answers the 404/422 itself. The lookup
// order mirrors serveWorkingTreeDocument: a named vault is resolved there and
// only there; an unnamed read tries the primary vault, then attached vaults.
func resolveWorkingTreeTask(
	deps writeDeps,
	id string,
	vault string,
) (vaultapi.TaskItem, string, string, bool) {
	if vault != "" {
		return resolveNamedWorkingTreeTask(deps, id, vault)
	}
	item, found, invalid := deps.index.GetTask(id)
	if found {
		return item, deps.vaultPath, deps.vault, true
	}
	if invalid != "" {
		return vaultapi.TaskItem{}, "", "", false
	}
	// Live rows only: an archived row (primary or attached) is served by the load
	// path, which applies the archive precedence and fail-closed answers.
	for _, extra := range deps.index.AttachedIndexes() {
		item, found, _ := extra.GetTask(id)
		if found {
			cfg := extra.Config()
			return item, cfg.VaultPath, cfg.VaultName, true
		}
	}
	return vaultapi.TaskItem{}, "", "", false
}

// resolveNamedWorkingTreeTask resolves a task in the vault the read named.
func resolveNamedWorkingTreeTask(
	deps writeDeps,
	id string,
	vault string,
) (vaultapi.TaskItem, string, string, bool) {
	if deps.isPrimaryVault(vault) {
		item, found, invalid := deps.index.GetTask(id)
		if !found || invalid != "" {
			return vaultapi.TaskItem{}, "", "", false
		}
		return item, deps.vaultPath, deps.vault, true
	}
	target, ok := deps.index.VaultIndex(vault)
	if !ok {
		return vaultapi.TaskItem{}, "", "", false
	}
	item, found, invalid := target.GetTask(id)
	if !found || invalid != "" {
		return vaultapi.TaskItem{}, "", "", false
	}
	cfg := target.Config()
	return item, cfg.VaultPath, cfg.VaultName, true
}
