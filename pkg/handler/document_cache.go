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
	documentCacheMaxEntries = 256
	// documentCacheMaxEntryBytes skips caching a response larger than this.
	documentCacheMaxEntryBytes = 8 << 20
	// documentCacheMaxTotalBytes bounds the memory all cached documents together
	// hold. A task document is a few KB, so this leaves room for hundreds of
	// tasks while an adversarial id set cannot grow the cache without bound.
	documentCacheMaxTotalBytes = 32 << 20
)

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
// re-reads. A missing or unreadable page never hits the cache. A hit skips the
// page read, so vault_api_file_reads_total{kind="page_read"} does not move on a
// repeat read of an unchanged page.
type documentCache struct {
	mu            sync.Mutex
	entries       map[string]documentCacheEntry
	order         []string
	totalBytes    int
	maxEntryBytes int
	maxTotalBytes int
}

func newDocumentCache() *documentCache {
	return &documentCache{
		entries:       map[string]documentCacheEntry{},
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
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return nil, false
	}
	c.mu.Lock()
	entry, ok := c.entries[key]
	c.mu.Unlock()
	if !ok || entry.path != path || entry.size != info.Size() ||
		!entry.modTime.Equal(info.ModTime()) {
		return nil, false
	}
	return entry.body, true
}

// put stores the rendered body under key when the page at path is a regular
// file and the body fits the per-entry and total budgets, replacing any
// previous entry for key and evicting the oldest entries until both budgets
// hold.
func (c *documentCache) put(key, path string, body []byte) {
	if c == nil || len(body) > c.maxEntryBytes {
		return
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, found := c.entries[key]; found {
		c.totalBytes -= len(existing.body)
		delete(c.entries, key)
		c.dropOrderLocked(key)
	}
	for len(c.order) >= documentCacheMaxEntries ||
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
		size:    info.Size(),
		modTime: info.ModTime(),
		body:    body,
	}
	c.order = append(c.order, key)
	c.totalBytes += len(body)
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
func cachedWorkingTreeDocument(deps writeDeps, id, vault string) ([]byte, bool) {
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
// for the next read.
func writeWorkingTreeDocument(w http.ResponseWriter, deps writeDeps, document document) {
	if deps.docCache != nil && document.absPath != "" {
		body, err := json.Marshal(document.view())
		if err == nil {
			body = append(body, '\n')
			deps.docCache.put(
				workingTreeDocumentKey(document.vault, document.item.ID),
				document.absPath,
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
	return resolveAttachedWorkingTreeTask(deps, id)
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
	item, cfg, invalid, found := deps.index.GetAttachedTaskInVault(vault, id)
	if !found || invalid != "" {
		return vaultapi.TaskItem{}, "", "", false
	}
	return item, cfg.VaultPath, cfg.VaultName, true
}

// resolveAttachedWorkingTreeTask resolves a task that lives in an attached
// vault.
func resolveAttachedWorkingTreeTask(
	deps writeDeps,
	id string,
) (vaultapi.TaskItem, string, string, bool) {
	item, cfg, found := deps.index.GetAttachedTask(id)
	if !found {
		return vaultapi.TaskItem{}, "", "", false
	}
	return item, cfg.VaultPath, cfg.VaultName, true
}
