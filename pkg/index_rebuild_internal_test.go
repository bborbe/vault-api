// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	stderrors "errors"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/bborbe/vault-cli/pkg/domain"
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("retryAdopt", func() {
	ctx := context.Background()

	// outcomes answers each attempt with the next outcome and counts the calls.
	outcomes := func(calls *int, list ...adoptOutcome) func() (adoptOutcome, error) {
		return func() (adoptOutcome, error) {
			outcome := list[*calls]
			*calls++
			return outcome, nil
		}
	}
	raced := func(n int) []adoptOutcome {
		return make([]adoptOutcome, n) // adoptRaced is the zero value
	}

	It("repeats a raced attempt until the swap succeeds", func() {
		calls := 0
		outcome, err := retryAdopt(ctx, outcomes(&calls, adoptRaced, adoptRaced, adoptDone))
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(adoptDone))
		Expect(calls).To(Equal(3))
	})

	It("reports a rebuild superseded on the last attempt as superseded, not as a failure", func() {
		calls := 0
		list := append(raced(maxAdoptAttempts-1), adoptSuperseded)
		outcome, err := retryAdopt(ctx, outcomes(&calls, list...))
		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(adoptSuperseded))
		Expect(calls).To(Equal(maxAdoptAttempts))
	})

	It("gives up after the last raced attempt", func() {
		calls := 0
		_, err := retryAdopt(ctx, outcomes(&calls, raced(maxAdoptAttempts+1)...))
		Expect(err).To(MatchError(ContainSubstring("not swapped in")))
		Expect(calls).To(Equal(maxAdoptAttempts))
	})

	It("stops on an error and on a cancelled context", func() {
		failure := stderrors.New("git failed")
		_, err := retryAdopt(ctx, func() (adoptOutcome, error) { return adoptRaced, failure })
		Expect(err).To(MatchError(failure))

		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		calls := 0
		_, err = retryAdopt(cancelled, outcomes(&calls, adoptRaced, adoptDone))
		Expect(err).To(MatchError(context.Canceled))
		Expect(calls).To(Equal(1))
	})
})

// hookedStore runs hook once, on the first page a catch-up reads: the only moment
// a spec can act while a catch-up is under way.
type hookedStore struct {
	storage.PageStorage
	hook func()
}

func (s *hookedStore) ReadPage(
	ctx context.Context,
	vaultPath string,
	pagesDir string,
	name string,
) (*domain.Page, error) {
	if hook := s.hook; hook != nil {
		s.hook = nil
		hook()
	}
	return s.PageStorage.ReadPage(ctx, vaultPath, pagesDir, name)
}

var _ = Describe("swapping a rebuilt index in", func() {
	var (
		ctx    context.Context
		cfg    Config
		store  *hookedStore
		served *Index
	)

	// built returns an index over the committed vault.
	built := func() *Index {
		index := NewIndex(cfg, NewNoopMetrics())
		Expect(index.Build(ctx, store)).To(Succeed())
		return index
	}

	BeforeEach(func() {
		ctx = context.Background()
		root := GinkgoT().TempDir()
		page := func(name, status string) {
			Expect(os.WriteFile(
				filepath.Join(root, "T", name+".md"),
				[]byte("---\nstatus: "+status+"\nphase: todo\n---\n\nBody\n"), 0o600,
			)).To(Succeed())
		}
		for _, dir := range []string{"T", "G", "P"} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o750)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(root, dir, ".gitkeep"), nil, 0o600)).To(Succeed())
		}
		page("edited", "next")
		for _, args := range [][]string{
			{"init", "-q"},
			{"add", "."},
			{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "seed"},
		} {
			out, err := exec.Command("git", append([]string{"-C", root}, args...)...).
				CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(out))
		}
		cfg = Config{
			VaultPath: root, VaultName: "v", TasksDir: "T", GoalsDir: "G", TopicsDir: "P",
		}
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir, storageConfig.GoalsDir, storageConfig.TopicsDir = "T", "G", "P"
		store = &hookedStore{PageStorage: storage.NewPageStorage(storageConfig)}
		served = built()
		served.staleBuild = "older"
		// An uncommitted edit, so that every catch-up has a page to read.
		page("edited", "in_progress")
	})

	It("reports done and serves the replacement", func() {
		outcome, err := served.catchUpAndAdopt(ctx, store, built())

		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(adoptDone))
		Expect(served.StaleBuild()).To(BeEmpty())
		Expect(served.tasks).To(HaveLen(1))
		Expect(served.tasks[0].Status).To(Equal("in_progress"))
	})

	It("reports raced and keeps the rows when a write lands during the catch-up", func() {
		replacement := built()
		written := false
		store.hook = func() {
			served.mu.Lock()
			served.generation++
			served.mu.Unlock()
			written = true
		}

		outcome, err := served.catchUpAndAdopt(ctx, store, replacement)

		Expect(err).NotTo(HaveOccurred())
		Expect(written).To(BeTrue())
		Expect(outcome).To(Equal(adoptRaced))
		Expect(served.StaleBuild()).To(Equal("older"))
	})

	It("reports superseded when the rows were already replaced", func() {
		replacement := built()
		served.staleBuild = ""
		generation := served.generation

		outcome, err := served.catchUpAndAdopt(ctx, store, replacement)

		Expect(err).NotTo(HaveOccurred())
		Expect(outcome).To(Equal(adoptSuperseded))
		Expect(served.generation).To(Equal(generation))
	})

	It("ends the rebuild without an error when another full build overtakes it", func() {
		var generation uint64
		store.hook = func() {
			Expect(served.Build(ctx, store)).To(Succeed())
			generation = served.currentGeneration()
		}

		Expect(served.RebuildStale(ctx, store)).To(Succeed())

		Expect(generation).NotTo(BeZero(), "the other build ran during the rebuild")
		Expect(served.StaleBuild()).To(BeEmpty())
		Expect(served.currentGeneration()).To(Equal(generation), "nothing was swapped in")
	})
})
