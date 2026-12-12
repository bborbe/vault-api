// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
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
		next, err := vaultapi.ScanPageState(cfg)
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

		state, err := vaultapi.ScanPageState(cfg)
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

		items, _, _ := index.QueryTasks(vaultapi.TaskFilter{})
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
		state, err := vaultapi.ScanPageState(cfg)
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

		items, _, _ := index.QueryTasks(vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(1))
		Expect(items[0].Status).To(Equal("in_progress"))

		var ev stream.Event
		Eventually(ch, time.Second).Should(Receive(&ev))
		Expect(ev.Deleted).To(BeFalse())
	})

	It("removes a deleted page and publishes the delete", func() {
		state, err := vaultapi.ScanPageState(cfg)
		Expect(err).NotTo(HaveOccurred())
		writeFile(filepath.Join(root, "tasks"), "Delete Me", taskFrontmatter(
			"title: Delete Me",
			"status: next",
			"phase: todo",
		))
		Expect(pollOnce(&state)).To(Equal(1))
		items, _, _ := index.QueryTasks(vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(1))

		_, ch, cancel, _ := hub.Subscribe(hub.CurrentSeq())
		defer cancel()

		Expect(os.Remove(filepath.Join(root, "tasks", "Delete Me.md"))).To(Succeed())
		Expect(pollOnce(&state)).To(Equal(1))

		items, _, _ = index.QueryTasks(vaultapi.TaskFilter{})
		Expect(items).To(BeEmpty())

		var ev stream.Event
		Eventually(ch, time.Second).Should(Receive(&ev))
		Expect(ev.Deleted).To(BeTrue())
		Expect(ev.Path).To(Equal(filepath.Join("tasks", "Delete Me.md")))
	})

	It("leaves the index untouched when no page moved", func() {
		state, err := vaultapi.ScanPageState(cfg)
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
		state, err := vaultapi.ScanPageState(cfg)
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
		state, err := vaultapi.ScanPageState(cfg)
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
		_, err := vaultapi.ScanPageState(vaultapi.Config{
			VaultPath: filepath.Join(root, "does-not-exist"),
			TasksDir:  "tasks",
		})
		Expect(err).To(HaveOccurred())

		state, err := vaultapi.ScanPageState(vaultapi.Config{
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
