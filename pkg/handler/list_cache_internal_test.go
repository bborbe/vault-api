// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"time"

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

var _ = Describe("listCache shared encode", func() {
	type partResult struct {
		body  []byte
		total int
		age   int64
		ok    bool
	}

	flightWaiters := func(cache *listCache, key string) int {
		cache.flightsMu.Lock()
		defer cache.flightsMu.Unlock()
		flight, ok := cache.flights[key]
		if !ok {
			return -1
		}
		return flight.waiters
	}

	It("shares one encode across concurrent misses of the same part key and generation", func() {
		cache := newListCache()
		version := vaultapi.NewListVersion(7)
		started := make(chan struct{})
		release := make(chan struct{})
		var builds atomic.Int32
		build := func() ([]byte, int, uint64, int64, bool) {
			builds.Add(1)
			close(started)
			<-release
			return []byte(`[{"id":"a"}]`), 1, 7, 3, true
		}

		const waiters = 4
		results := make(chan partResult, waiters+1)
		call := func() {
			body, total, age, ok := cache.getOrBuild(context.Background(), "k\x000", version, build)
			results <- partResult{body: body, total: total, age: age, ok: ok}
		}
		go call()
		<-started
		for i := 0; i < waiters; i++ {
			go call()
		}
		Eventually(func() int { return flightWaiters(cache, "k\x000") }).Should(Equal(waiters))
		close(release)

		for i := 0; i < waiters+1; i++ {
			Eventually(results).Should(Receive(Equal(partResult{
				body:  []byte(`[{"id":"a"}]`),
				total: 1,
				age:   3,
				ok:    true,
			})))
		}
		Expect(builds.Load()).To(Equal(int32(1)))
	})

	It("never serves a waiter rows older than the generation it asked for", func() {
		cache := newListCache()
		version := vaultapi.NewListVersion(5)
		var builds atomic.Int32
		staleBuild := func() ([]byte, int, uint64, int64, bool) {
			builds.Add(1)
			return []byte(`[{"id":"old"}]`), 1, 4, 1, true
		}

		body, _, _, ok := cache.getOrBuild(context.Background(), "k\x000", version, staleBuild)
		Expect(ok).To(BeFalse())
		Expect(body).To(BeNil())
		Expect(builds.Load()).To(BeNumerically(">=", int32(1)))
		_, _, hit := cache.get("k\x000", vaultapi.NewListVersion(4))
		Expect(hit).To(BeFalse())
	})

	It("builds for itself when the shared flight returns an older generation", func() {
		cache := newListCache()
		version := vaultapi.NewListVersion(5)
		started := make(chan struct{})
		release := make(chan struct{})
		var builds atomic.Int32
		build := func() ([]byte, int, uint64, int64, bool) {
			if builds.Add(1) == 1 {
				close(started)
				<-release
				return []byte(`[{"id":"old"}]`), 1, 4, 1, true
			}
			return []byte(`[{"id":"new"}]`), 1, 5, 2, true
		}

		leaderResult := make(chan partResult, 1)
		go func() {
			body, total, age, ok := cache.getOrBuild(context.Background(), "k\x000", version, build)
			leaderResult <- partResult{body: body, total: total, age: age, ok: ok}
		}()
		<-started
		waiterResult := make(chan partResult, 1)
		go func() {
			body, total, age, ok := cache.getOrBuild(context.Background(), "k\x000", version, build)
			waiterResult <- partResult{body: body, total: total, age: age, ok: ok}
		}()
		Eventually(func() int { return flightWaiters(cache, "k\x000") }).Should(Equal(1))
		close(release)

		Eventually(leaderResult).Should(Receive(Equal(partResult{
			body:  []byte(`[{"id":"new"}]`),
			total: 1,
			age:   2,
			ok:    true,
		})))
		Eventually(waiterResult).Should(Receive(Equal(partResult{
			body:  []byte(`[{"id":"new"}]`),
			total: 1,
			age:   2,
			ok:    true,
		})))
	})

	It("does not join an older flight when a newer generation is requested", func() {
		cache := newListCache()
		started := make(chan struct{})
		release := make(chan struct{})
		oldResult := make(chan partResult, 1)
		go func() {
			body, total, age, ok := cache.getOrBuild(
				context.Background(),
				"k\x000",
				vaultapi.NewListVersion(4),
				func() ([]byte, int, uint64, int64, bool) {
					close(started)
					<-release
					return []byte(`[{"id":"old"}]`), 1, 4, 1, true
				},
			)
			oldResult <- partResult{body: body, total: total, age: age, ok: ok}
		}()
		<-started

		body, total, _, ok := cache.getOrBuild(
			context.Background(),
			"k\x000",
			vaultapi.NewListVersion(5),
			func() ([]byte, int, uint64, int64, bool) {
				return []byte(`[{"id":"new"}]`), 1, 5, 2, true
			},
		)
		Expect(ok).To(BeTrue())
		Expect(body).To(Equal([]byte(`[{"id":"new"}]`)))
		Expect(total).To(Equal(1))

		close(release)
		Eventually(oldResult).Should(Receive(Equal(partResult{
			body:  []byte(`[{"id":"old"}]`),
			total: 1,
			age:   1,
			ok:    true,
		})))
	})

	It("keeps serving waiters when the leading request is cancelled", func() {
		cache := newListCache()
		version := vaultapi.NewListVersion(9)
		started := make(chan struct{})
		release := make(chan struct{})
		var builds atomic.Int32
		build := func() ([]byte, int, uint64, int64, bool) {
			builds.Add(1)
			close(started)
			<-release
			return []byte(`[{"id":"shared"}]`), 1, 9, 4, true
		}

		leaderCtx, cancelLeader := context.WithCancel(context.Background())
		leaderResult := make(chan partResult, 1)
		go func() {
			body, total, age, ok := cache.getOrBuild(leaderCtx, "k\x000", version, build)
			leaderResult <- partResult{body: body, total: total, age: age, ok: ok}
		}()
		<-started

		waiterResult := make(chan partResult, 1)
		go func() {
			body, total, age, ok := cache.getOrBuild(context.Background(), "k\x000", version, build)
			waiterResult <- partResult{body: body, total: total, age: age, ok: ok}
		}()
		Eventually(func() int { return flightWaiters(cache, "k\x000") }).Should(Equal(1))

		cancelLeader()
		Eventually(leaderResult).Should(Receive(Equal(partResult{ok: false})))
		close(release)

		Eventually(waiterResult).Should(Receive(Equal(partResult{
			body:  []byte(`[{"id":"shared"}]`),
			total: 1,
			age:   4,
			ok:    true,
		})))
		Expect(builds.Load()).To(Equal(int32(1)))
	})

	It("recovers a panic in the flight encode and lets the caller build for itself", func() {
		cache := newListCache()
		version := vaultapi.NewListVersion(7)
		var builds atomic.Int32
		build := func() ([]byte, int, uint64, int64, bool) {
			if builds.Add(1) == 1 {
				panic("encode exploded")
			}
			return []byte(`[{"id":"recovered"}]`), 1, 7, 2, true
		}

		body, total, age, ok := cache.getOrBuild(context.Background(), "k\x000", version, build)
		Expect(ok).To(BeTrue())
		Expect(body).To(Equal([]byte(`[{"id":"recovered"}]`)))
		Expect(total).To(Equal(1))
		Expect(age).To(Equal(int64(2)))
		Expect(builds.Load()).To(Equal(int32(2)))
		_, _, hit := cache.get("k\x000", version)
		Expect(hit).To(BeTrue())
		Expect(flightWaiters(cache, "k\x000")).To(Equal(-1))
	})

	It("falls back to its own build when the shared flight fails", func() {
		cache := newListCache()
		version := vaultapi.NewListVersion(7)
		var builds atomic.Int32
		build := func() ([]byte, int, uint64, int64, bool) {
			if builds.Add(1) == 1 {
				return nil, 0, 0, 0, false
			}
			return []byte(`[{"id":"own"}]`), 1, 7, 2, true
		}

		body, _, _, ok := cache.getOrBuild(context.Background(), "k\x000", version, build)
		Expect(ok).To(BeTrue())
		Expect(body).To(Equal([]byte(`[{"id":"own"}]`)))
		Expect(builds.Load()).To(Equal(int32(2)))
	})

	It("does not let an older generation overwrite a newer cached entry", func() {
		cache := newListCache()
		cache.put("k", vaultapi.NewListVersion(5), []byte(`[{"id":"new"}]`), 1)
		cache.put("k", vaultapi.NewListVersion(4), []byte(`[{"id":"old"}]`), 1)

		body, _, ok := cache.get("k", vaultapi.NewListVersion(5))
		Expect(ok).To(BeTrue())
		Expect(body).To(Equal([]byte(`[{"id":"new"}]`)))
		_, _, ok = cache.get("k", vaultapi.NewListVersion(4))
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

var _ = Describe("listCache row reuse", func() {
	It("re-encodes only the rows whose page mtime moved", func() {
		cache := newListCache()
		first := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
		items := []vaultapi.TaskItem{
			{ID: "a", Path: "25 Tasks/A.md", Title: "Alpha", UpdatedAt: &first},
			{ID: "b", Path: "25 Tasks/B.md", Title: "Bravo", UpdatedAt: &first},
		}

		body, ok := cache.marshalTaskPart("k\x000", items, nil)
		Expect(ok).To(BeTrue())
		expected, err := json.Marshal(items)
		Expect(err).NotTo(HaveOccurred())
		Expect(body).To(Equal(expected))
		Expect(cache.rowMarshals).To(Equal(int64(2)))

		// One page moved: only its row is re-encoded, the other is reused.
		second := first.Add(time.Second)
		items[1].UpdatedAt = &second
		items[1].Title = "Bravo Two"
		body, ok = cache.marshalTaskPart("k\x000", items, nil)
		Expect(ok).To(BeTrue())
		expected, err = json.Marshal(items)
		Expect(err).NotTo(HaveOccurred())
		Expect(body).To(Equal(expected))
		Expect(cache.rowMarshals).To(Equal(int64(3)))

		// Nothing moved: every row is reused.
		body, ok = cache.marshalTaskPart("k\x000", items, nil)
		Expect(ok).To(BeTrue())
		Expect(body).To(Equal(expected))
		Expect(cache.rowMarshals).To(Equal(int64(3)))
	})

	It("reuses projected rows and always re-encodes a row with no mtime", func() {
		cache := newListCache()
		stamp := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
		fields := map[string]struct{}{"title": {}}
		items := []vaultapi.TaskItem{
			{ID: "a", Path: "25 Tasks/A.md", Title: "Alpha", UpdatedAt: &stamp},
			{ID: "b", Path: "25 Tasks/B.md", Title: "Bravo"},
		}

		body, ok := cache.marshalTaskPart("p", items, fields)
		Expect(ok).To(BeTrue())
		Expect(string(body)).To(MatchJSON(`[{"title":"Alpha"},{"title":"Bravo"}]`))
		Expect(cache.rowMarshals).To(Equal(int64(2)))

		body, ok = cache.marshalTaskPart("p", items, fields)
		Expect(ok).To(BeTrue())
		Expect(string(body)).To(MatchJSON(`[{"title":"Alpha"},{"title":"Bravo"}]`))
		// A has an mtime and is reused; B has none, so it is encoded again.
		Expect(cache.rowMarshals).To(Equal(int64(3)))
	})
})

var _ = Describe("listCache row cache bounds", func() {
	It("never stores a row set for an empty result", func() {
		cache := newListCache()
		for i := 0; i < 1000; i++ {
			body, ok := cache.marshalTaskPart(
				taskRowCacheKey(0, map[string]struct{}{"title": {}, strconv.Itoa(i): {}}),
				nil,
				nil,
			)
			Expect(ok).To(BeTrue())
			Expect(string(body)).To(Equal("[]"))
		}
		Expect(cache.rowTotalBytes).To(Equal(0))
		Expect(cache.rowSets).To(BeEmpty())
	})

	It("counts each row's key and overhead against the row budget", func() {
		cache := newListCache()
		first := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
		items := []vaultapi.TaskItem{
			{ID: "a", Path: "25 Tasks/A.md", Title: "Alpha", UpdatedAt: &first},
		}
		_, ok := cache.marshalTaskPart("rows", items, nil)
		Expect(ok).To(BeTrue())
		row := cache.rowSets["rows"].rows["25 Tasks/A.md"]
		Expect(cache.rowTotalBytes).To(Equal(
			len(row.body) + len("25 Tasks/A.md") + rowCacheEntryOverhead,
		))
	})

	It("caps the number of row sets kept", func() {
		cache := newListCache()
		for i := 0; i < listCacheMaxRowSets+50; i++ {
			cache.storeRowSet(strconv.Itoa(i), &rowSet{
				rows: map[string]cachedRow{"a": {body: []byte("x")}},
				size: 1,
			})
		}
		Expect(len(cache.rowSets)).To(BeNumerically("<=", listCacheMaxRowSets))
		Expect(cache.rowTotalBytes).To(BeNumerically("<=", cache.maxRowBytes))
	})
})
