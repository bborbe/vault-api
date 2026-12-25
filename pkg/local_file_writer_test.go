// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/gitrest"
)

var _ = Describe("LocalFileWriter", func() {
	var (
		ctx    context.Context
		root   string
		writer vaultapi.FileClient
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

	It("deletes an existing page", func() {
		target := filepath.Join(root, "25 Tasks", "Alpha.md")
		Expect(os.MkdirAll(filepath.Dir(target), 0o755)).To(Succeed())
		Expect(os.WriteFile(target, []byte("x"), 0o644)).To(Succeed())

		Expect(writer.DeleteFile(ctx, "25 Tasks/Alpha.md")).To(Succeed())

		_, err := os.Stat(target)
		Expect(os.IsNotExist(err)).To(BeTrue())
	})

	It("answers a wrapped 404 StatusError for a missing page", func() {
		err := writer.DeleteFile(ctx, "25 Tasks/Missing.md")
		Expect(err).To(HaveOccurred())
		var statusErr *gitrest.StatusError
		Expect(errors.As(err, &statusErr)).To(BeTrue())
		Expect(statusErr.StatusCode).To(Equal(http.StatusNotFound))
	})

	It("refuses to delete a path outside the vault", func() {
		err := writer.DeleteFile(ctx, "../outside.md")
		Expect(errors.Is(err, vaultapi.ErrWritePathInvalid)).To(BeTrue(), "got %v", err)
	})

	It("lists files matching the glob with vault-relative paths", func() {
		for _, rel := range []string{
			"25 Tasks/Alpha.md",
			"25 Tasks/archive/2026/12/01/Beta.md",
			"25 Tasks/archive/2026/12/01/Nested/Gamma.md",
		} {
			target := filepath.Join(root, filepath.FromSlash(rel))
			Expect(os.MkdirAll(filepath.Dir(target), 0o755)).To(Succeed())
			Expect(os.WriteFile(target, []byte("x"), 0o644)).To(Succeed())
		}

		files, err := writer.ListFiles(ctx, "25 Tasks/archive/*/*/*/*.md")
		Expect(err).NotTo(HaveOccurred())
		Expect(files).To(Equal([]string{"25 Tasks/archive/2026/12/01/Beta.md"}))

		top, err := writer.ListFiles(ctx, "25 Tasks/*.md")
		Expect(err).NotTo(HaveOccurred())
		Expect(top).To(Equal([]string{"25 Tasks/Alpha.md"}))
	})

	It("skips the .git directory when listing files", func() {
		gitFile := filepath.Join(root, ".git", "objects", "ignored.md")
		Expect(os.MkdirAll(filepath.Dir(gitFile), 0o755)).To(Succeed())
		Expect(os.WriteFile(gitFile, []byte("x"), 0o644)).To(Succeed())

		files, err := writer.ListFiles(ctx, "*/*/*.md")
		Expect(err).NotTo(HaveOccurred())
		Expect(files).To(BeEmpty())
	})
})
