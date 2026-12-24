// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	stderrors "errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

var _ = Describe("PageFingerprint", func() {
	var (
		root string
		cfg  vaultapi.Config
	)

	BeforeEach(func() {
		var err error
		root, err = os.MkdirTemp("", "vault-api-fp")
		Expect(err).NotTo(HaveOccurred())
		for _, dir := range []string{"T", "G", "P"} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o750)).To(Succeed())
		}
		cfg = vaultapi.Config{VaultPath: root, TasksDir: "T", GoalsDir: "G", TopicsDir: "P"}
	})

	AfterEach(func() { _ = os.RemoveAll(root) })

	write := func(rel string, mod time.Time) {
		path := filepath.Join(root, rel)
		Expect(os.WriteFile(path, []byte("x"), 0o600)).To(Succeed())
		Expect(os.Chtimes(path, mod, mod)).To(Succeed())
	}

	It("is zero for empty or missing directories", func() {
		cfg.TopicsDir = "missing"
		Expect(
			vaultapi.PageFingerprint(context.Background(), cfg),
		).To(Equal(vaultapi.Fingerprint{}))
	})

	It("counts only markdown files across the three directories", func() {
		base := time.Unix(1_700_000_000, 0)
		write("T/a.md", base)
		write("G/b.md", base.Add(time.Minute))
		write("P/c.md", base.Add(2*time.Minute))
		write("T/notes.txt", base.Add(time.Hour))
		Expect(os.MkdirAll(filepath.Join(root, "T", "sub.md"), 0o750)).To(Succeed())
		fp := vaultapi.PageFingerprint(context.Background(), cfg)
		Expect(fp.Count).To(Equal(3))
		Expect(fp.MaxModTime.Equal(base.Add(2 * time.Minute))).To(BeTrue())
	})

	It("moves when a file is edited, created or deleted", func() {
		base := time.Unix(1_700_000_000, 0)
		write("T/a.md", base)
		first := vaultapi.PageFingerprint(context.Background(), cfg)

		write("T/a.md", base.Add(time.Second))
		edited := vaultapi.PageFingerprint(context.Background(), cfg)
		Expect(edited).NotTo(Equal(first))

		write("T/b.md", base)
		created := vaultapi.PageFingerprint(context.Background(), cfg)
		Expect(created).NotTo(Equal(edited))

		Expect(os.Remove(filepath.Join(root, "T", "b.md"))).To(Succeed())
		Expect(vaultapi.PageFingerprint(context.Background(), cfg)).To(Equal(edited))
	})

	// A same-directory rename preserves the mtime and keeps the count, so
	// without the name digest the fingerprint would read as idle and the tick
	// would skip the rename — the old row would stay served and the new page
	// would never be indexed.
	It("moves when a page is renamed in place, although mtime and count stay", func() {
		base := time.Unix(1_700_000_000, 0)
		write("T/a.md", base)
		before := vaultapi.PageFingerprint(context.Background(), cfg)

		Expect(os.Rename(
			filepath.Join(root, "T", "a.md"),
			filepath.Join(root, "T", "b.md"),
		)).To(Succeed())

		after := vaultapi.PageFingerprint(context.Background(), cfg)
		Expect(after.Count).To(Equal(before.Count))
		Expect(after.MaxModTime.Equal(before.MaxModTime)).To(BeTrue())
		Expect(after).NotTo(Equal(before))
	})

	// An unset page directory must not fall back to the vault root:
	// filepath.Join(path, "") is the root itself, so a root-level markdown file
	// would otherwise be folded into the digest and move the fingerprint on
	// edits the index does not read.
	It("ignores an unset page directory instead of reading the vault root", func() {
		base := time.Unix(1_700_000_000, 0)
		write("T/a.md", base)
		write("root.md", base)
		cfg.GoalsDir = ""
		cfg.TopicsDir = ""

		fp := vaultapi.PageFingerprint(context.Background(), cfg)
		Expect(fp.Count).To(Equal(1))
	})
})

var _ = Describe("PageFingerprintContext", func() {
	var (
		root string
		cfg  vaultapi.Config
	)

	BeforeEach(func() {
		var err error
		root, err = os.MkdirTemp("", "vault-api-fp-ctx")
		Expect(err).NotTo(HaveOccurred())
		for _, dir := range []string{"T", "G", "P"} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o750)).To(Succeed())
		}
		cfg = vaultapi.Config{VaultPath: root, TasksDir: "T", GoalsDir: "G", TopicsDir: "P"}
	})

	AfterEach(func() { _ = os.RemoveAll(root) })

	It("returns the same fingerprint as PageFingerprint for a live context", func() {
		Expect(os.WriteFile(filepath.Join(root, "T", "a.md"), []byte("x"), 0o600)).To(Succeed())
		fp, err := vaultapi.PageFingerprintContext(context.Background(), cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(fp).To(Equal(vaultapi.PageFingerprint(context.Background(), cfg)))
	})

	// The walk stats every page; a tick under a deadline must stop at the
	// deadline instead of finishing the walk and only then noticing.
	It("returns the context error when the deadline has already passed", func() {
		Expect(os.WriteFile(filepath.Join(root, "T", "a.md"), []byte("x"), 0o600)).To(Succeed())
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := vaultapi.PageFingerprintContext(ctx, cfg)
		Expect(err).To(HaveOccurred())
		Expect(stderrors.Is(err, context.Canceled)).To(BeTrue())
	})

	// The walk checks ctx every 256 entries, so a deadline that lands mid-walk
	// stops the walk rather than finishing every stat first.
	It("returns the context error when the deadline lands mid-walk", func() {
		for i := 0; i < 300; i++ {
			Expect(os.WriteFile(
				filepath.Join(root, "T", fmt.Sprintf("p%03d.md", i)),
				[]byte("x"), 0o600,
			)).To(Succeed())
		}
		// The walk checks ctx before the directory, at entry 0, and at entry 256.
		// This context is done on the third check, so the cancellation lands
		// inside the loop.
		ctx := &cancelOnCheck{checks: 2}
		_, err := vaultapi.PageFingerprintContext(ctx, cfg)
		Expect(err).To(HaveOccurred())
		Expect(stderrors.Is(err, context.Canceled)).To(BeTrue())
	})
})

// cancelOnCheck is a context that answers Err() with context.Canceled after
// `checks` calls that returned nil, so a test can cancel a walk between two
// of its periodic ctx checks.
type cancelOnCheck struct {
	context.Context
	checks int
	calls  int
}

func (c *cancelOnCheck) Err() error {
	c.calls++
	if c.calls > c.checks {
		return context.Canceled
	}
	return nil
}
