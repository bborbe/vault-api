// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"fmt"
	"reflect"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

var _ = Describe("listCache row reuse", func() {
	exportTime := func() time.Time {
		return time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	}
	makeRows := func(at time.Time) []vaultapi.TaskItem {
		return []vaultapi.TaskItem{
			{
				ID:        "id-a",
				Path:      "25 Tasks/A.md",
				Title:     "A",
				Status:    "next",
				Phase:     "planning",
				Goals:     []string{"goal-a"},
				UpdatedAt: &at,
			},
			{
				ID:        "id-b",
				Path:      "25 Tasks/B.md",
				Title:     "B",
				Status:    "next",
				Phase:     "planning",
				Goals:     []string{"goal-a"},
				UpdatedAt: &at,
			},
			{
				ID:        "id-c",
				Path:      "25 Tasks/C.md",
				Title:     "C",
				Status:    "next",
				Phase:     "planning",
				Goals:     []string{"goal-a"},
				UpdatedAt: &at,
			},
		}
	}
	allIndexes := func(n int) []int {
		out := make([]int, n)
		for i := range out {
			out[i] = i
		}
		return out
	}

	It("bounds the row cache at 128 MiB and 256 row sets by default", func() {
		cache := newListCache()
		Expect(cache.maxRowBytes).To(Equal(listCacheMaxRowBytes))
		Expect(cache.maxRowBytes).To(Equal(128 << 20))
		Expect(cache.maxRowSets).To(Equal(listCacheMaxRowSets))
		Expect(cache.maxRowSets).To(Equal(256))
	})

	It("charges each cached row its map overhead so the row budget bounds the real memory", func() {
		// Measured on v0.98.0: the row-set maps held 103.94 MB while the
		// 64-byte charge left ~58 MB uncounted; a 200k-entry
		// map[string]cachedRow measures ~195 B/entry including a 37-byte key.
		Expect(rowCacheEntryOverhead).To(BeNumerically(">=", 128))
		cache := newListCache()
		tasks := makeRows(exportTime())
		indexes := allIndexes(len(tasks))
		_, ok := cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		set, found := cache.rowSets["0\x00*"]
		Expect(found).To(BeTrue())
		charged := 0
		for key, row := range set.base {
			charged += len(row.body) + len(key) + rowCacheEntryOverhead
		}
		for key, row := range set.overlay {
			if _, ok := set.base[key]; ok {
				continue
			}
			charged += len(row.body) + len(key) + rowCacheEntryOverhead
		}
		Expect(set.size).To(Equal(charged))
		Expect(cache.rowTotalBytes).To(Equal(charged))
	})

	It(
		"reuses unchanged rows and re-encodes only the changed row when the vault generation bumps",
		func() {
			cache := newListCache()
			tasks := makeRows(exportTime())
			indexes := allIndexes(len(tasks))

			first, ok := cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
			Expect(ok).To(BeTrue())
			Expect(cache.rowMarshals.Load()).To(Equal(int64(3)))
			Expect(cache.rowReuses.Load()).To(Equal(int64(0)))
			expected, ok := marshalTaskPartRows(tasks, indexes, nil)
			Expect(ok).To(BeTrue())
			Expect(first).To(Equal(expected))

			tasks[1].Title = "B changed"
			second, ok := cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
			Expect(ok).To(BeTrue())
			Expect(cache.rowMarshals.Load()).To(Equal(int64(4)))
			Expect(cache.rowReuses.Load()).To(Equal(int64(2)))
			expected, ok = marshalTaskPartRows(tasks, indexes, nil)
			Expect(ok).To(BeTrue())
			Expect(second).To(Equal(expected))
			Expect(string(second)).To(ContainSubstring("B changed"))
		},
	)

	It("re-encodes a row whose content changed even when its UpdatedAt did not move", func() {
		cache := newListCache()
		tasks := makeRows(exportTime())
		indexes := allIndexes(len(tasks))
		_, ok := cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())

		// Same UpdatedAt on every row: an mtime-only reuse key would serve the
		// cached row stale here.
		tasks[0].Status = "completed"
		second, ok := cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(cache.rowMarshals.Load()).To(Equal(int64(4)))
		Expect(cache.rowReuses.Load()).To(Equal(int64(2)))
		Expect(string(second)).To(ContainSubstring(`"status":"completed"`))
		expected, ok := marshalTaskPartRows(tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(second).To(Equal(expected))
	})

	It("reuses unchanged rows when the git export moves every row's UpdatedAt", func() {
		cache := newListCache()
		tasks := makeRows(exportTime())
		indexes := allIndexes(len(tasks))
		first, ok := cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(string(first)).To(ContainSubstring(`"updated_at":"2026-12-24T01:00:00Z"`))

		nextExport := exportTime().Add(time.Minute)
		for i := range tasks {
			tasks[i].UpdatedAt = &nextExport
		}
		second, ok := cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(cache.rowMarshals.Load()).To(Equal(int64(3)))
		Expect(cache.rowReuses.Load()).To(Equal(int64(3)))
		Expect(string(second)).To(ContainSubstring(`"updated_at":"2026-12-24T01:01:00Z"`))
		Expect(string(second)).NotTo(ContainSubstring(`"updated_at":"2026-12-24T01:00:00Z"`))
		expected, ok := marshalTaskPartRows(tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(second).To(Equal(expected))
	})

	It(
		"reuses rows when only unprojected fields move and re-encodes when a projected field changes",
		func() {
			cache := newListCache()
			tasks := makeRows(exportTime())
			indexes := allIndexes(len(tasks))
			fields := map[string]struct{}{"id": {}, "title": {}, "path": {}}
			_, ok := cache.marshalTaskPartRows("0\x00id,path,title", tasks, indexes, fields)
			Expect(ok).To(BeTrue())
			Expect(cache.rowMarshals.Load()).To(Equal(int64(3)))

			nextExport := exportTime().Add(time.Minute)
			tasks[0].Status = "completed"
			tasks[0].UpdatedAt = &nextExport
			second, ok := cache.marshalTaskPartRows("0\x00id,path,title", tasks, indexes, fields)
			Expect(ok).To(BeTrue())
			Expect(cache.rowMarshals.Load()).To(Equal(int64(3)))
			Expect(cache.rowReuses.Load()).To(Equal(int64(3)))
			expected, ok := marshalTaskPartRows(tasks, indexes, fields)
			Expect(ok).To(BeTrue())
			Expect(second).To(Equal(expected))

			tasks[0].Title = "A changed"
			third, ok := cache.marshalTaskPartRows("0\x00id,path,title", tasks, indexes, fields)
			Expect(ok).To(BeTrue())
			Expect(cache.rowMarshals.Load()).To(Equal(int64(4)))
			Expect(cache.rowReuses.Load()).To(Equal(int64(5)))
			expected, ok = marshalTaskPartRows(tasks, indexes, fields)
			Expect(ok).To(BeTrue())
			Expect(third).To(Equal(expected))
			Expect(string(third)).To(ContainSubstring("A changed"))
		},
	)

	It("splices the current updated_at into a reused row when the projection includes it", func() {
		cache := newListCache()
		tasks := makeRows(exportTime())
		indexes := allIndexes(len(tasks))
		fields := map[string]struct{}{"id": {}, "updated_at": {}}
		_, ok := cache.marshalTaskPartRows("0\x00id,updated_at", tasks, indexes, fields)
		Expect(ok).To(BeTrue())

		nextExport := exportTime().Add(time.Minute)
		for i := range tasks {
			tasks[i].UpdatedAt = &nextExport
		}
		second, ok := cache.marshalTaskPartRows("0\x00id,updated_at", tasks, indexes, fields)
		Expect(ok).To(BeTrue())
		Expect(cache.rowMarshals.Load()).To(Equal(int64(3)))
		Expect(cache.rowReuses.Load()).To(Equal(int64(3)))
		expected, ok := marshalTaskPartRows(tasks, indexes, fields)
		Expect(ok).To(BeTrue())
		Expect(second).To(Equal(expected))
	})

	It("re-encodes when a row gains or loses updated_at", func() {
		cache := newListCache()
		tasks := makeRows(exportTime())
		indexes := allIndexes(len(tasks))
		_, ok := cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())

		tasks[0].UpdatedAt = nil
		second, ok := cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(cache.rowMarshals.Load()).To(Equal(int64(4)))
		expected, ok := marshalTaskPartRows(tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(second).To(Equal(expected))

		restored := exportTime()
		tasks[0].UpdatedAt = &restored
		third, ok := cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(cache.rowMarshals.Load()).To(Equal(int64(5)))
		expected, ok = marshalTaskPartRows(tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(third).To(Equal(expected))
	})

	It("evicts the oldest row set when the row-set budget is exceeded", func() {
		cache := newListCache()
		cache.maxRowSets = 2
		tasks := makeRows(exportTime())
		indexes := allIndexes(len(tasks))
		for _, key := range []string{"0\x00*", "1\x00*", "2\x00*"} {
			_, ok := cache.marshalTaskPartRows(key, tasks, indexes, nil)
			Expect(ok).To(BeTrue())
		}
		Expect(cache.rowSets).To(HaveLen(2))
		Expect(cache.rowSets).NotTo(HaveKey("0\x00*"))
		Expect(cache.rowSets).To(HaveKey("1\x00*"))
		Expect(cache.rowSets).To(HaveKey("2\x00*"))
	})

	It("evicts the oldest row set when the row byte budget is exceeded", func() {
		cache := newListCache()
		tasks := makeRows(exportTime())
		indexes := allIndexes(len(tasks))
		_, ok := cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		oneSet := cache.rowTotalBytes
		Expect(oneSet).To(BeNumerically(">", 0))
		cache.maxRowBytes = oneSet

		_, ok = cache.marshalTaskPartRows("1\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(cache.rowSets).To(HaveLen(1))
		Expect(cache.rowSets).NotTo(HaveKey("0\x00*"))
		Expect(cache.rowSets).To(HaveKey("1\x00*"))
		Expect(cache.rowTotalBytes).To(Equal(oneSet))
	})

	It("caches nothing for a zero-row result", func() {
		cache := newListCache()
		body, ok := cache.marshalTaskPartRows("0\x00*", makeRows(exportTime()), nil, nil)
		Expect(ok).To(BeTrue())
		Expect(body).To(Equal([]byte("[]")))
		Expect(cache.rowSets).To(BeEmpty())
		Expect(cache.rowTotalBytes).To(Equal(0))
		Expect(cache.rowMarshals.Load()).To(Equal(int64(0)))

		body, ok = cache.marshalTaskPartRows("0\x00*", makeRows(exportTime()), []int{}, nil)
		Expect(ok).To(BeTrue())
		Expect(body).To(Equal([]byte("[]")))
		Expect(cache.rowSets).To(BeEmpty())
	})

	It("keeps no row set larger than the row byte budget", func() {
		cache := newListCache()
		cache.maxRowBytes = 8
		tasks := makeRows(exportTime())
		indexes := allIndexes(len(tasks))
		body, ok := cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(cache.rowSets).To(BeEmpty())
		Expect(cache.rowTotalBytes).To(Equal(0))
		expected, ok := marshalTaskPartRows(tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(body).To(Equal(expected))
	})

	It("does not cache rows without a path or id", func() {
		cache := newListCache()
		tasks := []vaultapi.TaskItem{{Title: "anonymous"}, {Title: "anonymous 2"}}
		indexes := allIndexes(len(tasks))
		body, ok := cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(cache.rowSets).To(BeEmpty())
		expected, ok := marshalTaskPartRows(tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(body).To(Equal(expected))
	})

	It("keeps rows outside the current matching set so another query can reuse them", func() {
		cache := newListCache()
		tasks := makeRows(exportTime())
		indexes := allIndexes(len(tasks))
		_, ok := cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(cache.rowMarshals.Load()).To(Equal(int64(3)))

		// A filtered query rebuilds the shared row set with its own matching
		// subset only; the rows it did not match must stay cached.
		_, ok = cache.marshalTaskPartRows("0\x00*", tasks, []int{0}, nil)
		Expect(ok).To(BeTrue())
		Expect(cache.rowMarshals.Load()).To(Equal(int64(3)))
		Expect(cache.rowReuses.Load()).To(Equal(int64(1)))
		set := cache.rowSets["0\x00*"]
		Expect(set.len()).To(Equal(3))
		Expect(set.has("25 Tasks/A.md")).To(BeTrue())
		Expect(set.has("25 Tasks/B.md")).To(BeTrue())
		Expect(set.has("25 Tasks/C.md")).To(BeTrue())

		// The next unfiltered build reuses every row again.
		second, ok := cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(cache.rowMarshals.Load()).To(Equal(int64(3)))
		Expect(cache.rowReuses.Load()).To(Equal(int64(4)))
		expected, ok := marshalTaskPartRows(tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(second).To(Equal(expected))
	})

	It("re-encodes a row whose content changed while it was outside the matching set", func() {
		cache := newListCache()
		tasks := makeRows(exportTime())
		indexes := allIndexes(len(tasks))
		_, ok := cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())

		tasks[2].Title = "C changed"
		_, ok = cache.marshalTaskPartRows("0\x00*", tasks, []int{0}, nil)
		Expect(ok).To(BeTrue())
		Expect(cache.rowMarshals.Load()).To(Equal(int64(3)))

		second, ok := cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(cache.rowMarshals.Load()).To(Equal(int64(4)))
		Expect(cache.rowReuses.Load()).To(Equal(int64(3)))
		Expect(string(second)).To(ContainSubstring("C changed"))
		expected, ok := marshalTaskPartRows(tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(second).To(Equal(expected))
	})

	It("matches the single marshal byte for byte on a cold and a warm build", func() {
		cache := newListCache()
		tasks := makeRows(exportTime())
		tasks[0].Title = "title <&> \"quoted\" \\ \n\t ünïcode"
		tasks[1].Goals = []string{"a", "b"}
		indexes := allIndexes(len(tasks))
		cold, ok := cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		warm, ok := cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		expected, ok := marshalTaskPartRows(tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(cold).To(Equal(expected))
		Expect(warm).To(Equal(expected))
	})

	It("sizes the part buffer from the previous row set so the build does not grow it", func() {
		cache := newListCache()
		tasks := makeRows(exportTime())
		indexes := allIndexes(len(tasks))
		cold, ok := cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		fullPlan := newRowEncodePlan(nil)
		fullCapacity := partBufferCapacity(tasks, indexes, cache.previousRowSet("0\x00*"), fullPlan)
		Expect(fullCapacity).To(BeNumerically(">=", len(cold)))

		fields := map[string]struct{}{"id": {}, "path": {}, "title": {}}
		projected, ok := cache.marshalTaskPartRows("0\x00id,path,title", tasks, indexes, fields)
		Expect(ok).To(BeTrue())
		projectedPlan := newRowEncodePlan(fields)
		projectedCapacity := partBufferCapacity(
			tasks, indexes, cache.previousRowSet("0\x00id,path,title"), projectedPlan,
		)
		Expect(projectedCapacity).To(BeNumerically(">=", len(projected)))
		Expect(projectedCapacity).To(BeNumerically("<", fullCapacity))

		oneCapacity := partBufferCapacity(tasks, []int{0}, cache.previousRowSet("0\x00*"), fullPlan)
		Expect(oneCapacity).To(BeNumerically("<", fullCapacity))
	})

	It("stores nothing when every row matches its cached content", func() {
		cache := newListCache()
		tasks := makeRows(exportTime())
		indexes := allIndexes(len(tasks))
		_, ok := cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		before := cache.rowSets["0\x00*"]
		Expect(before.overlay).To(BeEmpty())
		_, ok = cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(cache.rowSets["0\x00*"]).To(BeIdenticalTo(before))
	})

	It("adds a changed row to the overlay without copying the row set", func() {
		cache := newListCache()
		tasks := makeRows(exportTime())
		indexes := allIndexes(len(tasks))
		_, ok := cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		base := cache.rowSets["0\x00*"]
		tasks[1].Title = "B changed"
		_, ok = cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		set := cache.rowSets["0\x00*"]
		Expect(mapPointer(set.base)).To(Equal(mapPointer(base.base)))
		Expect(set.overlay).To(HaveLen(1))
		Expect(set.len()).To(Equal(3))
		Expect(cache.rowMarshals.Load()).To(Equal(int64(4)))
		expected, ok := marshalTaskPartRows(tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		second, ok := cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(second).To(Equal(expected))
	})

	It("folds the overlay into a fresh base once it outgrows the set", func() {
		base := make(map[string]cachedRow, 100)
		for i := 0; i < 100; i++ {
			base[fmt.Sprintf("row-%03d", i)] = cachedRow{hash: uint64(i), size: 10}
		}
		set := &rowSet{base: base, size: 1000}
		first := set.withEncoded(map[string]cachedRow{
			"row-001": {hash: 1001, size: 12},
		})
		Expect(mapPointer(first.base)).To(Equal(mapPointer(base)))
		Expect(first.overlay).To(HaveLen(1))
		// The shadowed base entry still holds its body and map slot until the
		// fold, so the budget charges both entries.
		Expect(first.size).To(Equal(1012))
		row, ok := first.get("row-001")
		Expect(ok).To(BeTrue())
		Expect(row.hash).To(Equal(uint64(1001)))
		row, ok = first.get("row-002")
		Expect(ok).To(BeTrue())
		Expect(row.hash).To(Equal(uint64(2)))

		cur := first
		for i := 0; i < 100; i++ {
			cur = cur.withEncoded(map[string]cachedRow{
				fmt.Sprintf("row-%03d", i): {hash: uint64(2000 + i), size: 12},
			})
		}
		// The overlay folded into a fresh base once it passed its share, and the
		// changes after the fold sit in a new overlay.
		Expect(mapPointer(cur.base)).NotTo(Equal(mapPointer(base)))
		Expect(cur.base).To(HaveLen(100))
		Expect(len(cur.overlay)).To(BeNumerically("<=", 76))
		row, ok = cur.get("row-000")
		Expect(ok).To(BeTrue())
		Expect(row.hash).To(Equal(uint64(2000)))
		row, ok = cur.get("row-099")
		Expect(ok).To(BeTrue())
		Expect(row.hash).To(Equal(uint64(2099)))
		// The folded set charges each row once, plus the rows encoded since.
		compacted := 0
		for _, row := range cur.base {
			compacted += row.size
		}
		Expect(cur.size).To(BeNumerically(">=", compacted))
		Expect(cur.size).To(BeNumerically("<=", compacted+len(cur.overlay)*12))
	})

	It("refreshes the eviction order when every row matches its cached content", func() {
		cache := newListCache()
		tasks := makeRows(exportTime())
		indexes := allIndexes(len(tasks))
		_, ok := cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		_, ok = cache.marshalTaskPartRows("1\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(cache.rowOrder).To(Equal([]string{"0\x00*", "1\x00*"}))
		_, ok = cache.marshalTaskPartRows("0\x00*", tasks, indexes, nil)
		Expect(ok).To(BeTrue())
		Expect(cache.rowOrder).To(Equal([]string{"1\x00*", "0\x00*"}))
	})
})

// mapPointer returns the identity of a map so a test can assert that two row
// sets share the same immutable base map.
func mapPointer(m map[string]cachedRow) uintptr {
	return reflect.ValueOf(m).Pointer()
}
