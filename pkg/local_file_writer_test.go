// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

var _ = Describe("LocalFileWriter", func() {
	var (
		ctx    context.Context
		root   string
		writer vaultapi.FileWriter
	)

	BeforeEach(func() {
		ctx = context.Background()
		root = GinkgoT().TempDir()
		writer = vaultapi.NewLocalFileWriter(root)
	})

	It("replaces an existing page in place", func() {
		target := filepath.Join(root, "25 Tasks", "Some Task.md")
		Expect(os.MkdirAll(filepath.Dir(target), 0o755)).To(Succeed())
		Expect(os.WriteFile(target, []byte("---\nflag: false\n---\n"), 0o644)).To(Succeed())

		Expect(writer.WriteFile(ctx, "25 Tasks/Some Task.md", []byte("---\nflag: true\n---\n"))).
			To(Succeed())

		Expect(os.ReadFile(target)).To(Equal([]byte("---\nflag: true\n---\n")))
	})

	It("creates a new page and its directory", func() {
		Expect(writer.WriteFile(ctx, "24 Goals/New Goal.md", []byte("body"))).To(Succeed())

		content, err := os.ReadFile(filepath.Join(root, "24 Goals", "New Goal.md"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(content)).To(Equal("body"))
		info, err := os.Stat(filepath.Join(root, "24 Goals", "New Goal.md"))
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o644)))
	})

	It("keeps an existing page's mode", func() {
		target := filepath.Join(root, "page.md")
		Expect(os.WriteFile(target, []byte("old"), 0o600)).To(Succeed())

		Expect(writer.WriteFile(ctx, "page.md", []byte("new"))).To(Succeed())

		info, err := os.Stat(target)
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o600)))
	})

	It("leaves no temporary file behind", func() {
		Expect(writer.WriteFile(ctx, "25 Tasks/A.md", []byte("x"))).To(Succeed())

		entries, err := os.ReadDir(filepath.Join(root, "25 Tasks"))
		Expect(err).NotTo(HaveOccurred())
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		Expect(names).To(ConsistOf("A.md"))
	})

	DescribeTable("refuses a path it must not touch",
		func(filePath string) {
			err := writer.WriteFile(ctx, filePath, []byte("x"))
			Expect(errors.Is(err, vaultapi.ErrWritePathInvalid)).To(BeTrue(), "got %v", err)
		},
		Entry("empty", ""),
		Entry("absolute", "/etc/passwd"),
		Entry("parent", ".."),
		Entry("climbing out", "../outside.md"),
		Entry("climbing out after a directory", "25 Tasks/../../outside.md"),
		Entry("the vault root itself", "."),
	)

	It("writes nothing outside the vault for an escaping path", func() {
		outside := filepath.Join(filepath.Dir(root), "outside.md")
		_ = writer.WriteFile(ctx, "../outside.md", []byte("x"))

		_, err := os.Stat(outside)
		Expect(os.IsNotExist(err)).To(BeTrue())
	})
})
