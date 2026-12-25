// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

var _ = Describe("GitDiffer", func() {
	var (
		ctx       context.Context
		vaultPath string
		differ    vaultapi.Differ
	)

	// git runs the same flag form the differ uses (--git-dir/--work-tree) rather
	// than -C, so the fixture and the code under test resolve the repository the
	// same way.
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

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-differ")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(vaultPath) })
		git("init", "-q")
		differ = vaultapi.NewGitDiffer(vaultPath)
	})

	It("reports a modified task file between two commits", func() {
		write("25 Tasks/Probe Task.md", "---\ntask_identifier: abc\nstatus: hold\n---\n# One\n")
		oldHead := commit("add probe")
		write("25 Tasks/Probe Task.md", "---\ntask_identifier: abc\nstatus: hold\n---\n# Two\n")
		newHead := commit("edit probe")

		changes, err := differ.Diff(ctx, oldHead, newHead)
		Expect(err).NotTo(HaveOccurred())
		Expect(changes).To(Equal([]vaultapi.Change{
			{Path: "25 Tasks/Probe Task.md", Status: vaultapi.ChangeModified},
		}))
	})

	It("reports a newly added task file", func() {
		write("25 Tasks/First.md", "---\nstatus: hold\n---\n")
		oldHead := commit("add first")
		write("25 Tasks/Probe Task.md", "---\ntask_identifier: abc\nstatus: hold\n---\n# One\n")
		newHead := commit("add probe")

		changes, err := differ.Diff(ctx, oldHead, newHead)
		Expect(err).NotTo(HaveOccurred())
		Expect(changes).To(Equal([]vaultapi.Change{
			{Path: "25 Tasks/Probe Task.md", Status: vaultapi.ChangeAdded},
		}))
	})

	It("reports an added file and reads a deleted one from the old commit", func() {
		write("25 Tasks/Probe Task.md", "---\ntask_identifier: abc\nstatus: hold\n---\n# One\n")
		oldHead := commit("add probe")

		Expect(os.Remove(filepath.Join(vaultPath, "25 Tasks/Probe Task.md"))).To(Succeed())
		newHead := commit("delete probe")

		changes, err := differ.Diff(ctx, oldHead, newHead)
		Expect(err).NotTo(HaveOccurred())
		Expect(changes).To(Equal([]vaultapi.Change{
			{Path: "25 Tasks/Probe Task.md", Status: vaultapi.ChangeDeleted},
		}))

		content, err := differ.ReadAt(ctx, oldHead, "25 Tasks/Probe Task.md")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(content)).To(ContainSubstring("task_identifier: abc"))
	})

	It("reports nothing for two identical commits", func() {
		write("25 Tasks/Probe Task.md", "---\nstatus: hold\n---\n")
		head := commit("add probe")

		changes, err := differ.Diff(ctx, head, head)
		Expect(err).NotTo(HaveOccurred())
		Expect(changes).To(BeEmpty())
	})

	It("reports a commit that is present", func() {
		write("25 Tasks/Probe Task.md", "---\nstatus: hold\n---\n")
		head := commit("add probe")

		exists, err := differ.Exists(ctx, head)
		Expect(err).NotTo(HaveOccurred())
		Expect(exists).To(BeTrue())
	})

	It("reports a commit the repository does not hold", func() {
		write("25 Tasks/Probe Task.md", "---\nstatus: hold\n---\n")
		commit("add probe")

		// A SHA that is well-formed but absent: this is the re-cloned volume, the
		// force-push and the gc, and it is the case that would otherwise wedge
		// publishing on a retry that can never succeed.
		exists, err := differ.Exists(ctx, "0123456789abcdef0123456789abcdef01234567")
		Expect(err).NotTo(HaveOccurred())
		Expect(exists).To(BeFalse())
	})

	It("reports an empty commit as absent without asking git", func() {
		exists, err := differ.Exists(ctx, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(exists).To(BeFalse())
	})

	It("returns an error for an unreadable repository rather than reporting absence", func() {
		// The distinction matters: a broken git-dir must not be silently reported as
		// "the baseline is gone", or the caller would adopt HEAD on a repository it
		// cannot read and hide the real fault.
		broken := vaultapi.NewGitDiffer(filepath.Join(vaultPath, "does-not-exist"))
		exists, err := broken.Exists(ctx, "0123456789abcdef0123456789abcdef01234567")
		Expect(err).To(HaveOccurred())
		Expect(exists).To(BeFalse())
	})

	It("reports a path containing a quote verbatim", func() {
		// -z is what makes this work: without it git C-quotes the path and it would
		// never match the tasks dir.
		write(`25 Tasks/Say "hi".md`, "---\nstatus: hold\n---\n# One\n")
		oldHead := commit("add quoted task")
		write(`25 Tasks/Say "hi".md`, "---\nstatus: hold\n---\n# Two\n")
		newHead := commit("edit quoted task")

		changes, err := differ.Diff(ctx, oldHead, newHead)
		Expect(err).NotTo(HaveOccurred())
		Expect(changes).To(Equal([]vaultapi.Change{
			{Path: `25 Tasks/Say "hi".md`, Status: vaultapi.ChangeModified},
		}))
	})

	It("reports a non-ASCII path unquoted so it can match the tasks dir", func() {
		// git C-quotes such a path by default, and a quoted path never matches the
		// tasks-dir prefix — the file would be skipped silently.
		write("25 Tasks/Käse Task.md", "---\nstatus: hold\n---\n# One\n")
		oldHead := commit("add unicode task")
		write("25 Tasks/Käse Task.md", "---\nstatus: hold\n---\n# Two\n")
		newHead := commit("edit unicode task")

		changes, err := differ.Diff(ctx, oldHead, newHead)
		Expect(err).NotTo(HaveOccurred())
		Expect(changes).To(Equal([]vaultapi.Change{
			{Path: "25 Tasks/Käse Task.md", Status: vaultapi.ChangeModified},
		}))
	})

	It(
		"publishes no event for a real move commit into the archive and one upsert for the move back",
		func() {
			publisher := &fakePublisher{}
			emitter := vaultapi.NewEmitter(vaultapi.Config{
				VaultPath: vaultPath,
				VaultName: "private-personal",
				TasksDir:  "25 Tasks",
				GoalsDir:  "24 Goals",
			}, differ, publisher)
			content := "---\ntask_identifier: 11111111-2222-3333-4444-555555555555\nstatus: completed\n---\n# Probe\n"
			write("25 Tasks/Probe Task.md", content)
			beforeMove := commit("add finished probe")

			Expect(os.Remove(filepath.Join(vaultPath, "25 Tasks/Probe Task.md"))).To(Succeed())
			write("25 Tasks/archive/2026/12/15/Probe Task.md", content)
			afterMove := commit("archive probe")
			Expect(emitter.Emit(ctx, beforeMove, afterMove)).To(Succeed())
			Expect(publisher.changed).To(BeEmpty())
			Expect(publisher.deleted).To(BeEmpty())

			Expect(os.Remove(
				filepath.Join(vaultPath, "25 Tasks/archive/2026/12/15/Probe Task.md"),
			)).To(Succeed())
			write(
				"25 Tasks/Probe Task.md",
				"---\ntask_identifier: 11111111-2222-3333-4444-555555555555\nstatus: in_progress\n---\n# Reopened\n",
			)
			afterReopen := commit("reopen probe")
			Expect(emitter.Emit(ctx, afterMove, afterReopen)).To(Succeed())
			Expect(publisher.deleted).To(BeEmpty())
			Expect(publisher.changed).To(HaveLen(1))
			Expect(string(publisher.changed[0].Content)).To(Equal("# Reopened\n"))
		},
	)
})

var _ = Describe("GitDiffer ReadManyAt", func() {
	It("reads several paths at one head in one batch and fails on a missing path", func() {
		ctx := context.Background()
		vaultPath, err := os.MkdirTemp("", "vault-api-batch-read")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(vaultPath) })
		Expect(os.MkdirAll(filepath.Join(vaultPath, "25 Tasks"), 0o700)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(vaultPath, "25 Tasks", "A.md"), []byte("alpha\n"), 0o600,
		)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(vaultPath, "25 Tasks", "B.md"), []byte("beta\n"), 0o600,
		)).To(Succeed())
		initGitRepo(vaultPath)
		commitAll(vaultPath, "seed")
		head := vaultapi.ResolveHead(vaultPath)
		Expect(head).NotTo(BeEmpty())

		batch, ok := vaultapi.NewGitDiffer(vaultPath).(vaultapi.BatchReader)
		Expect(ok).To(BeTrue())
		contents, err := batch.ReadManyAt(ctx, head, []string{"25 Tasks/A.md", "25 Tasks/B.md"})
		Expect(err).NotTo(HaveOccurred())
		Expect(string(contents["25 Tasks/A.md"])).To(Equal("alpha\n"))
		Expect(string(contents["25 Tasks/B.md"])).To(Equal("beta\n"))

		_, err = batch.ReadManyAt(ctx, head, []string{"25 Tasks/Missing.md"})
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, vaultapi.ErrNotAtRef)).To(BeTrue(), "err=%v", err)

		// Two spaces in the path must still classify as a missing path.
		_, err = batch.ReadManyAt(
			ctx,
			head,
			[]string{"25 Tasks/archive/2026/12/01/Missing Page.md"},
		)
		Expect(errors.Is(err, vaultapi.ErrNotAtRef)).To(BeTrue(), "err=%v", err)

		// A directory path is a tree object, not a blob.
		_, err = batch.ReadManyAt(ctx, head, []string{"25 Tasks"})
		Expect(err).To(HaveOccurred())
		Expect(errors.Is(err, vaultapi.ErrNotAtRef)).To(BeFalse(), "err=%v", err)

		// An empty path list is a no-op, not an error.
		empty, err := batch.ReadManyAt(ctx, head, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(empty).To(BeEmpty())
	})

	It("falls back to ReadAt for a path containing a newline", func() {
		ctx := context.Background()
		vaultPath, err := os.MkdirTemp("", "vault-api-batch-newline")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(vaultPath) })
		Expect(os.MkdirAll(filepath.Join(vaultPath, "25 Tasks"), 0o700)).To(Succeed())
		path := "25 Tasks/New\nLine.md"
		Expect(os.WriteFile(
			filepath.Join(vaultPath, "25 Tasks", "New\nLine.md"), []byte("newline\n"), 0o600,
		)).To(Succeed())
		initGitRepo(vaultPath)
		commitAll(vaultPath, "seed")
		head := vaultapi.ResolveHead(vaultPath)

		batch, ok := vaultapi.NewGitDiffer(vaultPath).(vaultapi.BatchReader)
		Expect(ok).To(BeTrue())
		contents, err := batch.ReadManyAt(ctx, head, []string{path})
		Expect(err).NotTo(HaveOccurred())
		Expect(string(contents[path])).To(Equal("newline\n"))
	})
})
