// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/bborbe/vault-cli/pkg/domain"
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

// mutatingStore wraps a PageStorage and runs mutate once, on the first ListPages
// call. That is the only seam that produces a commit landing *during* the apply:
// headTick scans, applies, then re-scans with no hook in between, so the tree has
// to move from inside the read the apply performs.
//
// It embeds the interface rather than reimplementing it, so it keeps compiling
// when the interface grows — only the one method under test is overridden.
type mutatingStore struct {
	storage.PageStorage
	mutate func()
	fired  bool
}

func (m *mutatingStore) ListPages(
	ctx context.Context,
	vaultPath string,
	pagesDir string,
) ([]*domain.Page, error) {
	if !m.fired {
		m.fired = true
		m.mutate()
	}
	return m.PageStorage.ListPages(ctx, vaultPath, pagesDir)
}

// ReadPage is the method the apply actually uses to bring a changed page into the
// index, so the mutation fires here. ListPages stays wrapped too: whichever read
// the apply reaches first is the moment the commit lands.
func (m *mutatingStore) ReadPage(
	ctx context.Context,
	vaultPath string,
	pagesDir string,
	name string,
) (*domain.Page, error) {
	if !m.fired {
		m.fired = true
		m.mutate()
	}
	return m.PageStorage.ReadPage(ctx, vaultPath, pagesDir, name)
}

var _ = Describe("headTick consistency guard", func() {
	var (
		ctx  context.Context
		root string
		cfg  vaultapi.Config
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		root, err = os.MkdirTemp("", "vault-api-headtick")
		Expect(err).NotTo(HaveOccurred())
		for _, dir := range []string{"tasks", "goals", "topics"} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o700)).To(Succeed())
		}
		cfg = vaultapi.Config{
			VaultPath: root, VaultName: "head",
			TasksDir: "tasks", GoalsDir: "goals", TopicsDir: "topics",
		}
	})

	AfterEach(func() { _ = os.RemoveAll(root) })

	// run drives one headTick over a vault holding one page, with the given tree
	// mutation performed from inside the apply's read. It returns the index and the
	// head the tick was told to reach.
	run := func(mutate func()) *vaultapi.Index {
		tasksDir := filepath.Join(root, "tasks")
		writeTaskPage(tasksDir, "First", "First")

		realStore := storage.NewPageStorage(storage.DefaultConfig())
		index := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(index.Build(ctx, realStore)).To(Succeed())

		state, err := vaultapi.ScanPageState(cfg)
		Expect(err).NotTo(HaveOccurred())

		// A second page so the tick has one change to apply.
		writeTaskPage(tasksDir, "Second", "Second")

		app := &application{}
		lastFull := time.Now()
		store := &mutatingStore{PageStorage: realStore, mutate: mutate}
		app.headTick(ctx, index, store, cfg, state, "next-head", &lastFull)
		return index
	}

	It("adopts the head when the page set is stable across the apply", func() {
		index := run(func() {})
		Expect(index.Head()).To(Equal("next-head"))
	})

	It("refuses the head when the tree moved during the apply", func() {
		index := run(func() {
			// A commit landing mid-apply: a third page the scan that produced `next`
			// never saw.
			writeTaskPage(filepath.Join(root, "tasks"), "Landed", "Landed")
		})
		// Not adopting leaves the loop's HEAD gate true, so the next tick diffs the
		// remainder instead of stamping a head the index does not match.
		Expect(index.Head()).NotTo(Equal("next-head"))
	})
})

// writeTaskPage writes a minimal readable task page, named and titled by title.
func writeTaskPage(dir, title, name string) {
	body := "---\ntitle: " + title + "\nstatus: in_progress\n---\n\nBody\n"
	Expect(os.WriteFile(filepath.Join(dir, name+".md"), []byte(body), 0o600)).To(Succeed())
}
