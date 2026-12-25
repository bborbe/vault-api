// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("documentCache", func() {
	var (
		dir  string
		path string
	)

	BeforeEach(func() {
		var err error
		dir, err = os.MkdirTemp("", "document-cache")
		Expect(err).To(BeNil())
		path = filepath.Join(dir, "Alpha.md")
		Expect(os.WriteFile(path, []byte("first"), 0o600)).To(Succeed())
	})

	AfterEach(func() {
		Expect(os.RemoveAll(dir)).To(Succeed())
	})

	// put stores body tagged with the page's current stat, as the read path
	// does when it captures the stat before reading the page.
	put := func(cache *documentCache, key, pagePath string, body []byte) {
		cache.put(key, pagePath, statDocumentPage(pagePath), body)
	}

	It("hits while the page keeps its size and mtime", func() {
		cache := newDocumentCache()
		put(cache, "k", path, []byte("body"))

		body, ok := cache.get("k", path)
		Expect(ok).To(BeTrue())
		Expect(body).To(Equal([]byte("body")))
	})

	It("misses when the page's mtime changes", func() {
		cache := newDocumentCache()
		put(cache, "k", path, []byte("body"))

		later := time.Now().Add(2 * time.Second)
		Expect(os.Chtimes(path, later, later)).To(Succeed())

		_, ok := cache.get("k", path)
		Expect(ok).To(BeFalse())
	})

	It("misses when the page's size changes", func() {
		cache := newDocumentCache()
		put(cache, "k", path, []byte("body"))

		Expect(os.WriteFile(path, []byte("longer"), 0o600)).To(Succeed())

		_, ok := cache.get("k", path)
		Expect(ok).To(BeFalse())
	})

	It("misses when the page is gone", func() {
		cache := newDocumentCache()
		put(cache, "k", path, []byte("body"))

		Expect(os.Remove(path)).To(Succeed())

		_, ok := cache.get("k", path)
		Expect(ok).To(BeFalse())
	})

	It("misses for a different key or a different path", func() {
		cache := newDocumentCache()
		put(cache, "k", path, []byte("body"))

		_, ok := cache.get("other", path)
		Expect(ok).To(BeFalse())

		other := filepath.Join(dir, "Beta.md")
		Expect(os.WriteFile(other, []byte("first"), 0o600)).To(Succeed())
		_, ok = cache.get("k", other)
		Expect(ok).To(BeFalse())
	})

	It("misses when the entry was tagged with a stat older than the page", func() {
		// The TOCTOU guard: the stat is captured before the page is read. If the
		// page changes in between, the body stored under the older stat must never
		// be served as a hit for the newer page.
		cache := newDocumentCache()
		oldStat := statDocumentPage(path)
		later := time.Now().Add(2 * time.Second)
		Expect(os.Chtimes(path, later, later)).To(Succeed())

		cache.put("k", path, oldStat, []byte("body"))

		_, ok := cache.get("k", path)
		Expect(ok).To(BeFalse())
	})

	It("does not store a body without a captured stat", func() {
		cache := newDocumentCache()
		cache.put("k", path, statDocumentPage(filepath.Join(dir, "missing.md")), []byte("body"))

		_, ok := cache.get("k", path)
		Expect(ok).To(BeFalse())
	})

	It("keys the same task id apart across vaults", func() {
		primary := workingTreeDocumentKey("private-personal", "task-1")
		attached := workingTreeDocumentKey("seibert-brogrammers", "task-1")
		Expect(primary).NotTo(Equal(attached))

		cache := newDocumentCache()
		put(cache, primary, path, []byte("primary body"))

		_, ok := cache.get(attached, path)
		Expect(ok).To(BeFalse())
		body, ok := cache.get(primary, path)
		Expect(ok).To(BeTrue())
		Expect(body).To(Equal([]byte("primary body")))
	})

	It("evicts an entry by key", func() {
		cache := newDocumentCache()
		put(cache, "k1", path, []byte("one"))
		put(cache, "k2", path, []byte("two"))

		cache.evict("k1")

		_, ok := cache.get("k1", path)
		Expect(ok).To(BeFalse())
		body, ok := cache.get("k2", path)
		Expect(ok).To(BeTrue())
		Expect(body).To(Equal([]byte("two")))
		Expect(cache.totalBytes).To(Equal(len("two")))
	})

	It("evicts every entry rendered from a path, whatever its key", func() {
		cache := newDocumentCache()
		other := filepath.Join(dir, "Beta.md")
		Expect(os.WriteFile(other, []byte("first"), 0o600)).To(Succeed())
		put(cache, "old-id", path, []byte("one"))
		put(cache, "new-id", path, []byte("two"))
		put(cache, "other", other, []byte("three"))

		cache.evictPath(path)

		_, ok := cache.get("old-id", path)
		Expect(ok).To(BeFalse())
		_, ok = cache.get("new-id", path)
		Expect(ok).To(BeFalse())
		body, ok := cache.get("other", other)
		Expect(ok).To(BeTrue())
		Expect(body).To(Equal([]byte("three")))
		Expect(cache.totalBytes).To(Equal(len("three")))
		Expect(cache.order).To(Equal([]string{"other"}))
	})

	It("serves concurrent gets and puts without a race", func() {
		cache := newDocumentCache()
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				for j := range 200 {
					key := "k" + strconv.Itoa((i+j)%4)
					if j%2 == 0 {
						cache.put(key, path, statDocumentPage(path), []byte("body"))
					} else {
						cache.get(key, path)
					}
					if j%50 == 0 {
						cache.evictPath(path)
					}
				}
			}(i)
		}
		wg.Wait()
	})

	It("evicts the oldest entry when the entry budget is full", func() {
		cache := newDocumentCache()
		cache.maxEntries = 4
		paths := make([]string, 0, cache.maxEntries+1)
		for i := range cache.maxEntries + 1 {
			p := filepath.Join(dir, "page"+strconv.Itoa(i)+".md")
			Expect(os.WriteFile(p, []byte("x"), 0o600)).To(Succeed())
			paths = append(paths, p)
		}
		for i, p := range paths[:cache.maxEntries] {
			put(cache, "k"+strconv.Itoa(i), p, []byte("body"))
		}
		put(cache, "new", paths[cache.maxEntries], []byte("body"))

		_, ok := cache.get("k0", paths[0])
		Expect(ok).To(BeFalse())
		_, ok = cache.get("k1", paths[1])
		Expect(ok).To(BeTrue())
		_, ok = cache.get("new", paths[cache.maxEntries])
		Expect(ok).To(BeTrue())
	})

	It("sizes its default budgets to the operator-approved 128 MiB document cache", func() {
		// The 512 MiB budget that held the whole ~265 MB working set was cut to
		// 128 MiB on 2026-12-25 (operator card f22846e5f8196295ea6c5668cb905fbe)
		// to restore GC headroom under the 1 GiB GOMEMLIMIT: the live heap sat
		// at 871.82 MB with the document cache the largest single retainer
		// (242.14 MB). 16,384 entries still bound the cache, and 128 MiB holds
		// the hot half of the 8,837-document working set.
		Expect(documentCacheMaxEntries).To(BeNumerically(">=", 8837))
		Expect(documentCacheMaxTotalBytes).To(Equal(128 << 20))
	})

	It("does not cache a body larger than the per-entry cap", func() {
		cache := newDocumentCache()
		put(cache, "k", path, make([]byte, documentCacheMaxEntryBytes+1))

		_, ok := cache.get("k", path)
		Expect(ok).To(BeFalse())
	})

	It("evicts the oldest entries to stay within the total byte budget", func() {
		cache := newDocumentCache()
		cache.maxTotalBytes = 10
		first := filepath.Join(dir, "First.md")
		second := filepath.Join(dir, "Second.md")
		Expect(os.WriteFile(first, []byte("x"), 0o600)).To(Succeed())
		Expect(os.WriteFile(second, []byte("x"), 0o600)).To(Succeed())

		put(cache, "first", first, []byte("123456"))
		put(cache, "second", second, []byte("abcdef"))
		Expect(cache.totalBytes).To(Equal(6))
		_, ok := cache.get("first", first)
		Expect(ok).To(BeFalse())

		put(cache, "third", path, []byte("xyz"))
		Expect(cache.totalBytes).To(Equal(9))
		_, ok = cache.get("second", second)
		Expect(ok).To(BeTrue())
		_, ok = cache.get("third", path)
		Expect(ok).To(BeTrue())
	})

	It("replaces an entry for the same key and charges only the new size", func() {
		cache := newDocumentCache()
		put(cache, "k", path, []byte("old"))
		put(cache, "k", path, []byte("newer-body"))

		body, ok := cache.get("k", path)
		Expect(ok).To(BeTrue())
		Expect(body).To(Equal([]byte("newer-body")))
		Expect(cache.totalBytes).To(Equal(len("newer-body")))
		Expect(cache.order).To(HaveLen(1))
	})

	It("treats a nil cache as disabled", func() {
		var cache *documentCache
		cache.put("k", path, statDocumentPage(path), []byte("body"))
		cache.evict("k")
		cache.evictPath(path)

		_, ok := cache.get("k", path)
		Expect(ok).To(BeFalse())
	})
})
