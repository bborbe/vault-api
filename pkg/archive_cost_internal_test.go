// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"fmt"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Archive lookup cost", func() {
	// 40,000 archived pages: a lookup miss and the empty archive subsets must not
	// build or sort the table. The derived slices and counts are computed once
	// per published archive change, so a request costs O(1) when no unreadable
	// or open archived page exists.
	const pageCount = 40000

	buildIndex := func(entries []ArchiveEntry) *Index {
		index := NewIndex(Config{
			VaultPath: "/tmp/vault",
			VaultName: "test",
			TasksDir:  "25 Tasks",
		}, NewNoopMetrics())
		index.mu.Lock()
		index.setArchiveLocked(archiveByPathOf(entries))
		index.mu.Unlock()
		return index
	}

	terminalEntries := func() []ArchiveEntry {
		entries := make([]ArchiveEntry, 0, pageCount)
		for i := 0; i < pageCount; i++ {
			name := fmt.Sprintf("Task-%05d", i)
			entries = append(entries, ArchiveEntry{
				TaskIdentifier: fmt.Sprintf("id-%05d", i),
				Title:          name,
				Slug:           slugify(name),
				Path:           fmt.Sprintf("25 Tasks/archive/2026/12/01/%s.md", name),
				Status:         "completed",
			})
		}
		return entries
	}

	It("allocates nothing for a miss or an empty subset with 40,000 archived pages", func() {
		index := buildIndex(terminalEntries())

		var found bool
		allocs := testing.AllocsPerRun(200, func() {
			_, found = index.GetArchivedTask("missing-id")
		})
		Expect(found).To(BeFalse())
		Expect(allocs).To(Equal(float64(0)), "GetArchivedTask miss")

		var open []ArchiveEntry
		allocs = testing.AllocsPerRun(200, func() {
			index.mu.RLock()
			open = index.nonTerminalArchiveEntriesLocked()
			index.mu.RUnlock()
		})
		Expect(open).To(BeEmpty())
		Expect(allocs).To(Equal(float64(0)), "empty non-terminal list")

		var excluded []ExcludedPage
		allocs = testing.AllocsPerRun(200, func() {
			index.mu.RLock()
			excluded = archiveExcludedPages("test", index.archiveUnreadableList)
			index.mu.RUnlock()
		})
		Expect(excluded).To(BeEmpty())
		Expect(allocs).To(Equal(float64(0)), "empty excluded pages")
	})

	It("allocates nothing for a miss with one unreadable page among 40,000", func() {
		entries := terminalEntries()
		entries[0] = ArchiveEntry{
			Title:      "Broken",
			Slug:       "broken",
			Path:       "25 Tasks/archive/2026/12/01/Broken.md",
			Unreadable: true,
			Raw:        []byte("task_identifier: id-broken\nbad: [unclosed\n"),
		}
		index := buildIndex(entries)

		var found bool
		allocs := testing.AllocsPerRun(200, func() {
			_, found = index.GetArchivedTask("missing-id")
		})
		Expect(found).To(BeFalse())
		Expect(allocs).To(Equal(float64(0)), "miss with one unreadable page")

		entry, found := index.GetArchivedTask("id-broken")
		Expect(found).To(BeTrue())
		Expect(entry.Path).To(Equal("25 Tasks/archive/2026/12/01/Broken.md"))
	})
})
