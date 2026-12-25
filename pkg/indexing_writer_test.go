// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"sort"

	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

// diskWriter lands the bytes on disk and records the call, standing in for the
// git-rest client. It is deliberately trivial: the subject of these specs is what
// the decorator does AFTER the write, not the transport.
type diskWriter struct {
	root       string
	writes     int
	listGlobs  []string
	listResult []string
}

func (w *diskWriter) WriteFile(_ context.Context, path string, content []byte) error {
	w.writes++
	full := filepath.Join(w.root, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		return err
	}
	return os.WriteFile(full, content, 0o600)
}

func (w *diskWriter) DeleteFile(_ context.Context, path string) error {
	return os.Remove(filepath.Join(w.root, filepath.FromSlash(path)))
}

func (w *diskWriter) ListFiles(_ context.Context, glob string) ([]string, error) {
	w.listGlobs = append(w.listGlobs, glob)
	if w.listResult != nil {
		return w.listResult, nil
	}
	var files []string
	err := filepath.WalkDir(w.root, func(p string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(w.root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		matched, err := filepath.Match(glob, rel)
		if err != nil {
			return err
		}
		if matched {
			files = append(files, rel)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	return files, nil
}

var _ = Describe("IndexingWriter", func() {
	var (
		ctx       context.Context
		vaultPath string
		inner     *diskWriter
		index     *vaultapi.Index
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-indexing-writer-test")
		Expect(err).To(BeNil())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "25 Tasks"), 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())

		writeFile(filepath.Join(vaultPath, "25 Tasks"), "Alpha", taskFrontmatter(
			"status: in_progress",
			"phase: execution",
			"task_identifier: 11111111-1111-1111-1111-111111111111",
		))

		inner = &diskWriter{root: vaultPath}
		index = vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, &testMetrics{reads: map[string]int64{}})
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		Expect(index.Build(ctx, storage.NewPageStorage(storageConfig))).To(Succeed())
	})

	AfterEach(func() {
		Expect(os.RemoveAll(vaultPath)).To(Succeed())
	})

	It("makes a written row readable without a rebuild", func() {
		// The row the index was built from.
		before, found, _ := index.GetTask("11111111-1111-1111-1111-111111111111")
		Expect(found).To(BeTrue())
		Expect(before.Status).To(Equal("in_progress"))

		writer := vaultapi.NewIndexingWriter(inner, index, libtime.NewCurrentDateTime())
		Expect(writer.WriteFile(ctx, "25 Tasks/Alpha.md", []byte(taskFrontmatter(
			"status: completed",
			"phase: execution",
			"task_identifier: 11111111-1111-1111-1111-111111111111",
		)))).To(Succeed())

		// No Build, no Verify, no refresh tick: the write itself must have applied.
		after, found, _ := index.GetTask("11111111-1111-1111-1111-111111111111")
		Expect(found).To(BeTrue())
		Expect(after.Status).To(Equal("completed"))
	})

	It("applies a goal write too", func() {
		writer := vaultapi.NewIndexingWriter(inner, index, libtime.NewCurrentDateTime())
		Expect(writer.WriteFile(ctx, "24 Goals/Goal.md", []byte(
			"---\ngoal_identifier: 22222222-2222-2222-2222-222222222222\nstatus: aborted\n---\n\nBody\n",
		))).To(Succeed())

		goal, found, _ := index.GetGoal("22222222-2222-2222-2222-222222222222")
		Expect(found).To(BeTrue())
		Expect(goal.Status).To(Equal("aborted"))
	})

	It("does not fail the write when the path belongs to no indexed directory", func() {
		writer := vaultapi.NewIndexingWriter(inner, index, libtime.NewCurrentDateTime())
		Expect(
			writer.WriteFile(ctx, "00 Inbox/note.md", []byte("---\nx: 1\n---\n\nBody\n")),
		).To(Succeed())
		Expect(inner.writes).To(Equal(1))
	})

	It("propagates a transport failure and applies nothing", func() {
		writer := vaultapi.NewIndexingWriter(&refusedWriter{}, index, libtime.NewCurrentDateTime())
		Expect(writer.WriteFile(ctx, "25 Tasks/Alpha.md", []byte(taskFrontmatter(
			"status: completed",
			"task_identifier: 11111111-1111-1111-1111-111111111111",
		)))).NotTo(Succeed())

		after, found, _ := index.GetTask("11111111-1111-1111-1111-111111111111")
		Expect(found).To(BeTrue())
		Expect(after.Status).To(Equal("in_progress"))
	})

	It("drops the archive entry when an archived page is deleted", func() {
		archivePath := "25 Tasks/archive/2026/12/01/Beta.md"
		archiveDir := filepath.Join(vaultPath, "25 Tasks", "archive", "2026", "12", "01")
		Expect(os.MkdirAll(archiveDir, 0o700)).To(Succeed())
		writeFile(archiveDir, "Beta", taskFrontmatter(
			"status: completed",
			"task_identifier: 33333333-3333-3333-3333-333333333333",
		))
		Expect(index.Build(ctx, storage.NewPageStorage(storageConfig()))).To(Succeed())
		Expect(index.ArchivedEntries()).To(HaveLen(1))

		writer := vaultapi.NewIndexingWriter(inner, index, libtime.NewCurrentDateTime())
		Expect(writer.DeleteFile(ctx, archivePath)).To(Succeed())

		Expect(index.ArchivedEntries()).To(BeEmpty())
		_, err := os.Stat(filepath.Join(vaultPath, filepath.FromSlash(archivePath)))
		Expect(os.IsNotExist(err)).To(BeTrue())
	})

	It("removes the task row when a live task page is deleted", func() {
		writer := vaultapi.NewIndexingWriter(inner, index, libtime.NewCurrentDateTime())
		Expect(writer.DeleteFile(ctx, "25 Tasks/Alpha.md")).To(Succeed())

		_, found, _ := index.GetTask("11111111-1111-1111-1111-111111111111")
		Expect(found).To(BeFalse())
	})

	It("leaves the index untouched when a path is neither an archive nor a task page", func() {
		Expect(os.MkdirAll(filepath.Join(vaultPath, "00 Inbox"), 0o700)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(vaultPath, "00 Inbox", "note.md"), []byte("---\nx: 1\n---\n"), 0o600,
		)).To(Succeed())
		writer := vaultapi.NewIndexingWriter(inner, index, libtime.NewCurrentDateTime())
		Expect(writer.DeleteFile(ctx, "00 Inbox/note.md")).To(Succeed())

		after, found, _ := index.GetTask("11111111-1111-1111-1111-111111111111")
		Expect(found).To(BeTrue())
		Expect(after.Status).To(Equal("in_progress"))
	})

	It("delegates ListFiles to the inner writer", func() {
		inner.listResult = []string{"25 Tasks/archive/2026/12/01/Beta.md"}
		writer := vaultapi.NewIndexingWriter(inner, index, libtime.NewCurrentDateTime())
		files, err := writer.ListFiles(ctx, "25 Tasks/archive/*/*/*/*.md")
		Expect(err).NotTo(HaveOccurred())
		Expect(files).To(Equal([]string{"25 Tasks/archive/2026/12/01/Beta.md"}))
		Expect(inner.listGlobs).To(Equal([]string{"25 Tasks/archive/*/*/*/*.md"}))
	})
})

func storageConfig() *storage.Config {
	config := storage.DefaultConfig()
	config.TasksDir = "25 Tasks"
	config.GoalsDir = "24 Goals"
	return config
}

type refusedWriter struct{}

func (refusedWriter) WriteFile(context.Context, string, []byte) error {
	return os.ErrPermission
}

func (refusedWriter) DeleteFile(context.Context, string) error {
	return os.ErrPermission
}

func (refusedWriter) ListFiles(context.Context, string) ([]string, error) {
	return nil, os.ErrPermission
}
