// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build darwin

package vaultapi

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// pageEntriesOf filters a scan result to the entries PageFingerprint keeps.
func pageEntriesOf(entries []fingerprintEntry) []fingerprintEntry {
	out := make([]fingerprintEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir || filepath.Ext(entry.Name) != ".md" {
			continue
		}
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

var _ = Describe("bulkScanFingerprintDir", func() {
	ctx := context.Background()

	It("reads the same page entries as the per-entry fallback", func() {
		root := GinkgoT().TempDir()
		pages := filepath.Join(root, "T")
		Expect(os.MkdirAll(filepath.Join(pages, "sub.md"), 0o750)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(pages, "a.md"), []byte("one"), 0o600)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(pages, "b.txt"), []byte("two"), 0o600)).To(Succeed())
		target := filepath.Join(root, "target.md")
		Expect(os.WriteFile(target, []byte("target"), 0o600)).To(Succeed())
		Expect(os.Symlink(target, filepath.Join(pages, "link.md"))).To(Succeed())

		bulk, err := bulkScanFingerprintDir(ctx, pages)
		Expect(err).NotTo(HaveOccurred())
		fallback := statFingerprintDir(ctx, pages)

		Expect(pageEntriesOf(bulk)).To(Equal(fallback))
	})

	It("returns an error for a missing directory", func() {
		_, err := bulkScanFingerprintDir(ctx, filepath.Join(GinkgoT().TempDir(), "absent"))
		Expect(err).To(HaveOccurred())
	})

	It("stops with the context error when the context is already cancelled", func() {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		_, err := bulkScanFingerprintDir(cancelled, GinkgoT().TempDir())
		Expect(err).To(MatchError(context.Canceled))
	})
})

var _ = Describe("PageFingerprint bulk and fallback parity", func() {
	ctx := context.Background()

	It("produces the same fingerprint through the bulk scan and the forced fallback", func() {
		root := GinkgoT().TempDir()
		pages := filepath.Join(root, "T")
		Expect(os.MkdirAll(pages, 0o750)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(pages, "a.md"), []byte("one"), 0o600)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(pages, "b.md"), []byte("two"), 0o600)).To(Succeed())
		cfg := Config{VaultPath: root, TasksDir: "T"}

		viaBulk := PageFingerprint(ctx, cfg)

		original := bulkScanDir
		bulkScanDir = func(context.Context, string) ([]fingerprintEntry, error) {
			return nil, errors.New("forced fallback")
		}
		defer func() { bulkScanDir = original }()
		viaFallback := PageFingerprint(ctx, cfg)

		Expect(viaBulk).To(Equal(viaFallback))
		Expect(viaBulk.Count).To(Equal(2))
	})

	It("returns the zero fingerprint for a cancelled context", func() {
		root := GinkgoT().TempDir()
		pages := filepath.Join(root, "T")
		Expect(os.MkdirAll(pages, 0o750)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(pages, "a.md"), []byte("one"), 0o600)).To(Succeed())
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		Expect(
			PageFingerprint(cancelled, Config{VaultPath: root, TasksDir: "T"}),
		).To(Equal(Fingerprint{}))
	})

	It("compares bulk and fallback modtimes as equal instants", func() {
		root := GinkgoT().TempDir()
		pages := filepath.Join(root, "T")
		Expect(os.MkdirAll(pages, 0o750)).To(Succeed())
		mod := time.Unix(1_700_000_000, 250_000_000)
		path := filepath.Join(pages, "a.md")
		Expect(os.WriteFile(path, []byte("one"), 0o600)).To(Succeed())
		Expect(os.Chtimes(path, mod, mod)).To(Succeed())

		bulk, err := bulkScanFingerprintDir(ctx, pages)
		Expect(err).NotTo(HaveOccurred())
		fallback := statFingerprintDir(ctx, pages)
		Expect(pageEntriesOf(bulk)).To(Equal(fallback))
		Expect(pageEntriesOf(bulk)[0].ModTime).To(BeTemporally("==", mod))
	})
})
