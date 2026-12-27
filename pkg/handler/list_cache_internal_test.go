// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bborbe/vault/pkg/storage"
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
		build := func() listPartResult {
			builds.Add(1)
			close(started)
			<-release
			return listPartResult{
				body:       []byte(`[{"id":"a"}]`),
				total:      1,
				generation: 7,
				partAge:    3,
				ok:         true,
			}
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
		staleBuild := func() listPartResult {
			builds.Add(1)
			return listPartResult{
				body:       []byte(`[{"id":"old"}]`),
				total:      1,
				generation: 4,
				partAge:    1,
				ok:         true,
			}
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
		build := func() listPartResult {
			if builds.Add(1) == 1 {
				close(started)
				<-release
				return listPartResult{
					body:       []byte(`[{"id":"old"}]`),
					total:      1,
					generation: 4,
					partAge:    1,
					ok:         true,
				}
			}
			return listPartResult{
				body:       []byte(`[{"id":"new"}]`),
				total:      1,
				generation: 5,
				partAge:    2,
				ok:         true,
			}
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
				func() listPartResult {
					close(started)
					<-release
					return listPartResult{
						body:       []byte(`[{"id":"old"}]`),
						total:      1,
						generation: 4,
						partAge:    1,
						ok:         true,
					}
				},
			)
			oldResult <- partResult{body: body, total: total, age: age, ok: ok}
		}()
		<-started

		body, total, _, ok := cache.getOrBuild(
			context.Background(),
			"k\x000",
			vaultapi.NewListVersion(5),
			func() listPartResult {
				return listPartResult{
					body:       []byte(`[{"id":"new"}]`),
					total:      1,
					generation: 5,
					partAge:    2,
					ok:         true,
				}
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
		build := func() listPartResult {
			builds.Add(1)
			close(started)
			<-release
			return listPartResult{
				body:       []byte(`[{"id":"shared"}]`),
				total:      1,
				generation: 9,
				partAge:    4,
				ok:         true,
			}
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
		build := func() listPartResult {
			if builds.Add(1) == 1 {
				panic("encode exploded")
			}
			return listPartResult{
				body:       []byte(`[{"id":"recovered"}]`),
				total:      1,
				generation: 7,
				partAge:    2,
				ok:         true,
			}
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
		build := func() listPartResult {
			if builds.Add(1) == 1 {
				return listPartResult{}
			}
			return listPartResult{
				body:       []byte(`[{"id":"own"}]`),
				total:      1,
				generation: 7,
				partAge:    2,
				ok:         true,
			}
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

var _ = Describe("listCache generation retention", func() {
	It("drops superseded generation bodies when retain sees a new generation", func() {
		cache := newListCache()
		old := vaultapi.NewListVersion(1)
		cur := vaultapi.NewListVersion(2)
		cache.put("q1\x000", old, []byte("old-1"), 1)
		cache.put("q2\x000", old, []byte("old-2"), 1)
		Expect(cache.totalBytes).To(Equal(len("old-1") + len("old-2")))

		cache.retain([]vaultapi.TaskPartVersion{{Generation: 2}})
		Expect(cache.entries).To(BeEmpty())
		Expect(cache.totalBytes).To(Equal(0))
		_, _, ok := cache.get("q1\x000", old)
		Expect(ok).To(BeFalse())

		// A late flight for the superseded generation cannot re-add it.
		cache.put("q1\x000", old, []byte("late-old"), 1)
		Expect(cache.entries).To(BeEmpty())

		// The current generation is stored and served, and survives the next retain.
		cache.put("q1\x000", cur, []byte("new"), 1)
		body, _, ok := cache.get("q1\x000", cur)
		Expect(ok).To(BeTrue())
		Expect(body).To(Equal([]byte("new")))
		cache.retain([]vaultapi.TaskPartVersion{{Generation: 2}})
		_, _, ok = cache.get("q1\x000", cur)
		Expect(ok).To(BeTrue())
	})

	It("never moves a position's generation backwards on a late retain", func() {
		cache := newListCache()
		gen2 := vaultapi.NewListVersion(2)
		cache.put("q\x000", gen2, []byte("new"), 1)
		// A request that read the versions before the refresh still calls retain(1).
		cache.retain([]vaultapi.TaskPartVersion{{Generation: 1}})
		body, _, ok := cache.get("q\x000", gen2)
		Expect(ok).To(BeTrue())
		Expect(body).To(Equal([]byte("new")))
		Expect(cache.current[0]).To(Equal(uint64(2)))
	})

	It("keeps an in-flight request's body readable after retain drops its entry", func() {
		cache := newListCache()
		old := vaultapi.NewListVersion(1)
		cache.put("q\x000", old, []byte("body"), 1)
		body, _, ok := cache.get("q\x000", old)
		Expect(ok).To(BeTrue())

		cache.retain([]vaultapi.TaskPartVersion{{Generation: 2}})
		Expect(cache.entries).To(BeEmpty())
		Expect(body).To(Equal([]byte("body")))
	})

	It("holds no superseded body after the index refreshes", func() {
		ctx := context.Background()
		root := GinkgoT().TempDir()
		tasksDir := filepath.Join(root, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(root, "24 Goals"), 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(root, "23 Topics"), 0o700)).To(Succeed())
		taskPath := filepath.Join(tasksDir, "Alpha.md")
		write := func(status string) {
			Expect(os.WriteFile(
				taskPath,
				[]byte("---\ntitle: Alpha\nstatus: "+status+"\nphase: execution\n---\n\nBody\n"),
				0o600,
			)).To(Succeed())
		}
		write("next")
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		storageConfig.TopicsDir = "23 Topics"
		store := storage.NewPageStorage(storageConfig)
		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: root,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
			TopicsDir: "23 Topics",
		}, vaultapi.NewNoopMetrics())
		Expect(index.Build(ctx, store)).To(Succeed())
		cache := newListCache()
		fetch := func() []byte {
			recorder := httptest.NewRecorder()
			writeCachedTaskList(
				ctx, recorder, index, cache,
				vaultapi.TaskFilter{}, nil, url.Values{},
			)
			Expect(recorder.Code).To(Equal(http.StatusOK))
			return recorder.Body.Bytes()
		}

		first := fetch()
		gen1 := index.TaskPartVersions()[0].Generation
		Expect(cache.entries).NotTo(BeEmpty())
		for _, entry := range cache.entries {
			gen, ok := entry.version.Generation()
			Expect(ok).To(BeTrue())
			Expect(gen).To(Equal(gen1))
		}

		// A rebuild moves the generation; the next list request must drop the old body.
		write("completed")
		Expect(index.Build(ctx, store)).To(Succeed())
		gen2 := index.TaskPartVersions()[0].Generation
		Expect(gen2).NotTo(Equal(gen1))
		second := fetch()
		Expect(second).NotTo(Equal(first))
		Expect(cache.entries).NotTo(BeEmpty())
		for _, entry := range cache.entries {
			gen, ok := entry.version.Generation()
			Expect(ok).To(BeTrue())
			Expect(gen).To(Equal(gen2))
		}
		var cached int
		for _, entry := range cache.entries {
			cached += len(entry.body)
		}
		Expect(cache.totalBytes).To(Equal(cached))
		Expect(cached).To(BeNumerically("<", len(second)))
	})

	It("serves concurrent reads during eviction without a race", func() {
		cache := newListCache()
		for i := 0; i < 8; i++ {
			cache.put("q"+strconv.Itoa(i)+"\x000", vaultapi.NewListVersion(1), []byte("one"), 1)
		}
		var wg sync.WaitGroup
		stop := make(chan struct{})
		for r := 0; r < 8; r++ {
			wg.Add(1)
			go func(r int) {
				defer wg.Done()
				key := "q" + strconv.Itoa(r) + "\x000"
				for {
					select {
					case <-stop:
						return
					default:
					}
					if body, _, ok := cache.get(key, vaultapi.NewListVersion(1)); ok {
						_ = len(body)
					}
					if body, _, ok := cache.get(key, vaultapi.NewListVersion(2)); ok {
						_ = len(body)
					}
				}
			}(r)
		}
		for gen := uint64(2); gen < 50; gen++ {
			cache.retain([]vaultapi.TaskPartVersion{{Generation: gen}})
			for i := 0; i < 8; i++ {
				cache.put(
					"q"+strconv.Itoa(i)+"\x000",
					vaultapi.NewListVersion(gen),
					[]byte("body"),
					1,
				)
			}
		}
		close(stop)
		wg.Wait()
	})
	It("builds and caches archived rows even when the leader request context is cancelled", func() {
		vaultPath, err := os.MkdirTemp("", "vault-api-list-cancel")
		Expect(err).To(BeNil())
		DeferCleanup(func() { _ = os.RemoveAll(vaultPath) })
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())
		archiveDir := filepath.Join(vaultPath, "25 Tasks", "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(archiveDir, "Delta.md"),
			[]byte("---\ntask_identifier: task-delta\nstatus: in_progress\n---\n\nDelta\n"),
			0o600,
		)).To(Succeed())
		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, vaultapi.NewNoopMetrics())
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		Expect(index.Build(context.Background(), storage.NewPageStorage(storageConfig))).
			To(Succeed())

		cache := newListCache()
		filter := vaultapi.TaskFilter{}
		query := url.Values{}
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()
		writeCachedTaskList(
			cancelled, httptest.NewRecorder(), index, cache, filter, nil, query,
		)

		partVersion := index.TaskPartVersions()[0]
		key := url.QueryEscape(taskListCacheKey(query, filter)) +
			"\x00g" + strconv.FormatUint(partVersion.GapVersion, 10) + "\x000"
		version := vaultapi.NewListVersion(partVersion.Generation)
		Eventually(func() bool {
			body, _, ok := cache.get(key, version)
			return ok && strings.Contains(string(body), "Delta")
		}, 2*time.Second).Should(BeTrue())
	})
})

var _ = Describe("listCacheBudgetForLimit", func() {
	It("uses the full default when no memory limit is set", func() {
		Expect(listCacheBudgetForLimit(math.MaxInt64)).To(Equal(listCacheMaxTotalBytes))
		Expect(listCacheBudgetForLimit(0)).To(Equal(listCacheMaxTotalBytes))
	})

	It("takes at most listCacheLimitShare percent of a set memory limit", func() {
		// GOMEMLIMIT=1GiB: the row cache (256 MiB) and document cache (512 MiB)
		// are sized to their working sets, so the part cache yields to 10 % of
		// the limit instead of its 192 MiB default — together they took 960 MiB
		// of the 1 GiB limit and pinned the GC goal to the live heap.
		budget := listCacheBudgetForLimit(1 << 30)
		Expect(budget).To(Equal(int(int64(1<<30) / 100 * listCacheLimitShare)))
		Expect(budget).To(BeNumerically("<", listCacheMaxTotalBytes))
		// The largest part (private-agent, ~42 MB) still fits.
		Expect(budget).To(BeNumerically(">", 42<<20))
	})

	It("never raises the budget above the default", func() {
		Expect(listCacheBudgetForLimit(16 << 30)).To(Equal(listCacheMaxTotalBytes))
	})

	It("sizes a new list cache from the process memory limit", func() {
		cache := newListCache()
		Expect(cache.maxTotalBytes).To(BeNumerically(">", 0))
		Expect(cache.maxTotalBytes).To(BeNumerically("<=", listCacheMaxTotalBytes))
	})

	It("evicts parts once the memory-limit budget is full", func() {
		cache := newListCache()
		cache.maxTotalBytes = 8
		version := vaultapi.NewListVersion(1)
		cache.put("a\x000", version, make([]byte, 5), 1)
		cache.put("b\x000", version, make([]byte, 5), 1)
		_, _, ok := cache.get("a\x000", version)
		Expect(ok).To(BeFalse())
		_, _, ok = cache.get("b\x000", version)
		Expect(ok).To(BeTrue())
	})
})
