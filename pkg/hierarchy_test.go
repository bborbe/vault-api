// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

var _ = Describe("Hierarchy folders", func() {
	var vaultPath string

	BeforeEach(func() {
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-hierarchy-")
		Expect(err).To(BeNil())
		for _, name := range []string{
			"21 Themes",
			"22 Objectives",
			"23 Topics",
			"24 Goals",
			"25 Tasks",
			"Archive Tasks",
		} {
			Expect(os.MkdirAll(filepath.Join(vaultPath, name), 0o755)).To(Succeed())
		}
		// A file whose name ends in a hierarchy suffix is not a folder and must
		// not be discovered.
		Expect(os.WriteFile(
			filepath.Join(vaultPath, "Goals"),
			[]byte("not a directory"),
			0o644,
		)).To(Succeed())
	})

	AfterEach(func() {
		Expect(os.RemoveAll(vaultPath)).To(Succeed())
	})

	Describe("DiscoverHierarchyFolders", func() {
		It("returns hierarchy folders in category then numeric-prefix order", func() {
			Expect(vaultapi.DiscoverHierarchyFolders(vaultPath)).To(Equal([]string{
				"21 Themes",
				"22 Objectives",
				"24 Goals",
				"25 Tasks",
				"Archive Tasks",
			}))
		})

		It("returns an empty slice for a missing vault path", func() {
			Expect(vaultapi.DiscoverHierarchyFolders(
				filepath.Join(vaultPath, "does-not-exist"),
			)).To(Equal([]string{}))
		})

		It("returns an empty slice for an empty path", func() {
			Expect(vaultapi.DiscoverHierarchyFolders("")).To(Equal([]string{}))
		})
	})

	Describe("LinkIndex.Folders", func() {
		It("partitions the discovered folders by category", func() {
			index := vaultapi.NewLinkIndex(vaultapi.Config{
				VaultPath: vaultPath,
				VaultName: "test-vault",
			})
			folders, err := index.Folders()
			Expect(err).To(BeNil())
			Expect(folders.Vault).To(Equal("test-vault"))
			Expect(folders.Themes).To(Equal([]string{"21 Themes"}))
			Expect(folders.Objectives).To(Equal([]string{"22 Objectives"}))
			Expect(folders.Goals).To(Equal([]string{"24 Goals"}))
			Expect(folders.Tasks).To(Equal([]string{"25 Tasks", "Archive Tasks"}))
			Expect(folders.Folders).To(HaveLen(5))
		})
	})
})
