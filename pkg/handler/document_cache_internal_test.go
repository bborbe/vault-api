// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"os"
	"path/filepath"
	"strconv"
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

	It("hits while the page keeps its size and mtime", func() {
		cache := newDocumentCache()
		cache.put("k", path, []byte("body"))

		body, ok := cache.get("k", path)
		Expect(ok).To(BeTrue())
		Expect(body).To(Equal([]byte("body")))
	})

	It("misses when the page's mtime changes", func() {
		cache := newDocumentCache()
		cache.put("k", path, []byte("body"))

		later := time.Now().Add(2 * time.Second)
		Expect(os.Chtimes(path, later, later)).To(Succeed())

		_, ok := cache.get("k", path)
		Expect(ok).To(BeFalse())
	})

	It("misses when the page's size changes", func() {
		cache := newDocumentCache()
		cache.put("k", path, []byte("body"))

		Expect(os.WriteFile(path, []byte("longer"), 0o600)).To(Succeed())

		_, ok := cache.get("k", path)
		Expect(ok).To(BeFalse())
	})

	It("misses when the page is gone", func() {
		cache := newDocumentCache()
		cache.put("k", path, []byte("body"))

		Expect(os.Remove(path)).To(Succeed())

		_, ok := cache.get("k", path)
		Expect(ok).To(BeFalse())
	})

	It("misses for a different key or a different path", func() {
		cache := newDocumentCache()
		cache.put("k", path, []byte("body"))

		_, ok := cache.get("other", path)
		Expect(ok).To(BeFalse())

		other := filepath.Join(dir, "Beta.md")
		Expect(os.WriteFile(other, []byte("first"), 0o600)).To(Succeed())
		_, ok = cache.get("k", other)
		Expect(ok).To(BeFalse())
	})

	It("evicts the oldest entry when the entry budget is full", func() {
		cache := newDocumentCache()
		paths := make([]string, 0, documentCacheMaxEntries+1)
		for i := range documentCacheMaxEntries + 1 {
			p := filepath.Join(dir, "page"+strconv.Itoa(i)+".md")
			Expect(os.WriteFile(p, []byte("x"), 0o600)).To(Succeed())
			paths = append(paths, p)
		}
		for i, p := range paths[:documentCacheMaxEntries] {
			cache.put("k"+strconv.Itoa(i), p, []byte("body"))
		}
		cache.put("new", paths[documentCacheMaxEntries], []byte("body"))

		_, ok := cache.get("k0", paths[0])
		Expect(ok).To(BeFalse())
		_, ok = cache.get("k1", paths[1])
		Expect(ok).To(BeTrue())
		_, ok = cache.get("new", paths[documentCacheMaxEntries])
		Expect(ok).To(BeTrue())
	})

	It("does not cache a body larger than the per-entry cap", func() {
		cache := newDocumentCache()
		cache.put("k", path, make([]byte, documentCacheMaxEntryBytes+1))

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

		cache.put("first", first, []byte("123456"))
		cache.put("second", second, []byte("abcdef"))
		Expect(cache.totalBytes).To(Equal(6))
		_, ok := cache.get("first", first)
		Expect(ok).To(BeFalse())

		cache.put("third", path, []byte("xyz"))
		Expect(cache.totalBytes).To(Equal(9))
		_, ok = cache.get("second", second)
		Expect(ok).To(BeTrue())
		_, ok = cache.get("third", path)
		Expect(ok).To(BeTrue())
	})

	It("replaces an entry for the same key and charges only the new size", func() {
		cache := newDocumentCache()
		cache.put("k", path, []byte("old"))
		cache.put("k", path, []byte("newer-body"))

		body, ok := cache.get("k", path)
		Expect(ok).To(BeTrue())
		Expect(body).To(Equal([]byte("newer-body")))
		Expect(cache.totalBytes).To(Equal(len("newer-body")))
		Expect(cache.order).To(HaveLen(1))
	})

	It("treats a nil cache as disabled", func() {
		var cache *documentCache
		cache.put("k", path, []byte("body"))

		_, ok := cache.get("k", path)
		Expect(ok).To(BeFalse())
	})
})
