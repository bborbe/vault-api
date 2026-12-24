// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/bborbe/vault-cli/pkg/domain"
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

// RebuildFresh must tell a published build from an abandoned one. Build returns
// nil for both, so the publish counter is the only signal; these specs pin the
// retry path that the counter drives, which a head-only check cannot cover — a
// write that bumps the generation without moving HEAD leaves head current over a
// stale set.
var _ = Describe("RebuildFresh", func() {
	var (
		ctx       context.Context
		vaultPath string
		tasksDir  string
		store     storage.PageStorage
		index     *vaultapi.Index
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-fresh-test")
		Expect(err).To(BeNil())
		tasksDir = filepath.Join(vaultPath, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())

		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		store = storage.NewPageStorage(storageConfig)
		index = vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, &testMetrics{reads: map[string]int64{}})
	})

	AfterEach(func() {
		Expect(os.RemoveAll(vaultPath)).To(Succeed())
	})

	It("answers from an export-backed build when the tree moves while it reads", func() {
		// git-ai-sync commits every ~40 s; a fresh read that insists on a HEAD that is
		// still current at the end of the build turns that cadence into 503s — measured
		// 2026-12-03, the 17:15Z ownership run failed this way. An export-backed set is
		// consistent for the head it names, so it answers instead of retrying.
		writeFile(tasksDir, "Alpha", taskFrontmatter(
			"status: in_progress",
			"phase: execution",
			"task_identifier: 11111111-1111-1111-1111-111111111111",
		))
		initAndCommit(vaultPath, "seed")
		Expect(vaultapi.ResolveHead(vaultPath)).NotTo(BeEmpty())

		moving := &headMovingStorage{PageStorage: store, vaultPath: vaultPath, newHead: "bbbbbbbb"}
		items, _, _, err := index.RebuildFreshQuery(ctx, moving, vaultapi.TaskFilter{})
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
		Expect(items[0].Title).To(Equal("Alpha"))
	})

	It(
		"answers from a live-tree build when the export fails deterministically and the tree moves",
		func() {
			// The 2026-12-11/12 outage: the commit tree carries no page directory, so
			// every build reads the live working tree, and a HEAD move during the read
			// used to abandon it — leaving the index unadvancing and every fresh read
			// at 503 index_not_fresh.
			Expect(os.WriteFile(filepath.Join(vaultPath, "ticker.txt"), []byte("seed\n"), 0o600)).
				To(Succeed())
			initAndCommit(vaultPath, "seed")
			writeFile(tasksDir, "Alpha", taskFrontmatter(
				"status: in_progress",
				"phase: execution",
				"task_identifier: 11111111-1111-1111-1111-111111111111",
			))

			moving := &commitMarkerEveryReadStorage{PageStorage: store, vaultPath: vaultPath}
			items, _, _, err := index.RebuildFreshQuery(ctx, moving, vaultapi.TaskFilter{})
			Expect(err).NotTo(HaveOccurred())
			Expect(items).To(HaveLen(1))
			Expect(items[0].Title).To(Equal("Alpha"))
			Expect(index.Readiness().ExportError).NotTo(BeEmpty())
		},
	)

	It("does not exhaust its retries when commits land during every attempt", func() {
		// The hard case: commits arrive faster than a rebuild completes, so no attempt
		// can end with a HEAD that is still current. Each attempt still publishes a
		// consistent export, so the read answers from the newest one instead of
		// returning `503 index_not_fresh` — the 2026-12-03 17:15Z failure.
		writeFile(tasksDir, "Alpha", taskFrontmatter(
			"status: in_progress",
			"phase: execution",
			"task_identifier: 11111111-1111-1111-1111-111111111111",
		))
		initAndCommit(vaultPath, "seed")

		committing := &commitEveryReadStorage{PageStorage: store, vaultPath: vaultPath}
		items, _, _, err := index.RebuildFreshQuery(ctx, committing, vaultapi.TaskFilter{})
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
		Expect(items[0].Title).To(Equal("Alpha"))
	})

	It("retries a build abandoned by a concurrent write instead of serving the stale set", func() {
		writeFile(tasksDir, "Alpha", taskFrontmatter(
			"status: in_progress",
			"phase: execution",
			"task_identifier: 11111111-1111-1111-1111-111111111111",
		))
		writeFile(tasksDir, "Bravo", taskFrontmatter(
			"status: in_progress",
			"phase: execution",
			"task_identifier: 22222222-2222-2222-2222-222222222222",
		))
		Expect(index.Build(ctx, store)).To(Succeed())

		// Flip Alpha to completed on disk. HEAD does not move — a plain file write,
		// not a commit — so a concurrent write can only show up as a generation bump.
		writeFile(tasksDir, "Alpha", taskFrontmatter(
			"status: completed",
			"phase: done",
			"task_identifier: 11111111-1111-1111-1111-111111111111",
		))

		// A write lands while the first build reads (UpsertTask bumps the generation
		// without moving HEAD), so that build is abandoned. Without the publish
		// counter, RebuildFresh would see head still current and answer with the
		// stale set (Alpha still in_progress). The retry must publish the tree.
		bumping := &writeDuringBuildStorage{
			PageStorage: store,
			index:       index,
			vaultPath:   vaultPath,
			pagesDir:    "25 Tasks",
		}
		Expect(index.RebuildFresh(ctx, bumping)).To(Succeed())

		items, warnings, _ := index.QueryTasks(context.Background(),
			vaultapi.TaskFilter{Statuses: []string{"in_progress"}},
		)
		Expect(warnings).To(Equal(0))
		Expect(items).To(HaveLen(1))
		Expect(items[0].Title).To(Equal("Bravo"))
	})

	It("returns an error rather than a stale set when no build can publish", func() {
		writeFile(tasksDir, "Alpha", taskFrontmatter(
			"status: in_progress",
			"phase: execution",
			"task_identifier: 11111111-1111-1111-1111-111111111111",
		))
		// Bravo is the page the stub upserts to bump the generation; it must exist.
		writeFile(tasksDir, "Bravo", taskFrontmatter(
			"status: in_progress",
			"phase: execution",
			"task_identifier: 22222222-2222-2222-2222-222222222222",
		))
		Expect(index.Build(ctx, store)).To(Succeed())

		// Every read bumps the generation, so every build is abandoned and no publish
		// ever lands. RebuildFresh must fail, never answer with the stale set — the
		// caller keeps its last good reading on this error.
		always := &writeDuringBuildStorage{
			PageStorage: store,
			index:       index,
			vaultPath:   vaultPath,
			pagesDir:    "25 Tasks",
			always:      true,
		}
		Expect(index.RebuildFresh(ctx, always)).NotTo(Succeed())
	})

	It("stops retrying when the context is cancelled mid-rebuild", func() {
		writeFile(tasksDir, "Alpha", taskFrontmatter(
			"status: in_progress",
			"phase: execution",
			"task_identifier: 11111111-1111-1111-1111-111111111111",
		))
		writeFile(tasksDir, "Bravo", taskFrontmatter(
			"status: in_progress",
			"phase: execution",
			"task_identifier: 22222222-2222-2222-2222-222222222222",
		))
		Expect(index.Build(ctx, store)).To(Succeed())

		// The storage bumps the generation (so the first build is abandoned, not
		// published) and cancels the context on its first read. The retry loop must
		// then stop on the cancellation rather than exhausting all attempts — the
		// error must name the cancellation, not the retry-exhaustion message.
		cancelCtx, cancel := context.WithCancel(ctx)
		cancelling := &cancelDuringBuildStorage{
			PageStorage: store,
			index:       index,
			vaultPath:   vaultPath,
			pagesDir:    "25 Tasks",
			cancel:      cancel,
		}
		err := index.RebuildFresh(cancelCtx, cancelling)
		Expect(err).NotTo(BeNil())
		Expect(err.Error()).To(ContainSubstring("context canceled"))
	})

	It("does not let a racing build publish between the rebuild and the query", func() {
		writeFile(tasksDir, "Alpha", taskFrontmatter(
			"status: in_progress",
			"phase: execution",
			"task_identifier: 11111111-1111-1111-1111-111111111111",
		))
		writeFile(tasksDir, "Bravo", taskFrontmatter(
			"status: in_progress",
			"phase: execution",
			"task_identifier: 22222222-2222-2222-2222-222222222222",
		))
		Expect(index.Build(ctx, store)).To(Succeed())

		// A build that read the tree before Alpha's flip: it will publish Alpha as
		// in_progress under a current HEAD, which is the divergent-but-current set.
		staleAlpha, err := store.ReadPage(ctx, vaultPath, "25 Tasks", "Alpha")
		Expect(err).To(BeNil())

		// Flip Alpha to completed on disk while that build is held mid-read.
		writeFile(tasksDir, "Alpha", taskFrontmatter(
			"status: completed",
			"phase: done",
			"task_identifier: 11111111-1111-1111-1111-111111111111",
		))

		blocker := &blockingStorage{
			PageStorage: store,
			entered:     make(chan struct{}),
			release:     make(chan struct{}),
			stale:       map[string]*domain.Page{"Alpha": staleAlpha},
		}
		buildDone := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(buildDone)
			Expect(index.Build(ctx, blocker)).To(Succeed())
		}()
		<-blocker.entered

		// The fresh query must wait for the build lock, so it cannot be answered while
		// the racing build still holds it. Without that lock it would read the tree,
		// publish, and then have the racing build publish its stale set over the top.
		type result struct {
			items []vaultapi.TaskItem
		}
		fresh := make(chan result, 1)
		go func() {
			defer GinkgoRecover()
			items, _, _, err := index.RebuildFreshQuery(
				ctx,
				store,
				vaultapi.TaskFilter{Statuses: []string{"in_progress"}},
			)
			Expect(err).To(BeNil())
			fresh <- result{items: items}
		}()
		Consistently(fresh, 200*time.Millisecond).ShouldNot(Receive())

		// Release the racing build: it publishes its stale set, then the fresh query
		// runs and answers from the tree it read under the same lock.
		close(blocker.release)
		<-buildDone
		var got result
		Eventually(fresh, 5*time.Second).Should(Receive(&got))

		// Only Bravo is in_progress on disk; Alpha was flipped to completed.
		titles := make([]string, 0, len(got.items))
		for _, item := range got.items {
			titles = append(titles, item.Title)
		}
		Expect(titles).To(ConsistOf("Bravo"))
	})
})

// blockingStorage holds a build mid-read so a test can drive another caller
// against the same index. It serves a stale copy of the named page, so a build
// that was released after a file changed publishes the set it read earlier — the
// divergent-but-head-current set a racing build can swap in.
type blockingStorage struct {
	storage.PageStorage
	entered chan struct{}
	release chan struct{}
	stale   map[string]*domain.Page
	once    sync.Once
}

func (s *blockingStorage) ReadPage(
	ctx context.Context,
	vaultPath string,
	pagesDir string,
	name string,
) (*domain.Page, error) {
	page, ok := s.stale[name]
	if !ok {
		return s.PageStorage.ReadPage(ctx, vaultPath, pagesDir, name)
	}
	s.once.Do(func() {
		close(s.entered)
		<-s.release
	})
	return page, nil
}

// writeDuringBuildStorage simulates a write landing while the index reads the
// tree: on a page read it upserts a DIFFERENT page, which bumps the index
// generation without moving HEAD. Build then abandons. With always=true it bumps
// on every read, so no build can ever publish.
type writeDuringBuildStorage struct {
	storage.PageStorage
	index     *vaultapi.Index
	vaultPath string
	pagesDir  string
	always    bool
	once      sync.Once
}

func (s *writeDuringBuildStorage) ReadPage(
	ctx context.Context,
	vaultPath string,
	pagesDir string,
	name string,
) (*domain.Page, error) {
	bump := func() {
		// Read a page that is not the one under test and upsert it: this bumps the
		// generation exactly as a concurrent create does, without changing what the
		// build is reading.
		if page, err := s.PageStorage.ReadPage(ctx, s.vaultPath, s.pagesDir, "Bravo"); err == nil {
			s.index.UpsertTask(ctx, page)
		}
	}
	// Task pages are parsed by a bounded worker pool, so ReadPage runs on several
	// goroutines at once: the first-read-only bump needs sync.Once to stay a
	// single bump under concurrency.
	if s.always {
		bump()
	} else {
		s.once.Do(bump)
	}
	return s.PageStorage.ReadPage(ctx, vaultPath, pagesDir, name)
}

// cancelDuringBuildStorage simulates a cancellation landing while the index reads
// the tree: on its first read it upserts a DIFFERENT page (bumping the generation
// so the in-flight build is abandoned rather than published) and then cancels the
// context. The retry loop must stop on that cancellation, not exhaust its attempts.
type cancelDuringBuildStorage struct {
	storage.PageStorage
	index     *vaultapi.Index
	vaultPath string
	pagesDir  string
	cancel    context.CancelFunc
	once      sync.Once
}

func (s *cancelDuringBuildStorage) ReadPage(
	ctx context.Context,
	vaultPath string,
	pagesDir string,
	name string,
) (*domain.Page, error) {
	s.once.Do(func() {
		if page, err := s.PageStorage.ReadPage(ctx, s.vaultPath, s.pagesDir, "Bravo"); err == nil {
			s.index.UpsertTask(ctx, page)
		}
		s.cancel()
	})
	return s.PageStorage.ReadPage(ctx, vaultPath, pagesDir, name)
}

// commitEveryReadStorage makes a real commit on every page read, so a rebuild can
// never finish against a HEAD that is still current — the shape of git-ai-sync
// committing faster than a build completes.
type commitEveryReadStorage struct {
	storage.PageStorage
	vaultPath string
	mu        sync.Mutex
	n         int
}

func (s *commitEveryReadStorage) ReadPage(
	ctx context.Context,
	vaultPath string,
	pagesDir string,
	name string,
) (*domain.Page, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	marker := filepath.Join(s.vaultPath, "commit-marker.txt")
	Expect(os.WriteFile(marker, []byte(fmt.Sprintf("%d", s.n)), 0o600)).To(Succeed())
	for _, args := range [][]string{
		{"add", "-A"},
		{"commit", "-q", "-m", fmt.Sprintf("churn %d", s.n)},
	} {
		cmd := exec.Command("git", append([]string{"-C", s.vaultPath}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))
	}
	return s.PageStorage.ReadPage(ctx, vaultPath, pagesDir, name)
}

// commitMarkerEveryReadStorage moves HEAD on every page read by committing only
// commit-marker.txt, so the commit tree keeps carrying no page directory — the
// shape of the deterministic export failure while git-ai-sync commits.
type commitMarkerEveryReadStorage struct {
	storage.PageStorage
	vaultPath string
	mu        sync.Mutex
	n         int
}

func (s *commitMarkerEveryReadStorage) ReadPage(
	ctx context.Context,
	vaultPath string,
	pagesDir string,
	name string,
) (*domain.Page, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	marker := filepath.Join(s.vaultPath, "commit-marker.txt")
	Expect(os.WriteFile(marker, []byte(fmt.Sprintf("%d", s.n)), 0o600)).To(Succeed())
	for _, args := range [][]string{
		{"add", "commit-marker.txt"},
		{"commit", "-q", "-m", fmt.Sprintf("churn %d", s.n), "--", "commit-marker.txt"},
	} {
		cmd := exec.Command("git", append([]string{"-C", s.vaultPath}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))
	}
	return s.PageStorage.ReadPage(ctx, vaultPath, pagesDir, name)
}
