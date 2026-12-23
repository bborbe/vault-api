// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// These specs live in the internal package so they can observe which pages a
// refresh actually reads through the readHook seam; they run under the external
// suite's RunSpecs.
var _ = Describe("LinkIndex refresh reads", func() {
	var (
		ctx       context.Context
		vaultPath string
		index     *LinkIndex
		reads     []string
	)

	write := func(rel, body string) {
		full := filepath.Join(vaultPath, filepath.FromSlash(rel))
		Expect(os.MkdirAll(filepath.Dir(full), 0o700)).To(Succeed())
		Expect(os.WriteFile(full, []byte(body), 0o600)).To(Succeed())
	}
	git := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", vaultPath}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid",
		)
		out, err := cmd.CombinedOutput()
		ExpectWithOffset(1, err).NotTo(HaveOccurred(), string(out))
	}
	refresh := func() {
		reads = nil
		Expect(index.Refresh(ctx)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		vaultPath = GinkgoT().TempDir()
		write("24 Goals/Target Goal.md", "---\npage_type: goal\n---\n\nGoal body.\n")
		write("25 Tasks/Linker.md", "---\npage_type: task\n---\n\nSee [[Target Goal]].\n")
		write("25 Tasks/Other.md", "---\npage_type: task\n---\n\nNo links.\n")
		git("init", "-q")
		git("add", "-A")
		git("commit", "-q", "-m", "base")
		index = NewLinkIndex(Config{VaultPath: vaultPath, VaultName: "fixture"})
		index.readHook = func(rel string) { reads = append(reads, rel) }
		reads = nil
		Expect(index.Refresh(ctx)).To(Succeed())
		Expect(reads).To(ConsistOf(
			"24 Goals/Target Goal.md",
			"25 Tasks/Linker.md",
			"25 Tasks/Other.md",
		))
	})

	It("re-reads zero entries when the tree is unchanged on the changed-set path", func() {
		refresh()
		Expect(reads).To(BeEmpty())
	})

	It("re-reads zero entries when the tree is unchanged on the full-walk backstop", func() {
		// An expired lastWalk forces the full walk instead of the changed set.
		index.lastWalk = time.Time{}
		refresh()
		Expect(reads).To(BeEmpty())
	})

	It("re-reads exactly the changed page on the changed-set path", func() {
		write("25 Tasks/Linker.md", "---\npage_type: task\n---\n\nNo link any more.\n")
		refresh()
		Expect(reads).To(Equal([]string{"25 Tasks/Linker.md"}))
	})

	It("re-reads exactly the changed page on the full-walk backstop", func() {
		write("25 Tasks/Other.md", "---\npage_type: task\n---\n\nNow links [[Target Goal]].\n")
		index.lastWalk = time.Time{}
		refresh()
		Expect(reads).To(Equal([]string{"25 Tasks/Other.md"}))
	})

	It("re-reads an added page and nothing else", func() {
		write("25 Tasks/New.md", "See [[Target Goal]].\n")
		refresh()
		Expect(reads).To(Equal([]string{"25 Tasks/New.md"}))
	})

	It("keeps the published maps when nothing changed", func() {
		before := index.snapshot()
		refresh()
		after := index.snapshot()
		Expect(fmt.Sprintf("%p", after.names)).To(Equal(fmt.Sprintf("%p", before.names)))
		Expect(fmt.Sprintf("%p", after.inbound)).To(Equal(fmt.Sprintf("%p", before.inbound)))
		Expect(fmt.Sprintf("%p", after.files)).To(Equal(fmt.Sprintf("%p", before.files)))
	})
})

var _ = Describe("LinkIndex deleted page reads", func() {
	It("re-reads zero entries when a page is deleted", func() {
		ctx := context.Background()
		vaultPath := GinkgoT().TempDir()
		write := func(rel, body string) {
			full := filepath.Join(vaultPath, filepath.FromSlash(rel))
			Expect(os.MkdirAll(filepath.Dir(full), 0o700)).To(Succeed())
			Expect(os.WriteFile(full, []byte(body), 0o600)).To(Succeed())
		}
		write("25 Tasks/Gone.md", "See [[Target]].\n")
		write("24 Goals/Target.md", "Goal.\n")
		var reads []string
		index := NewLinkIndex(Config{VaultPath: vaultPath, VaultName: "fixture"})
		index.readHook = func(rel string) { reads = append(reads, rel) }
		Expect(index.Refresh(ctx)).To(Succeed())
		reads = nil
		Expect(os.Remove(filepath.Join(vaultPath, "25 Tasks", "Gone.md"))).To(Succeed())
		Expect(index.Refresh(ctx)).To(Succeed())
		Expect(reads).To(BeEmpty())
	})
})
