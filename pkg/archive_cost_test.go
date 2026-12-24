// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"fmt"
	"testing"
)

// TestArchiveLookupAllocations pins the per-request archive cost at 40,000
// archived pages: a lookup miss and the empty archive subsets must not build or
// sort the table. The derived slices and counts are computed once per published
// archive change, so a request costs O(1) when no unreadable or open archived
// page exists.
func TestArchiveLookupAllocations(t *testing.T) {
	const pageCount = 40000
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
	index := NewIndex(Config{
		VaultPath: "/tmp/vault",
		VaultName: "test",
		TasksDir:  "25 Tasks",
	}, NewNoopMetrics())
	index.mu.Lock()
	index.setArchiveLocked(archiveByPathOf(entries))
	index.mu.Unlock()

	if allocs := testing.AllocsPerRun(200, func() {
		if _, found := index.GetArchivedTask("missing-id"); found {
			t.Fatal("unexpected hit")
		}
	}); allocs != 0 {
		t.Fatalf("GetArchivedTask miss allocated %.1f objects, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(200, func() {
		index.mu.RLock()
		got := index.nonTerminalArchiveEntriesLocked()
		index.mu.RUnlock()
		if len(got) != 0 {
			t.Fatal("unexpected open archived rows")
		}
	}); allocs != 0 {
		t.Fatalf("empty non-terminal list allocated %.1f objects, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(200, func() {
		index.mu.RLock()
		got := archiveExcludedPages("test", index.archiveUnreadableList)
		index.mu.RUnlock()
		if len(got) != 0 {
			t.Fatal("unexpected excluded pages")
		}
	}); allocs != 0 {
		t.Fatalf("empty excluded pages allocated %.1f objects, want 0", allocs)
	}

	// One unreadable page among 40,000: a miss scans only the unreadable subset
	// and allocates nothing.
	withUnreadable := append([]ArchiveEntry(nil), entries...)
	withUnreadable[0] = ArchiveEntry{
		Title:      "Broken",
		Slug:       "broken",
		Path:       "25 Tasks/archive/2026/12/01/Broken.md",
		Unreadable: true,
		Raw:        []byte("task_identifier: id-broken\nbad: [unclosed\n"),
	}
	index.mu.Lock()
	index.setArchiveLocked(archiveByPathOf(withUnreadable))
	index.mu.Unlock()
	if allocs := testing.AllocsPerRun(200, func() {
		if _, found := index.GetArchivedTask("missing-id"); found {
			t.Fatal("unexpected hit")
		}
	}); allocs != 0 {
		t.Fatalf("GetArchivedTask miss with one unreadable page allocated %.1f, want 0", allocs)
	}
	entry, found := index.GetArchivedTask("id-broken")
	if !found || entry.Path != "25 Tasks/archive/2026/12/01/Broken.md" {
		t.Fatalf("exact unreadable identifier lookup failed: found=%v entry=%q", found, entry.Path)
	}
}
