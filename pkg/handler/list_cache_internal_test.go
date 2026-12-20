// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

	It("keys a part entry on its single generation", func() {
		cache := newListCache()
		cache.put("k\x000", vaultapi.NewListVersion(3), []byte(`[{"id":"a"}]`), 1)

		body, _, ok := cache.get("k\x000", vaultapi.NewListVersion(3))
		Expect(ok).To(BeTrue())
		Expect(body).To(Equal([]byte(`[{"id":"a"}]`)))

		_, _, ok = cache.get("k\x000", vaultapi.NewListVersion(4))
		Expect(ok).To(BeFalse())
	})
})

var _ = Describe("writeTaskListBody fragments", func() {
	It("writes one flat items array from the per-index fragments", func() {
		index := vaultapi.NewIndex(vaultapi.Config{VaultName: "private-personal"}, nil)
		recorder := httptest.NewRecorder()
		writeTaskListBody(
			recorder,
			index,
			[][]byte{
				[]byte(`[{"id":"a"}]`),
				[]byte(`[]`),
				[]byte(`[{"id":"b"},{"id":"c"}]`),
			},
			3,
			nil,
			5,
		)

		Expect(recorder.Code).To(Equal(http.StatusOK))
		var body struct {
			Items           []map[string]any `json:"items"`
			Total           int              `json:"total"`
			IndexAgeSeconds int64            `json:"index_age_seconds"`
		}
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		Expect(body.Total).To(Equal(3))
		Expect(body.IndexAgeSeconds).To(Equal(int64(5)))
		Expect(body.Items).To(HaveLen(3))
	})

	It("returns the inner bytes of a JSON array fragment and nil otherwise", func() {
		Expect(jsonArrayInner([]byte(`[{"a":1}]`))).To(Equal([]byte(`{"a":1}`)))
		Expect(jsonArrayInner([]byte(`[]`))).To(BeEmpty())
		Expect(jsonArrayInner([]byte(`{"a":1}`))).To(BeNil())
		Expect(jsonArrayInner([]byte(`[`))).To(BeNil())
	})
})
