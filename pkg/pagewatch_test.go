// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/stream"
)

var _ = Describe("Attached page watch", func() {
	var (
		ctx   context.Context
		root  string
		cfg   vaultapi.Config
		index *vaultapi.Index
		store storage.PageStorage
		hub   *stream.Hub
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		root, err = os.MkdirTemp("", "vault-api-pagewatch")
		Expect(err).NotTo(HaveOccurred())
		for _, dir := range []string{"tasks", "goals", "topics"} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o700)).To(Succeed())
		}
		cfg = vaultapi.Config{
			VaultPath: root, VaultName: "attached",
			TasksDir: "tasks", GoalsDir: "goals", TopicsDir: "topics",
		}
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir, storageConfig.GoalsDir, storageConfig.TopicsDir = "tasks", "goals", "topics"
		store = storage.NewPageStorage(storageConfig)
		index = vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(index.Build(ctx, store)).To(Succeed())
		hub = stream.NewHub(16)
		index.SetChangeSink(hub)
	})

	AfterEach(func() { _ = os.RemoveAll(root) })

	// pollOnce diffs the page state and applies every change, the way the
	// attached refresh loop does on one tick. It returns the number applied.
	pollOnce := func(state *vaultapi.PageState) int {
		next, err := vaultapi.ScanPageState(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		changes := vaultapi.DiffPageState(*state, next)
		*state = next
		for _, change := range changes {
			Expect(vaultapi.ApplyPageChange(ctx, index, store, change)).To(BeTrue())
		}
		return len(changes)
	}

	It("applies a new page incrementally and publishes its row within the bound", func() {
		_, ch, cancel, truncated := hub.Subscribe(hub.CurrentSeq())
		defer cancel()
		Expect(truncated).To(BeFalse())

		state, err := vaultapi.ScanPageState(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		writeFile(filepath.Join(root, "tasks"), "New Task", taskFrontmatter(
			"title: New Task",
			"status: in_progress",
			"phase: execution",
		))

		start := time.Now()
		Eventually(func() int { return pollOnce(&state) }, 5*time.Second, 20*time.Millisecond).
			Should(Equal(1))
		Expect(time.Since(start)).To(BeNumerically("<", 5*time.Second))

		items, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(1))
		Expect(items[0].Title).To(Equal("New Task"))

		var ev stream.Event
		Eventually(ch, time.Second).Should(Receive(&ev))
		Expect(ev.Vault).To(Equal("attached"))
		Expect(ev.Kind).To(Equal("task"))
		Expect(ev.Deleted).To(BeFalse())
		Expect(ev.Path).To(Equal(filepath.Join("tasks", "New Task.md")))
	})

	It("re-reads only the edited page and publishes the new value", func() {
		state, err := vaultapi.ScanPageState(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		writeFile(filepath.Join(root, "tasks"), "Edit Me", taskFrontmatter(
			"title: Edit Me",
			"status: next",
			"phase: todo",
		))
		Expect(pollOnce(&state)).To(Equal(1))

		_, ch, cancel, _ := hub.Subscribe(hub.CurrentSeq())
		defer cancel()

		writeFile(filepath.Join(root, "tasks"), "Edit Me", taskFrontmatter(
			"title: Edit Me",
			"status: in_progress",
			"phase: execution",
		))
		Expect(pollOnce(&state)).To(Equal(1))

		items, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(1))
		Expect(items[0].Status).To(Equal("in_progress"))

		var ev stream.Event
		Eventually(ch, time.Second).Should(Receive(&ev))
		Expect(ev.Deleted).To(BeFalse())
	})

	It("removes a deleted page and publishes the delete", func() {
		state, err := vaultapi.ScanPageState(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		writeFile(filepath.Join(root, "tasks"), "Delete Me", taskFrontmatter(
			"title: Delete Me",
			"status: next",
			"phase: todo",
		))
		Expect(pollOnce(&state)).To(Equal(1))
		items, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(1))

		_, ch, cancel, _ := hub.Subscribe(hub.CurrentSeq())
		defer cancel()

		Expect(os.Remove(filepath.Join(root, "tasks", "Delete Me.md"))).To(Succeed())
		Expect(pollOnce(&state)).To(Equal(1))

		items, _, _ = index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(items).To(BeEmpty())

		var ev stream.Event
		Eventually(ch, time.Second).Should(Receive(&ev))
		Expect(ev.Deleted).To(BeTrue())
		Expect(ev.Path).To(Equal(filepath.Join("tasks", "Delete Me.md")))
	})

	It("leaves the index untouched when no page moved", func() {
		state, err := vaultapi.ScanPageState(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		writeFile(filepath.Join(root, "tasks"), "Stable", taskFrontmatter(
			"title: Stable",
			"status: next",
			"phase: todo",
		))
		Expect(pollOnce(&state)).To(Equal(1))
		Expect(pollOnce(&state)).To(Equal(0))
		Expect(pollOnce(&state)).To(Equal(0))
	})

	It("refuses a change outside the configured page directories", func() {
		Expect(vaultapi.ApplyPageChange(ctx, index, store, vaultapi.PageChange{
			Name: "elsewhere",
			Path: filepath.Join("notes", "elsewhere.md"),
		})).To(BeFalse())
	})

	It("applies a rename as a delete of the old path before a create of the new", func() {
		state, err := vaultapi.ScanPageState(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		writeFile(filepath.Join(root, "tasks"), "Old Name", taskFrontmatter(
			"title: Old Name",
			"status: next",
			"phase: todo",
			"task_identifier: rename-1",
		))
		Expect(pollOnce(&state)).To(Equal(1))

		_, ch, cancel, _ := hub.Subscribe(hub.CurrentSeq())
		defer cancel()

		// "New Name" sorts before "Old Name", so a path-only sort would apply the
		// create first; the delete must still come first or the board (which keys
		// rows by task identifier) erases the new row when the delete lands.
		Expect(os.Rename(
			filepath.Join(root, "tasks", "Old Name.md"),
			filepath.Join(root, "tasks", "New Name.md"),
		)).To(Succeed())
		Expect(pollOnce(&state)).To(Equal(2))

		var first, second stream.Event
		Eventually(ch, time.Second).Should(Receive(&first))
		Eventually(ch, time.Second).Should(Receive(&second))
		Expect(first.Deleted).To(BeTrue())
		Expect(first.Path).To(Equal(filepath.Join("tasks", "Old Name.md")))
		Expect(second.Deleted).To(BeFalse())
		Expect(second.Path).To(Equal(filepath.Join("tasks", "New Name.md")))
	})

	It("upserts and removes a goal page and a topic page", func() {
		state, err := vaultapi.ScanPageState(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())

		writeFile(
			filepath.Join(root, "goals"),
			"A Goal",
			"---\npage_type: goal\nstatus: in_progress\n---\n\nBody\n",
		)
		writeFile(filepath.Join(root, "topics"), "A Topic", "---\npage_type: topic\n---\n\nBody\n")
		Expect(pollOnce(&state)).To(Equal(2))

		goals, _, _ := index.QueryGoals()
		Expect(goals).To(HaveLen(1))
		Expect(goals[0].Title).To(Equal("A Goal"))
		topics, _, _ := index.QueryTopics()
		Expect(topics).To(HaveLen(1))
		Expect(topics[0].Title).To(Equal("A Topic"))

		Expect(os.Remove(filepath.Join(root, "goals", "A Goal.md"))).To(Succeed())
		Expect(os.Remove(filepath.Join(root, "topics", "A Topic.md"))).To(Succeed())
		Expect(pollOnce(&state)).To(Equal(2))

		goals, _, _ = index.QueryGoals()
		Expect(goals).To(BeEmpty())
		topics, _, _ = index.QueryTopics()
		Expect(topics).To(BeEmpty())
	})

	It("errors on an unreadable vault path but tolerates a missing page directory", func() {
		_, err := vaultapi.ScanPageState(ctx, vaultapi.Config{
			VaultPath: filepath.Join(root, "does-not-exist"),
			TasksDir:  "tasks",
		})
		Expect(err).To(HaveOccurred())

		state, err := vaultapi.ScanPageState(ctx, vaultapi.Config{
			VaultPath: root,
			TasksDir:  "tasks",
			TopicsDir: "no-such-dir",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(state).To(BeEmpty())
	})

	// TreeIdle is what lets the attached refresh skip the per-file walk entirely
	// on a vault that cannot have changed — the largest attached vault is 35k
	// pages, and most vaults are clean most of the time.
	It("reports a vault with no uncommitted page change as idle", func() {
		// No repository at all: the check must fail open (false) so the walk still
		// runs rather than freezing the vault's rows.
		Expect(vaultapi.TreeIdle(context.Background(), cfg)).To(BeFalse())

		gitInit(root)
		Expect(os.WriteFile(
			filepath.Join(root, "tasks", "Alpha.md"),
			[]byte("---\ntitle: Alpha\nstatus: next\n---\n"),
			0o600,
		)).To(Succeed())
		gitCommitAll(root, "base")
		Expect(vaultapi.TreeIdle(context.Background(), cfg)).To(BeTrue())

		Expect(os.WriteFile(
			filepath.Join(root, "tasks", "Beta.md"),
			[]byte("---\ntitle: Beta\nstatus: next\n---\n"),
			0o600,
		)).To(Succeed())
		Expect(vaultapi.TreeIdle(context.Background(), cfg)).To(BeFalse())

		// A change outside the page directories is not this check's business.
		gitCommitAll(root, "beta")
		Expect(vaultapi.TreeIdle(context.Background(), cfg)).To(BeTrue())

		// An ignored page is invisible to `git status` without --ignored, so its
		// edits could never be seen: the check must refuse to call that vault idle.
		Expect(os.WriteFile(
			filepath.Join(root, ".gitignore"),
			[]byte("tasks/ignored-*.md\n"),
			0o600,
		)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(root, "tasks", "ignored-Gamma.md"),
			[]byte("---\ntitle: Gamma\nstatus: next\n---\n"),
			0o600,
		)).To(Succeed())
		Expect(vaultapi.TreeIdle(context.Background(), cfg)).To(BeFalse())
	})
})

// ScanPageStateChanged is the git-diff-driven counterpart of ScanPageState: it
// stats only the pages git reports changed since the indexed head and leaves
// every other entry of the previous state untouched.
var _ = Describe("ScanPageStateChanged", func() {
	var (
		ctx       context.Context
		root      string
		cfg       vaultapi.Config
		prev      vaultapi.PageState
		indexedAt string
	)

	write := func(rel, body string) {
		full := filepath.Join(root, filepath.FromSlash(rel))
		Expect(os.MkdirAll(filepath.Dir(full), 0o700)).To(Succeed())
		Expect(os.WriteFile(full, []byte(body), 0o600)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		root, err = os.MkdirTemp("", "vault-api-pagestate-changed")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(root) })
		for _, dir := range []string{"tasks", "goals", "topics"} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o700)).To(Succeed())
		}
		cfg = vaultapi.Config{
			VaultPath: root, VaultName: "attached",
			TasksDir: "tasks", GoalsDir: "goals", TopicsDir: "topics",
		}
		gitInit(root)
		write("tasks/Keep.md", "---\ntitle: Keep\n---\n")
		write("tasks/Edit.md", "---\ntitle: Edit\n---\n")
		write("tasks/Gone.md", "---\ntitle: Gone\n---\n")
		write("tasks/Old.md", "---\ntitle: Old\n---\n")
		write("goals/Goal.md", "---\npage_type: goal\n---\n")
		gitCommitAll(root, "base")
		indexedAt = gitHead(root)
		prev, err = vaultapi.ScanPageState(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
	})

	It("updates, adds, removes and renames only the pages git reports changed", func() {
		write("tasks/Edit.md", "---\ntitle: Edit\nstatus: completed\n---\n\nLonger body.\n")
		Expect(os.Remove(filepath.Join(root, "tasks", "Gone.md"))).To(Succeed())
		Expect(os.Rename(
			filepath.Join(root, "tasks", "Old.md"),
			filepath.Join(root, "tasks", "New.md"),
		)).To(Succeed())
		write("tasks/Added.md", "---\ntitle: Added\n---\n")
		// Outside the page dirs and non-markdown files are not page state.
		write("notes/Other.md", "---\ntitle: Other\n---\n")
		write("tasks/notes.txt", "not a page")

		next, err := vaultapi.ScanPageStateChanged(ctx, cfg, indexedAt, prev)
		Expect(err).NotTo(HaveOccurred())

		Expect(next).To(HaveKey("tasks/Keep.md"))
		Expect(next["tasks/Keep.md"]).To(Equal(prev["tasks/Keep.md"]))
		Expect(next).To(HaveKey("goals/Goal.md"))
		Expect(next["tasks/Edit.md"]).NotTo(Equal(prev["tasks/Edit.md"]))
		Expect(next).NotTo(HaveKey("tasks/Gone.md"))
		Expect(next).NotTo(HaveKey("tasks/Old.md"))
		Expect(next).To(HaveKey("tasks/New.md"))
		Expect(next).To(HaveKey("tasks/Added.md"))
		Expect(next).NotTo(HaveKey("notes/Other.md"))
		Expect(next).NotTo(HaveKey("tasks/notes.txt"))
		// The caller's previous state is not mutated.
		Expect(prev).To(HaveKey("tasks/Gone.md"))

		changes := vaultapi.DiffPageState(prev, next)
		paths := make([]string, 0, len(changes))
		for _, change := range changes {
			paths = append(paths, change.Path)
		}
		Expect(paths).To(ConsistOf(
			"tasks/Added.md",
			"tasks/Edit.md",
			"tasks/Gone.md",
			"tasks/New.md",
			"tasks/Old.md",
		))
	})

	It("moves a page into and back out of the archive through the changed-state scan", func() {
		write("tasks/Keep.md", "---\ntitle: Keep\nstatus: completed\n---\n\nBody\n")
		Expect(os.MkdirAll(
			filepath.Join(root, "tasks", "archive", "2026", "12", "01"), 0o700,
		)).To(Succeed())
		Expect(os.Rename(
			filepath.Join(root, "tasks", "Keep.md"),
			filepath.Join(root, "tasks", "archive", "2026", "12", "01", "Keep.md"),
		)).To(Succeed())
		gitCommitAll(root, "move into archive")

		next, err := vaultapi.ScanPageStateChanged(ctx, cfg, indexedAt, prev)
		Expect(err).NotTo(HaveOccurred())
		Expect(next).NotTo(HaveKey("tasks/Keep.md"))
		Expect(next).To(HaveKey("tasks/archive/2026/12/01/Keep.md"))

		head := gitHead(root)
		Expect(os.Rename(
			filepath.Join(root, "tasks", "archive", "2026", "12", "01", "Keep.md"),
			filepath.Join(root, "tasks", "Keep.md"),
		)).To(Succeed())
		gitCommitAll(root, "move back")
		back, err := vaultapi.ScanPageStateChangedBetween(ctx, cfg, head, gitHead(root), next)
		Expect(err).NotTo(HaveOccurred())
		Expect(back).To(HaveKey("tasks/Keep.md"))
		Expect(back).NotTo(HaveKey("tasks/archive/2026/12/01/Keep.md"))
	})

	It("reports no change when the tree has not moved since the indexed head", func() {
		next, err := vaultapi.ScanPageStateChanged(ctx, cfg, indexedAt, prev)
		Expect(err).NotTo(HaveOccurred())
		Expect(next).To(Equal(prev))
		Expect(vaultapi.DiffPageState(prev, next)).To(BeEmpty())
	})

	It("returns an error so the caller can fall back when there is no indexed head", func() {
		_, err := vaultapi.ScanPageStateChanged(ctx, cfg, "", prev)
		Expect(err).To(HaveOccurred())
	})

	It("returns an error so the caller can fall back when the vault is not a git repo", func() {
		nonGit := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(nonGit, "tasks"), 0o700)).To(Succeed())
		nonGitCfg := vaultapi.Config{VaultPath: nonGit, TasksDir: "tasks"}
		nonGitPrev, err := vaultapi.ScanPageState(ctx, nonGitCfg)
		Expect(err).NotTo(HaveOccurred())

		_, err = vaultapi.ScanPageStateChanged(ctx, nonGitCfg, "01234567", nonGitPrev)
		Expect(err).To(HaveOccurred())
	})
})

// ScanPageStateChangedBetween is the tree-to-tree counterpart: it stats only
// the pages committed between two heads and leaves working-tree-only edits
// untouched for the slower worktree-diff pass.
var _ = Describe("ScanPageStateChangedBetween", func() {
	var (
		ctx    context.Context
		root   string
		cfg    vaultapi.Config
		prev   vaultapi.PageState
		baseAt string
	)

	write := func(rel, body string) {
		full := filepath.Join(root, filepath.FromSlash(rel))
		Expect(os.MkdirAll(filepath.Dir(full), 0o700)).To(Succeed())
		Expect(os.WriteFile(full, []byte(body), 0o600)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		root, err = os.MkdirTemp("", "vault-api-pagestate-between")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(root) })
		for _, dir := range []string{"tasks", "goals", "topics"} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o700)).To(Succeed())
		}
		cfg = vaultapi.Config{
			VaultPath: root, VaultName: "attached",
			TasksDir: "tasks", GoalsDir: "goals", TopicsDir: "topics",
		}
		gitInit(root)
		write("tasks/Keep.md", "---\ntitle: Keep\n---\n")
		write("tasks/Edit.md", "---\ntitle: Edit\n---\n")
		write("tasks/Gone.md", "---\ntitle: Gone\n---\n")
		write("tasks/Old.md", "---\ntitle: Old\n---\n")
		gitCommitAll(root, "base")
		baseAt = gitHead(root)
		prev, err = vaultapi.ScanPageState(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
	})

	It("updates only pages committed between the two heads", func() {
		write("tasks/Edit.md", "---\ntitle: Edit\nstatus: completed\n---\n")
		Expect(os.Remove(filepath.Join(root, "tasks", "Gone.md"))).To(Succeed())
		Expect(os.Rename(
			filepath.Join(root, "tasks", "Old.md"),
			filepath.Join(root, "tasks", "New.md"),
		)).To(Succeed())
		write("tasks/Added.md", "---\ntitle: Added\n---\n")
		gitCommitAll(root, "changes")
		headAt := gitHead(root)
		// A working-tree edit after the commit is not in either tree.
		write("tasks/Keep.md", "---\ntitle: Keep\nstatus: next\n---\n")
		write("tasks/Uncommitted.md", "---\ntitle: Uncommitted\n---\n")

		next, err := vaultapi.ScanPageStateChangedBetween(ctx, cfg, baseAt, headAt, prev)
		Expect(err).NotTo(HaveOccurred())

		Expect(next).To(HaveKey("tasks/Keep.md"))
		Expect(next["tasks/Keep.md"]).To(Equal(prev["tasks/Keep.md"]))
		Expect(next).To(HaveKey("tasks/Edit.md"))
		Expect(next["tasks/Edit.md"]).NotTo(Equal(prev["tasks/Edit.md"]))
		Expect(next).NotTo(HaveKey("tasks/Gone.md"))
		Expect(next).NotTo(HaveKey("tasks/Old.md"))
		Expect(next).To(HaveKey("tasks/New.md"))
		Expect(next).To(HaveKey("tasks/Added.md"))
		Expect(next).NotTo(HaveKey("tasks/Uncommitted.md"))
		// The caller's previous state is not mutated.
		Expect(prev).To(HaveKey("tasks/Gone.md"))

		changes := vaultapi.DiffPageState(prev, next)
		paths := make([]string, 0, len(changes))
		for _, change := range changes {
			paths = append(paths, change.Path)
		}
		Expect(paths).To(ConsistOf(
			"tasks/Added.md",
			"tasks/Edit.md",
			"tasks/Gone.md",
			"tasks/New.md",
			"tasks/Old.md",
		))
	})

	It("reports no change for an empty commit range", func() {
		write("tasks/Keep.md", "---\ntitle: Keep\nstatus: next\n---\n")

		next, err := vaultapi.ScanPageStateChangedBetween(ctx, cfg, baseAt, baseAt, prev)
		Expect(err).NotTo(HaveOccurred())
		Expect(next).To(Equal(prev))
	})

	It("returns an error so the caller can fall back when there is no head", func() {
		_, err := vaultapi.ScanPageStateChangedBetween(ctx, cfg, "", baseAt, prev)
		Expect(err).To(HaveOccurred())
		_, err = vaultapi.ScanPageStateChangedBetween(ctx, cfg, baseAt, "", prev)
		Expect(err).To(HaveOccurred())
	})

	It("returns an error so the caller can fall back when the vault is not a git repo", func() {
		nonGit := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(nonGit, "tasks"), 0o700)).To(Succeed())
		nonGitCfg := vaultapi.Config{VaultPath: nonGit, TasksDir: "tasks"}
		nonGitPrev, err := vaultapi.ScanPageState(ctx, nonGitCfg)
		Expect(err).NotTo(HaveOccurred())

		_, err = vaultapi.ScanPageStateChangedBetween(
			ctx,
			nonGitCfg,
			"01234567",
			"89abcdef",
			nonGitPrev,
		)
		Expect(err).To(HaveOccurred())
	})
})

// gitHead returns the repository's current HEAD commit.
func gitHead(dir string) string {
	cmd := exec.Command(
		"git",
		"--git-dir", filepath.Join(dir, ".git"),
		"--work-tree", dir,
		"rev-parse", "HEAD",
	)
	out, err := cmd.Output()
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return strings.TrimSpace(string(out))
}

// gitInit and gitCommitAll give the TreeIdle spec a real repository: the check
// shells out to git, so a fake would test the fake.
func gitInit(dir string) {
	run := func(args ...string) {
		cmd := exec.Command(
			"git",
			append(
				[]string{"--git-dir", filepath.Join(dir, ".git"), "--work-tree", dir},
				args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid",
		)
		out, err := cmd.CombinedOutput()
		ExpectWithOffset(1, err).NotTo(HaveOccurred(), string(out))
	}
	run("init", "-q")
}

func gitCommitAll(dir, message string) {
	cmd := exec.Command(
		"git",
		"--git-dir", filepath.Join(dir, ".git"),
		"--work-tree", dir,
		"add", "-A",
	)
	ExpectWithOffset(1, cmd.Run()).To(Succeed())
	commit := exec.Command(
		"git",
		"--git-dir", filepath.Join(dir, ".git"),
		"--work-tree", dir,
		"commit", "-q", "-m", message,
	)
	commit.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid",
	)
	out, err := commit.CombinedOutput()
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), string(out))
}

var _ = Describe("ScanPageStateAndFingerprint", func() {
	It("returns the page state and the fingerprint from the same walk", func() {
		ctx := context.Background()
		root := GinkgoT().TempDir()
		for _, dir := range []string{"tasks", "goals", "topics"} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o700)).To(Succeed())
		}
		writeFile(filepath.Join(root, "tasks"), "Alpha", taskFrontmatter(
			"title: Alpha",
			"status: in_progress",
			"phase: execution",
		))
		writeFile(filepath.Join(root, "goals"), "Goal One", "---\ntitle: Goal One\n---\n")
		writeFile(filepath.Join(root, "topics"), "Topic One", "---\ntitle: Topic One\n---\n")
		Expect(
			os.WriteFile(filepath.Join(root, "tasks", "notes.txt"), []byte("x"), 0o600),
		).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(root, "tasks", "subdir"), 0o700)).To(Succeed())
		cfg := vaultapi.Config{
			VaultPath: root, VaultName: "v",
			TasksDir: "tasks", GoalsDir: "goals", TopicsDir: "topics",
		}

		state, fp, err := vaultapi.ScanPageStateAndFingerprint(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(state).To(HaveLen(3), "only markdown pages in the three page directories")
		for _, rel := range []string{
			filepath.Join("tasks", "Alpha.md"),
			filepath.Join("goals", "Goal One.md"),
			filepath.Join("topics", "Topic One.md"),
		} {
			info, statErr := os.Stat(filepath.Join(root, rel))
			Expect(statErr).NotTo(HaveOccurred())
			Expect(state).To(HaveKey(rel))
			Expect(state[rel].Size).To(Equal(info.Size()))
			Expect(state[rel].ModTime).To(Equal(info.ModTime()))
		}
		Expect(state).NotTo(HaveKey(filepath.Join("tasks", "notes.txt")))
		Expect(state).NotTo(HaveKey(filepath.Join("tasks", "subdir")))
		Expect(fp).To(Equal(vaultapi.PageFingerprint(ctx, cfg)))

		// ScanPageState is the same walk with the fingerprint discarded.
		plainState, err := vaultapi.ScanPageState(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(plainState).To(Equal(state))
	})

	It("tolerates a missing page directory", func() {
		ctx := context.Background()
		root := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(root, "tasks"), 0o700)).To(Succeed())
		writeFile(filepath.Join(root, "tasks"), "Alpha", taskFrontmatter(
			"title: Alpha",
			"status: next",
			"phase: todo",
		))
		cfg := vaultapi.Config{
			VaultPath: root, VaultName: "v",
			TasksDir: "tasks", GoalsDir: "missing-goals", TopicsDir: "missing-topics",
		}
		state, fp, err := vaultapi.ScanPageStateAndFingerprint(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(state).To(HaveLen(1))
		Expect(fp.Count).To(Equal(1))
	})
})

var _ = Describe("Attached archive page changes", func() {
	var (
		ctx   context.Context
		root  string
		cfg   vaultapi.Config
		index *vaultapi.Index
		store storage.PageStorage
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		root, err = os.MkdirTemp("", "vault-api-pagewatch-archive")
		Expect(err).NotTo(HaveOccurred())
		for _, dir := range []string{"tasks", "goals", "topics"} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o700)).To(Succeed())
		}
		cfg = vaultapi.Config{
			VaultPath: root, VaultName: "attached",
			TasksDir: "tasks", GoalsDir: "goals", TopicsDir: "topics",
		}
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir, storageConfig.GoalsDir, storageConfig.TopicsDir = "tasks", "goals", "topics"
		store = storage.NewPageStorage(storageConfig)
		index = vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(index.Build(ctx, store)).To(Succeed())
	})

	AfterEach(func() { _ = os.RemoveAll(root) })

	applyChanges := func(state *vaultapi.PageState) int {
		next, err := vaultapi.ScanPageState(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		changes := vaultapi.DiffPageState(*state, next)
		*state = next
		for _, change := range changes {
			Expect(vaultapi.ApplyPageChange(ctx, index, store, change)).To(BeTrue())
		}
		return len(changes)
	}

	It("moves a page into the archive and back out through ApplyPageChange", func() {
		writeFile(filepath.Join(root, "tasks"), "Alpha", taskFrontmatter(
			"task_identifier: task-alpha",
			"status: completed",
		))
		Expect(index.Build(ctx, store)).To(Succeed())
		state, err := vaultapi.ScanPageState(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())

		archiveDir := filepath.Join(root, "tasks", "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		archiveFile := filepath.Join(archiveDir, "Alpha.md")
		Expect(os.Rename(filepath.Join(root, "tasks", "Alpha.md"), archiveFile)).To(Succeed())
		Expect(applyChanges(&state)).To(Equal(2))
		Expect(index.ArchivedEntries()).To(HaveLen(1))
		Expect(index.ArchivedEntries()[0].Path).To(Equal("tasks/archive/2026/12/01/Alpha.md"))
		items, _, _ := index.QueryTasks(ctx, vaultapi.TaskFilter{})
		Expect(items).To(BeEmpty())

		Expect(os.Rename(archiveFile, filepath.Join(root, "tasks", "Alpha.md"))).To(Succeed())
		Expect(applyChanges(&state)).To(Equal(2))
		Expect(index.ArchivedEntries()).To(BeEmpty())
		items, _, _ = index.QueryTasks(ctx, vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(1))
		Expect(items[0].Title).To(Equal("Alpha"))
	})

	It("applies a tick's archive changes in one refresh batch", func() {
		archiveDir := filepath.Join(root, "tasks", "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(archiveDir, "Gone.md"),
			[]byte("---\ntask_identifier: task-gone\nstatus: completed\n---\n\nGone\n"),
			0o600,
		)).To(Succeed())
		Expect(index.Build(ctx, store)).To(Succeed())
		for _, name := range []string{"One", "Two"} {
			Expect(os.WriteFile(
				filepath.Join(archiveDir, name+".md"),
				[]byte("---\ntask_identifier: task-"+name+"\nstatus: completed\n---\n\n"+name+"\n"),
				0o600,
			)).To(Succeed())
		}
		applied := vaultapi.ApplyPageChanges(ctx, index, store, []vaultapi.PageChange{
			{Name: "Gone", Path: "tasks/archive/2026/12/01/Gone.md", Deleted: true},
			{Name: "One", Path: "tasks/archive/2026/12/01/One.md"},
			{Name: "Two", Path: "tasks/archive/2026/12/01/Two.md"},
		})
		Expect(applied).To(BeTrue())
		entries := index.ArchivedEntries()
		Expect(entries).To(HaveLen(2))
		paths := []string{entries[0].Path, entries[1].Path}
		Expect(paths).To(ConsistOf(
			"tasks/archive/2026/12/01/One.md",
			"tasks/archive/2026/12/01/Two.md",
		))
	})

	It("re-adds an archived page restored with the same size and mtime after a delete", func() {
		archiveDir := filepath.Join(root, "tasks", "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		archiveFile := filepath.Join(archiveDir, "Beta.md")
		content := []byte("---\ntask_identifier: task-beta\nstatus: completed\n---\n\nBeta\n")
		Expect(os.WriteFile(archiveFile, content, 0o600)).To(Succeed())
		info, err := os.Stat(archiveFile)
		Expect(err).NotTo(HaveOccurred())
		Expect(index.Build(ctx, store)).To(Succeed())
		Expect(index.ArchivedEntries()).To(HaveLen(1))
		// An earlier add remembers the page's stat, so the restore below would be
		// skipped by pageStatUnchanged unless the delete forgot it.
		Expect(vaultapi.ApplyPageChanges(ctx, index, store, []vaultapi.PageChange{
			{Name: "Beta", Path: "tasks/archive/2026/12/01/Beta.md"},
		})).To(BeTrue())

		Expect(os.Remove(archiveFile)).To(Succeed())
		Expect(vaultapi.ApplyPageChanges(ctx, index, store, []vaultapi.PageChange{
			{Name: "Beta", Path: "tasks/archive/2026/12/01/Beta.md", Deleted: true},
		})).To(BeTrue())
		Expect(index.ArchivedEntries()).To(BeEmpty())

		Expect(os.WriteFile(archiveFile, content, 0o600)).To(Succeed())
		Expect(os.Chtimes(archiveFile, info.ModTime(), info.ModTime())).To(Succeed())
		Expect(vaultapi.ApplyPageChanges(ctx, index, store, []vaultapi.PageChange{
			{Name: "Beta", Path: "tasks/archive/2026/12/01/Beta.md"},
		})).To(BeTrue())
		Expect(index.ArchivedEntries()).To(HaveLen(1))
	})

	It("drops a held archive entry when the archive path becomes a symlink", func() {
		archiveDir := filepath.Join(root, "tasks", "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		archiveFile := filepath.Join(archiveDir, "Beta.md")
		Expect(os.WriteFile(
			archiveFile,
			[]byte("---\ntask_identifier: task-beta\nstatus: completed\n---\n\nBeta\n"),
			0o600,
		)).To(Succeed())
		Expect(index.Build(ctx, store)).To(Succeed())
		Expect(index.ArchivedEntries()).To(HaveLen(1))

		target := filepath.Join(root, "target.md")
		Expect(os.WriteFile(
			target, []byte("---\nstatus: completed\n---\nBody\n"), 0o600,
		)).To(Succeed())
		Expect(os.Remove(archiveFile)).To(Succeed())
		Expect(os.Symlink(target, archiveFile)).To(Succeed())

		Expect(vaultapi.ApplyPageChange(ctx, index, store, vaultapi.PageChange{
			Name: "Beta",
			Path: "tasks/archive/2026/12/01/Beta.md",
		})).To(BeTrue())
		Expect(index.ArchivedEntries()).To(BeEmpty())
	})

	It("returns false when an archived page cannot be read", func() {
		archiveDir := filepath.Join(root, "tasks", "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		archiveFile := filepath.Join(archiveDir, "Beta.md")
		Expect(os.WriteFile(
			archiveFile,
			[]byte("---\ntask_identifier: task-beta\nstatus: completed\n---\n\nBeta\n"),
			0o600,
		)).To(Succeed())
		Expect(os.Chmod(archiveFile, 0o000)).To(Succeed())
		DeferCleanup(func() { _ = os.Chmod(archiveFile, 0o600) })

		Expect(vaultapi.ApplyPageChange(ctx, index, store, vaultapi.PageChange{
			Name: "Beta",
			Path: "tasks/archive/2026/12/01/Beta.md",
		})).To(BeFalse())
	})
})
