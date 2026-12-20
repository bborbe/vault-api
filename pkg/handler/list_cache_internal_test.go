// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"strconv"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

var _ = Describe("listCache", func() {
	versionOf := func() vaultapi.ListVersion {
		return vaultapi.NewIndex(vaultapi.Config{}, nil).ListVersion()
	}

	It("returns an entry for the same version and misses for any other", func() {
		cache := newListCache()
		version := versionOf()
		cache.put("k", version, []byte("[]"), 0)

		body, total, ok := cache.get("k", version)
		Expect(ok).To(BeTrue())
		Expect(body).To(Equal([]byte("[]")))
		Expect(total).To(Equal(0))

		// A zero ListVersion carries no generations, so it never equals a real one.
		_, _, ok = cache.get("k", vaultapi.ListVersion{})
		Expect(ok).To(BeFalse())
		_, _, ok = cache.get("other", version)
		Expect(ok).To(BeFalse())
	})

	It("evicts the oldest entry when the entry budget is full", func() {
		cache := newListCache()
		version := versionOf()
		for i := 0; i < listCacheMaxEntries; i++ {
			cache.put(strconv.Itoa(i), version, []byte("x"), 1)
		}
		cache.put("overflow", version, []byte("y"), 1)

		_, _, ok := cache.get("0", version)
		Expect(ok).To(BeFalse())
		_, _, ok = cache.get("overflow", version)
		Expect(ok).To(BeTrue())
	})

	It("refuses an entry larger than the per-entry budget", func() {
		cache := &listCache{
			entries:       map[string]listCacheEntry{},
			maxEntryBytes: 8,
			maxTotalBytes: 16,
		}
		version := versionOf()
		cache.put("big", version, make([]byte, 9), 0)

		_, _, ok := cache.get("big", version)
		Expect(ok).To(BeFalse())
	})

	It("stores an entry larger than the old 32 MiB cap within the new per-entry budget", func() {
		cache := newListCache()
		version := versionOf()
		cache.put("unfiltered", version, make([]byte, 33<<20), 1)

		body, total, ok := cache.get("unfiltered", version)
		Expect(ok).To(BeTrue())
		Expect(len(body)).To(Equal(33 << 20))
		Expect(total).To(Equal(1))
	})

	It("replaces an entry for the same key and charges only the new size", func() {
		cache := newListCache()
		version := versionOf()
		cache.put("k", version, []byte("old"), 1)
		cache.put("k", version, []byte("new-body"), 2)

		body, total, ok := cache.get("k", version)
		Expect(ok).To(BeTrue())
		Expect(body).To(Equal([]byte("new-body")))
		Expect(total).To(Equal(2))
		Expect(cache.totalBytes).To(Equal(len("new-body")))
	})
})
