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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// These specs live in the internal package because ChangedSet's result type is
// unexported; they run under the external suite's RunSpecs.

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

		pages, err := ChangedSet(ctx, vaultPath, base, []string{"25 Tasks"})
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

		pages, err := ChangedSet(ctx, vaultPath, base, []string{"25 Tasks"})
		Expect(err).NotTo(HaveOccurred())
		Expect(names(pages)).To(ConsistOf(
			"25 Tasks/Alpha",
			"25 Tasks/AlphaRenamed",
		))
	})

	It("reports nothing when the tree has not moved since the base", func() {
		base := commit("base")

		pages, err := ChangedSet(ctx, vaultPath, base, []string{"25 Tasks"})
		Expect(err).NotTo(HaveOccurred())
		Expect(pages).To(BeEmpty())
	})

	It("ignores pages outside the configured directories and non-markdown files", func() {
		base := commit("base")
		write("25 Tasks/Notes.txt", "not a page")
		write("50 Knowledge Base/Other.md", "---\ntitle: Other\n---\n")

		pages, err := ChangedSet(ctx, vaultPath, base, []string{"25 Tasks"})
		Expect(err).NotTo(HaveOccurred())
		Expect(pages).To(BeEmpty())
	})

	It("refuses an empty base with ErrNoIndexedHead", func() {
		_, err := ChangedSet(ctx, vaultPath, "", []string{"25 Tasks"})
		Expect(stderrors.Is(err, ErrNoIndexedHead)).To(BeTrue())
	})
})
