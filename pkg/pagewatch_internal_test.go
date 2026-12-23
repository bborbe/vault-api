// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("scanPageDir fallback", func() {
	It(
		"falls back to ReadDir and stat with the same state and fingerprint when the bulk scan fails",
		func() {
			ctx := context.Background()
			root := GinkgoT().TempDir()
			tasks := filepath.Join(root, "T")
			Expect(os.MkdirAll(tasks, 0o750)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(tasks, "a.md"), []byte("one"), 0o600)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(tasks, "b.md"), []byte("two"), 0o600)).To(Succeed())
			Expect(
				os.WriteFile(filepath.Join(tasks, "notes.txt"), []byte("x"), 0o600),
			).To(Succeed())
			Expect(os.MkdirAll(filepath.Join(tasks, "sub"), 0o700)).To(Succeed())
			cfg := Config{VaultPath: root, TasksDir: "T"}

			state, fp, err := ScanPageStateAndFingerprint(ctx, cfg)
			Expect(err).NotTo(HaveOccurred())
			Expect(state).To(HaveLen(2))
			Expect(fp.Count).To(Equal(2))
			Expect(fp).To(Equal(PageFingerprint(ctx, cfg)))

			original := bulkScanDir
			bulkScanDir = func(context.Context, string) ([]fingerprintEntry, error) {
				return nil, errors.New("forced fallback")
			}
			defer func() { bulkScanDir = original }()
			fallbackState, fallbackFP, err := ScanPageStateAndFingerprint(ctx, cfg)
			Expect(err).NotTo(HaveOccurred())
			Expect(fallbackState).To(Equal(state))
			Expect(fallbackFP).To(Equal(fp))
		},
	)

	It("tolerates a missing directory on the fallback path", func() {
		ctx := context.Background()
		root := GinkgoT().TempDir()
		original := bulkScanDir
		bulkScanDir = func(context.Context, string) ([]fingerprintEntry, error) {
			return nil, errors.New("forced fallback")
		}
		defer func() { bulkScanDir = original }()
		state, fp, err := ScanPageStateAndFingerprint(
			ctx,
			Config{VaultPath: root, TasksDir: "missing"},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(state).To(BeEmpty())
		Expect(fp).To(Equal(Fingerprint{}))
	})

	It("returns the context error when the walk's context is already cancelled", func() {
		root := GinkgoT().TempDir()
		tasks := filepath.Join(root, "T")
		Expect(os.MkdirAll(tasks, 0o750)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(tasks, "a.md"), []byte("one"), 0o600)).To(Succeed())
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()

		state, fp, err := ScanPageStateAndFingerprint(
			cancelled,
			Config{VaultPath: root, TasksDir: "T"},
		)
		Expect(err).To(MatchError(context.Canceled))
		Expect(state).To(BeNil())
		Expect(fp).To(Equal(Fingerprint{}))
	})
})

var _ = Describe("ScanPageStateHint", func() {
	It("builds the same state as ScanPageState with a capacity hint", func() {
		ctx := context.Background()
		root := GinkgoT().TempDir()
		Expect(os.MkdirAll(filepath.Join(root, "T"), 0o750)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(root, "G"), 0o750)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(root, "T", "a.md"), []byte("one"), 0o600)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(root, "G", "g.md"), []byte("two"), 0o600)).To(Succeed())
		cfg := Config{VaultPath: root, TasksDir: "T", GoalsDir: "G"}

		state, err := ScanPageState(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		hinted, err := ScanPageStateHint(ctx, cfg, len(state))
		Expect(err).NotTo(HaveOccurred())
		Expect(hinted).To(Equal(state))
	})
})

var _ = Describe("pageStatePathPrefix", func() {
	It("matches filepath.Join for ordinary, cleaned and root directories", func() {
		cases := []string{".", "T", "T/", "./T", "/", "a/b"}
		for _, dir := range cases {
			Expect(pageStatePathPrefix(dir)+"x.md").To(
				Equal(filepath.Join(dir, "x.md")),
				"dir %q",
				dir,
			)
		}
	})
})
