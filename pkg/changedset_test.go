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
	"sort"
	"strings"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/domain"
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// These specs live in the internal package because ChangedSet's result type is
// unexported; they run under the external suite's RunSpecs.

// flakyStore fails the first `fails` reads of one page, so a refresh leaves it
// pending without needing an unparseable file on disk.
type flakyStore struct {
	storage.PageStorage
	failName  string
	fails     int
	attempted int
}

func (s *flakyStore) ReadPage(
	ctx context.Context,
	vaultPath string,
	dir string,
	name string,
) (*domain.Page, error) {
	if name == s.failName && s.attempted < s.fails {
		s.attempted++
		return nil, stderrors.New("transient read failure")
	}
	return s.PageStorage.ReadPage(ctx, vaultPath, dir, name)
}

var _ = Describe("ChangedSet", func() {
	var (
		ctx       context.Context
		vaultPath string
	)

	git := func(args ...string) string {
		base := make([]string, 0, 4+len(args))
		base = append(base, "--git-dir", filepath.Join(vaultPath, ".git"), "--work-tree", vaultPath)
		cmd := exec.Command("git", append(base, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid",
		)
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))
		return strings.TrimSpace(string(out))
	}

	write := func(relPath string, content string) {
		full := filepath.Join(vaultPath, filepath.FromSlash(relPath))
		Expect(os.MkdirAll(filepath.Dir(full), 0o755)).To(Succeed())
		Expect(os.WriteFile(full, []byte(content), 0o644)).To(Succeed())
	}

	commit := func(message string) string {
		git("add", "-A")
		git("commit", "-q", "-m", message)
		return git("rev-parse", "HEAD")
	}

	names := func(pages []changedPage) []string {
		out := make([]string, 0, len(pages))
		for _, page := range pages {
			out = append(out, page.dir+"/"+page.name)
		}
		sort.Strings(out)
		return out
	}

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-changedset")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(vaultPath) })
		Expect(os.MkdirAll(filepath.Join(vaultPath, "25 Tasks"), 0o755)).To(Succeed())
		git("init", "-q")
		write("25 Tasks/Alpha.md", "---\ntitle: Alpha\n---\n")
	})

	It("reports committed, working-tree and untracked pages since the base", func() {
		base := commit("base")
		write("25 Tasks/Beta.md", "---\ntitle: Beta\n---\n")
		commit("add beta")
		write("25 Tasks/Gamma.md", "---\ntitle: Gamma\n---\n") // untracked
		write("25 Tasks/Alpha.md", "---\ntitle: Alpha\nstatus: next\n---\n")

		pages, err := ChangedSet(ctx, vaultPath, base, "25 Tasks", []string{"25 Tasks"})
		Expect(err).NotTo(HaveOccurred())
		Expect(names(pages)).To(ConsistOf(
			"25 Tasks/Alpha",
			"25 Tasks/Beta",
			"25 Tasks/Gamma",
		))
	})

	It("reports a rename as the old path and the new path", func() {
		base := commit("base")
		git("mv", "25 Tasks/Alpha.md", "25 Tasks/AlphaRenamed.md")

		pages, err := ChangedSet(ctx, vaultPath, base, "25 Tasks", []string{"25 Tasks"})
		Expect(err).NotTo(HaveOccurred())
		Expect(names(pages)).To(ConsistOf(
			"25 Tasks/Alpha",
			"25 Tasks/AlphaRenamed",
		))
	})

	It("reports nothing when the tree has not moved since the base", func() {
		base := commit("base")

		pages, err := ChangedSet(ctx, vaultPath, base, "25 Tasks", []string{"25 Tasks"})
		Expect(err).NotTo(HaveOccurred())
		Expect(pages).To(BeEmpty())
	})

	It("ignores pages outside the configured directories and non-markdown files", func() {
		base := commit("base")
		write("25 Tasks/Notes.txt", "not a page")
		write("50 Knowledge Base/Other.md", "---\ntitle: Other\n---\n")

		pages, err := ChangedSet(ctx, vaultPath, base, "25 Tasks", []string{"25 Tasks"})
		Expect(err).NotTo(HaveOccurred())
		Expect(pages).To(BeEmpty())
	})

	It("refuses an empty base with ErrNoIndexedHead", func() {
		_, err := ChangedSet(ctx, vaultPath, "", "25 Tasks", []string{"25 Tasks"})
		Expect(stderrors.Is(err, ErrNoIndexedHead)).To(BeTrue())
	})
})

var _ = Describe("ChangedSetBetween", func() {
	var (
		ctx       context.Context
		vaultPath string
	)

	git := func(args ...string) string {
		base := make([]string, 0, 4+len(args))
		base = append(base, "--git-dir", filepath.Join(vaultPath, ".git"), "--work-tree", vaultPath)
		cmd := exec.Command("git", append(base, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid",
		)
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))
		return strings.TrimSpace(string(out))
	}

	write := func(relPath string, content string) {
		full := filepath.Join(vaultPath, filepath.FromSlash(relPath))
		Expect(os.MkdirAll(filepath.Dir(full), 0o755)).To(Succeed())
		Expect(os.WriteFile(full, []byte(content), 0o644)).To(Succeed())
	}

	commit := func(message string) string {
		git("add", "-A")
		git("commit", "-q", "-m", message)
		return git("rev-parse", "HEAD")
	}

	names := func(pages []changedPage) []string {
		out := make([]string, 0, len(pages))
		for _, page := range pages {
			out = append(out, page.dir+"/"+page.name)
		}
		sort.Strings(out)
		return out
	}

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-changedset-between")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(vaultPath) })
		Expect(os.MkdirAll(filepath.Join(vaultPath, "25 Tasks"), 0o755)).To(Succeed())
		git("init", "-q")
		write("25 Tasks/Alpha.md", "---\ntitle: Alpha\n---\n")
	})

	It("reports only committed changes between the two heads", func() {
		base := commit("base")
		write("25 Tasks/Beta.md", "---\ntitle: Beta\n---\n")
		head := commit("add beta")
		// Working-tree edits and untracked pages are not in either tree.
		write("25 Tasks/Alpha.md", "---\ntitle: Alpha\nstatus: next\n---\n")
		write("25 Tasks/Gamma.md", "---\ntitle: Gamma\n---\n")

		pages, err := ChangedSetBetween(
			ctx,
			vaultPath,
			base,
			head,
			"25 Tasks",
			[]string{"25 Tasks"},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(names(pages)).To(ConsistOf("25 Tasks/Beta"))
	})

	It("reports a committed rename as the old path and the new path", func() {
		base := commit("base")
		git("mv", "25 Tasks/Alpha.md", "25 Tasks/AlphaRenamed.md")
		head := commit("rename")

		pages, err := ChangedSetBetween(
			ctx,
			vaultPath,
			base,
			head,
			"25 Tasks",
			[]string{"25 Tasks"},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(names(pages)).To(ConsistOf(
			"25 Tasks/Alpha",
			"25 Tasks/AlphaRenamed",
		))
	})

	It("reports a committed delete", func() {
		base := commit("base")
		Expect(os.Remove(filepath.Join(vaultPath, "25 Tasks", "Alpha.md"))).To(Succeed())
		head := commit("delete")

		pages, err := ChangedSetBetween(
			ctx,
			vaultPath,
			base,
			head,
			"25 Tasks",
			[]string{"25 Tasks"},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(names(pages)).To(ConsistOf("25 Tasks/Alpha"))
	})

	It("reports nothing when both heads are the same", func() {
		base := commit("base")
		write("25 Tasks/Beta.md", "---\ntitle: Beta\n---\n")

		pages, err := ChangedSetBetween(
			ctx,
			vaultPath,
			base,
			base,
			"25 Tasks",
			[]string{"25 Tasks"},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(pages).To(BeEmpty())
	})

	It("ignores pages outside the configured directories and non-markdown files", func() {
		base := commit("base")
		write("25 Tasks/Notes.txt", "not a page")
		write("50 Knowledge Base/Other.md", "---\ntitle: Other\n---\n")
		head := commit("outside")

		pages, err := ChangedSetBetween(
			ctx,
			vaultPath,
			base,
			head,
			"25 Tasks",
			[]string{"25 Tasks"},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(pages).To(BeEmpty())
	})

	It("refuses empty or invalid heads with ErrNoIndexedHead", func() {
		base := commit("base")

		_, err := ChangedSetBetween(ctx, vaultPath, "", base, "25 Tasks", []string{"25 Tasks"})
		Expect(stderrors.Is(err, ErrNoIndexedHead)).To(BeTrue())
		_, err = ChangedSetBetween(ctx, vaultPath, base, "", "25 Tasks", []string{"25 Tasks"})
		Expect(stderrors.Is(err, ErrNoIndexedHead)).To(BeTrue())
		_, err = ChangedSetBetween(
			ctx,
			vaultPath,
			"not-a-sha",
			base,
			"25 Tasks",
			[]string{"25 Tasks"},
		)
		Expect(stderrors.Is(err, ErrNoIndexedHead)).To(BeTrue())
	})
})

var _ = Describe("RefreshChanged", func() {
	var (
		ctx       context.Context
		vaultPath string
		store     storage.PageStorage
		index     *Index
	)

	git := func(args ...string) string {
		base := make([]string, 0, 4+len(args))
		base = append(base, "--git-dir", filepath.Join(vaultPath, ".git"), "--work-tree", vaultPath)
		cmd := exec.Command("git", append(base, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid",
		)
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))
		return strings.TrimSpace(string(out))
	}

	writePage := func(name, id, status string) {
		full := filepath.Join(vaultPath, "25 Tasks", name+".md")
		Expect(os.MkdirAll(filepath.Dir(full), 0o755)).To(Succeed())
		content := "---\ntitle: " + name + "\nstatus: " + status + "\nphase: execution\n" +
			"task_identifier: " + id + "\n---\n"
		Expect(os.WriteFile(full, []byte(content), 0o644)).To(Succeed())
	}
	writeTask := func(status string) {
		writePage("Alpha", "11111111-1111-1111-1111-111111111111", status)
	}

	commit := func(message string) {
		git("add", "-A")
		git("commit", "-q", "-m", message)
	}

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-refresh")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(vaultPath) })
		for _, dir := range []string{"25 Tasks", "24 Goals", "23 Topics"} {
			Expect(os.MkdirAll(filepath.Join(vaultPath, dir), 0o755)).To(Succeed())
		}
		git("init", "-q")
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		storageConfig.TopicsDir = "23 Topics"
		store = storage.NewPageStorage(storageConfig)
		index = NewIndex(Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
			TopicsDir: "23 Topics",
		}, NewNoopMetrics())
	})

	// The defect this pins: a refresh gated on "head == base" reports an empty set
	// for the exact change the watcher just announced, because a writer edits the
	// working tree long before anything commits it.
	It("applies an uncommitted working-tree change although HEAD has not moved", func() {
		writeTask("next")
		commit("base")
		Expect(index.Build(ctx, store)).To(Succeed())
		Expect(index.IndexedHead()).To(Equal(ResolveHead(vaultPath)))

		writeTask("completed")

		changed, parsed, err := index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		Expect(changed).To(Equal(1))
		Expect(parsed).To(Equal(1))

		item, ok, invalid := index.GetTask("11111111-1111-1111-1111-111111111111")
		Expect(invalid).To(BeEmpty())
		Expect(ok).To(BeTrue())
		Expect(item.Status).To(Equal("completed"))

		// The readiness contract: a refresh that caught up must also advance the head
		// Readiness reports, or /readiness claims index_lagging forever after the
		// first refresh even though the index is current.
		Expect(index.Head()).To(Equal(ResolveHead(vaultPath)))
		Expect(index.Readiness().IndexLagging).To(BeFalse())
	})

	// The readiness contract on the path that actually moves HEAD: a commit lands,
	// the refresh catches up, and /readiness must stop reporting index_lagging.
	It("advances the head Readiness reports when a commit lands", func() {
		writeTask("next")
		commit("base")
		Expect(index.Build(ctx, store)).To(Succeed())
		base := ResolveHead(vaultPath)

		writeTask("completed")
		commit("completed")
		Expect(ResolveHead(vaultPath)).NotTo(Equal(base))

		changed, parsed, err := index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		Expect(changed).To(Equal(1))
		Expect(parsed).To(Equal(1))

		readiness := index.Readiness()
		Expect(readiness.Head).To(Equal(ResolveHead(vaultPath)))
		Expect(readiness.IndexLagging).To(BeFalse())
	})

	// The removers key on the vault-relative path a row carries, so a delete built
	// from the absolute path matched nothing and left the row behind while the base
	// advanced past it.
	It("removes a deleted page from the index", func() {
		writeTask("next")
		commit("base")
		Expect(index.Build(ctx, store)).To(Succeed())
		_, ok, _ := index.GetTask("11111111-1111-1111-1111-111111111111")
		Expect(ok).To(BeTrue())

		Expect(os.Remove(filepath.Join(vaultPath, "25 Tasks", "Alpha.md"))).To(Succeed())

		changed, parsed, err := index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		Expect(changed).To(Equal(1))
		Expect(parsed).To(Equal(1))

		_, ok, _ = index.GetTask("11111111-1111-1111-1111-111111111111")
		Expect(ok).To(BeFalse())
	})

	// Ghost rows: a page indexed from the working tree that the diff and the
	// untracked list both stop naming. Nothing else would ever re-list it, so the
	// refresh has to carry it across ticks and reconcile it once.
	It("removes the row of an untracked page deleted before it was ever committed", func() {
		writeTask("next")
		commit("base")
		Expect(index.Build(ctx, store)).To(Succeed())

		writePage("Beta", "22222222-2222-2222-2222-222222222222", "next") // untracked
		changed, parsed, err := index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		Expect(changed).To(Equal(1))
		Expect(parsed).To(Equal(1))
		_, ok, _ := index.GetTask("22222222-2222-2222-2222-222222222222")
		Expect(ok).To(BeTrue())

		// Deleted before any commit: not in the base, so `git diff` skips it; gone, so
		// `ls-files --others` skips it too.
		Expect(os.Remove(filepath.Join(vaultPath, "25 Tasks", "Beta.md"))).To(Succeed())
		_, _, err = index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())

		_, ok, _ = index.GetTask("22222222-2222-2222-2222-222222222222")
		Expect(ok).To(BeFalse())
	})

	It("restores the committed content when a dirty edit is reverted", func() {
		writeTask("next")
		commit("base")
		Expect(index.Build(ctx, store)).To(Succeed())

		writeTask("completed") // dirty, uncommitted
		_, _, err := index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		item, ok, _ := index.GetTask("11111111-1111-1111-1111-111111111111")
		Expect(ok).To(BeTrue())
		Expect(item.Status).To(Equal("completed"))

		// Reverted to the committed content: the working tree now equals the base, so
		// the next diff is empty and would leave the dirty row behind for good.
		writeTask("next")
		_, _, err = index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())

		item, ok, _ = index.GetTask("11111111-1111-1111-1111-111111111111")
		Expect(ok).To(BeTrue())
		Expect(item.Status).To(Equal("next"))
	})

	// The diff names every dirty page on every tick until something commits it, so
	// the same pages are re-listed over and over. Re-reading one whose size and
	// mtime have not moved would parse identical bytes — the whole cost of a tick
	// on a vault carrying a hundred uncommitted pages.
	It("skips a page whose size and mtime have not moved since it was applied", func() {
		writeTask("next")
		commit("base")
		Expect(index.Build(ctx, store)).To(Succeed())

		writeTask("hold")
		_, _, err := index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		item, ok, _ := index.GetTask("11111111-1111-1111-1111-111111111111")
		Expect(ok).To(BeTrue())
		Expect(item.Status).To(Equal("hold"))

		// Same byte length, same mtime: only the content differs, so the refresh
		// must trust the stat it cached and leave the row alone.
		full := filepath.Join(vaultPath, "25 Tasks", "Alpha.md")
		info, statErr := os.Stat(full)
		Expect(statErr).NotTo(HaveOccurred())
		raw, readErr := os.ReadFile(full)
		Expect(readErr).NotTo(HaveOccurred())
		Expect(
			os.WriteFile(
				full,
				[]byte(strings.ReplaceAll(string(raw), "status: hold", "status: next")),
				0o644,
			),
		).
			To(Succeed())
		Expect(os.Chtimes(full, info.ModTime(), info.ModTime())).To(Succeed())

		_, _, err = index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		item, ok, _ = index.GetTask("11111111-1111-1111-1111-111111111111")
		Expect(ok).To(BeTrue())
		Expect(item.Status).To(Equal("hold"))
	})

	// The retry set must drain even when the diff is empty. A refresh advances the
	// head even on a partial set, so the periodic loop's HEAD comparison would
	// otherwise return forever and the failed page would never be re-read.
	It("drains the retry set when the diff is empty", func() {
		writeTask("next")
		commit("base")
		Expect(index.Build(ctx, store)).To(Succeed())

		writeTask("completed")
		commit("completed") // committed, so the next diff names nothing

		flaky := &flakyStore{PageStorage: store, failName: "Alpha", fails: 1}
		_, _, err := index.RefreshChanged(ctx, flaky)
		Expect(stderrors.Is(err, ErrPartialRefresh)).To(BeTrue())
		Expect(index.PendingRefresh()).To(BeTrue())

		_, _, err = index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		Expect(index.PendingRefresh()).To(BeFalse())

		item, ok, _ := index.GetTask("11111111-1111-1111-1111-111111111111")
		Expect(ok).To(BeTrue())
		Expect(item.Status).To(Equal("completed"))
	})

	// A page that fails twice must stay pending. The diff names it once and never
	// again, so only the carried set can re-read it on the third tick.
	It("keeps a page pending across consecutive failures", func() {
		writeTask("next")
		commit("base")
		Expect(index.Build(ctx, store)).To(Succeed())

		writeTask("completed")
		commit("completed")

		flaky := &flakyStore{PageStorage: store, failName: "Alpha", fails: 2}
		_, _, err := index.RefreshChanged(ctx, flaky)
		Expect(stderrors.Is(err, ErrPartialRefresh)).To(BeTrue())
		_, _, err = index.RefreshChanged(ctx, flaky)
		Expect(stderrors.Is(err, ErrPartialRefresh)).To(BeTrue())
		Expect(index.PendingRefresh()).To(BeTrue())

		_, _, err = index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		Expect(index.PendingRefresh()).To(BeFalse())

		item, ok, _ := index.GetTask("11111111-1111-1111-1111-111111111111")
		Expect(ok).To(BeTrue())
		Expect(item.Status).To(Equal("completed"))
	})

	It("reports an empty set when neither the tree nor HEAD moved", func() {
		writeTask("next")
		commit("base")
		Expect(index.Build(ctx, store)).To(Succeed())

		changed, parsed, err := index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		Expect(changed).To(BeZero())
		Expect(parsed).To(BeZero())
	})

	It("clears an unbuilt mark once the changed set is applied", func() {
		writeTask("next")
		commit("base")
		Expect(index.Build(ctx, store)).To(Succeed())

		// An earlier build failed; the diff then keeps the index current, so the
		// pod must stop reporting itself unready.
		index.mu.Lock()
		index.built = false
		index.mu.Unlock()
		Expect(index.Built()).To(BeFalse())

		writeTask("in_progress")
		_, _, err := index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		Expect(index.Built()).To(BeTrue())
	})

	It("refuses an index that has never published", func() {
		writeTask("next")
		commit("base")

		_, _, err := index.RefreshChanged(ctx, store)
		Expect(stderrors.Is(err, ErrNoIndexedHead)).To(BeTrue())
	})

	// The refresh tick runs under a deadline: a tick that hits it returns the
	// context error without applying the changed set, so the next tick retries.
	It("returns the context error when the deadline has passed", func() {
		writeTask("next")
		commit("base")
		Expect(index.Build(ctx, store)).To(Succeed())
		writeTask("completed")

		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		_, _, err := index.RefreshChanged(cancelled, store)
		Expect(err).To(HaveOccurred())
		Expect(stderrors.Is(err, context.Canceled)).To(BeTrue())

		items, _, _ := index.QueryTasks(context.Background(), TaskFilter{})
		Expect(items).To(HaveLen(1))
		Expect(items[0].Status).To(Equal("next"))
	})

	// A tick cancelled at its deadline must not drop an unreached ghost page from
	// refreshSeen: the next tick's diff will not name it, so dropping it would
	// leave the stale row served forever.
	It("keeps an unreached ghost in refreshSeen when the apply is interrupted", func() {
		writeTask("next")
		commit("base")
		Expect(index.Build(ctx, store)).To(Succeed())

		// Alpha is a ghost: applied from the working tree by an earlier refresh and
		// no longer named by the diff after the edit was reverted.
		writeTask("completed")
		_, _, err := index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		writeTask("next")

		work := index.refreshWork(nil, map[changedPage]struct{}{})
		Expect(work).To(HaveLen(1))

		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		parsed, unapplied, err := index.applyChangedWork(cancelled, store, work)
		Expect(err).To(HaveOccurred())
		Expect(stderrors.Is(err, context.Canceled)).To(BeTrue())
		Expect(parsed).To(BeZero())
		Expect(unapplied).To(HaveLen(1))
		index.rememberRefreshSeen(map[changedPage]struct{}{}, unapplied)
		Expect(index.PendingRefresh()).To(BeTrue())

		// The next tick re-reads the ghost and the row is current again.
		_, _, err = index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		Expect(index.PendingRefresh()).To(BeFalse())
		items, _, _ := index.QueryTasks(context.Background(), TaskFilter{})
		Expect(items).To(HaveLen(1))
		Expect(items[0].Status).To(Equal("next"))
	})
})

// Idle is the fingerprint-keyed skip: it asks whether the working tree's page
// directories changed since the last refresh applied them, so a HEAD move that
// only commits pages the index already holds cannot force another diff.
var _ = Describe("Idle", func() {
	var (
		ctx       context.Context
		vaultPath string
		store     storage.PageStorage
		index     *Index
	)

	git := func(args ...string) string {
		base := make([]string, 0, 4+len(args))
		base = append(base, "--git-dir", filepath.Join(vaultPath, ".git"), "--work-tree", vaultPath)
		cmd := exec.Command("git", append(base, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid",
		)
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))
		return strings.TrimSpace(string(out))
	}

	writeTask := func(status string) {
		full := filepath.Join(vaultPath, "25 Tasks", "Alpha.md")
		content := "---\ntitle: Alpha\nstatus: " + status + "\nphase: execution\n" +
			"task_identifier: 11111111-1111-1111-1111-111111111111\n---\n"
		Expect(os.WriteFile(full, []byte(content), 0o644)).To(Succeed())
	}

	commit := func(message string) {
		git("add", "-A")
		git("commit", "-q", "-m", message)
	}

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-idle")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(vaultPath) })
		for _, dir := range []string{"25 Tasks", "24 Goals", "23 Topics"} {
			Expect(os.MkdirAll(filepath.Join(vaultPath, dir), 0o755)).To(Succeed())
		}
		git("init", "-q")
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		storageConfig.TopicsDir = "23 Topics"
		store = storage.NewPageStorage(storageConfig)
		index = NewIndex(Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
			TopicsDir: "23 Topics",
		}, NewNoopMetrics())
	})

	It("is false before the first refresh has recorded a fingerprint", func() {
		writeTask("next")
		commit("base")
		Expect(index.Build(ctx, store)).To(Succeed())

		Expect(index.Idle(ctx)).To(BeFalse())
	})

	It("is true after a refresh applies the current tree", func() {
		writeTask("next")
		commit("base")
		Expect(index.Build(ctx, store)).To(Succeed())

		_, _, err := index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())

		Expect(index.Idle(ctx)).To(BeTrue())
	})

	// The defect this pins: a HEAD gate (`IndexedHead() == HEAD`) is false on
	// most ticks of a git-ai-sync vault, because a commit moves HEAD every few
	// seconds while the tree it committed is already indexed. The fingerprint is
	// unchanged by a commit, so the skip still fires while HEAD has moved.
	It("stays true when a commit moves HEAD with the working tree unchanged", func() {
		writeTask("next")
		commit("base")
		Expect(index.Build(ctx, store)).To(Succeed())
		_, _, err := index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())

		git("commit", "-q", "--allow-empty", "-m", "head move")
		Expect(ResolveHead(vaultPath)).NotTo(Equal(index.IndexedHead()))

		Expect(index.Idle(ctx)).To(BeTrue())
	})

	It("is false again when a page is written after the refresh", func() {
		writeTask("next")
		commit("base")
		Expect(index.Build(ctx, store)).To(Succeed())
		_, _, err := index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		Expect(index.Idle(ctx)).To(BeTrue())

		writeTask("completed")

		Expect(index.Idle(ctx)).To(BeFalse())
	})

	// A rename keeps the page count and (on a same-directory mv) the mtime, so
	// the fingerprint must include the names or the skip would hide the rename.
	It("is false again when a page is renamed in place", func() {
		writeTask("next")
		commit("base")
		Expect(index.Build(ctx, store)).To(Succeed())
		_, _, err := index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		Expect(index.Idle(ctx)).To(BeTrue())

		Expect(os.Rename(
			filepath.Join(vaultPath, "25 Tasks", "Alpha.md"),
			filepath.Join(vaultPath, "25 Tasks", "Beta.md"),
		)).To(Succeed())

		Expect(index.Idle(ctx)).To(BeFalse())
	})

	// A page edited in a way that preserves its mtime and size moves no
	// fingerprint field, so the recorded fingerprint must expire: after the
	// backstop Idle() answers false and the loop runs a real diff.
	It("is false again once the recorded fingerprint is older than the backstop", func() {
		writeTask("next")
		commit("base")
		Expect(index.Build(ctx, store)).To(Succeed())
		_, _, err := index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		Expect(index.Idle(ctx)).To(BeTrue())

		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.DateTime(time.Now().Add(idleFingerprintBackstop)))
		index.SetClock(clock)

		Expect(index.Idle(ctx)).To(BeFalse())
	})

	// A full Build may read HEAD's export rather than the working tree, so it
	// invalidates the recorded fingerprint: the next tick must run a real diff
	// instead of letting Idle() skip against a stale value.
	It("is false after a full Build invalidates the recorded fingerprint", func() {
		writeTask("next")
		commit("base")
		Expect(index.Build(ctx, store)).To(Succeed())
		_, _, err := index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		Expect(index.Idle(ctx)).To(BeTrue())

		Expect(index.Build(ctx, store)).To(Succeed())

		Expect(index.Idle(ctx)).To(BeFalse())
	})

	// The tick runs the fingerprint walk under a deadline: IdleContext reports the
	// context error instead of a false idle answer, so the caller can tell a
	// cancelled walk from a changed tree.
	It("IdleContext returns the context error when the deadline has passed", func() {
		writeTask("next")
		commit("base")
		Expect(index.Build(ctx, store)).To(Succeed())
		_, _, err := index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		Expect(index.Idle(ctx)).To(BeTrue())

		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		idle, err := index.IdleContext(cancelled)
		Expect(err).To(HaveOccurred())
		Expect(stderrors.Is(err, context.Canceled)).To(BeTrue())
		Expect(idle).To(BeFalse())
	})

	It("IdleWith compares the caller's fingerprint against the applied one", func() {
		writeTask("next")
		commit("base")
		Expect(index.Build(ctx, store)).To(Succeed())
		_, _, err := index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())

		cfg := Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
			TopicsDir: "23 Topics",
		}
		Expect(index.IdleWith(PageFingerprint(ctx, cfg))).To(BeTrue())

		writeTask("completed")
		Expect(index.IdleWith(PageFingerprint(ctx, cfg))).To(BeFalse())
	})
})
