// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	"errors"

	lib "github.com/bborbe/agent"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

const probeIdentifier = "11111111-1111-1111-1111-111111111111"

// fakeDiffer stands in for git: the emitter's job is deciding what to publish,
// and the real diff-tree behaviour is covered by the GitDiffer specs.
type fakeDiffer struct {
	changes []vaultapi.Change
	diffErr error

	readAtContent []byte
	readAtErr     error
	// readAtByHead answers per commit when set, so a spec can give the old and the
	// new side of one modified file different bytes.
	readAtByHead map[string][]byte
	// readAtErrByHead fails one commit's reads only, so a spec can pin the old
	// side's read failure without also failing the new side.
	readAtErrByHead map[string]error
	// readAtByHeadPath answers per commit and path, for batches of several files.
	readAtByHeadPath map[string][]byte
	readAtHead       string
	readAtPath       string

	diffCalls int
}

func (f *fakeDiffer) Diff(_ context.Context, _ string, _ string) ([]vaultapi.Change, error) {
	f.diffCalls++
	return f.changes, f.diffErr
}

func (f *fakeDiffer) ReadAt(_ context.Context, head string, path string) ([]byte, error) {
	f.readAtHead = head
	f.readAtPath = path
	if err, ok := f.readAtErrByHead[head]; ok {
		return nil, err
	}
	if content, ok := f.readAtByHeadPath[head+":"+path]; ok {
		return content, f.readAtErr
	}
	if content, ok := f.readAtByHead[head]; ok {
		return content, f.readAtErr
	}
	return f.readAtContent, f.readAtErr
}

// Exists is unused by the emitter, which is handed a baseline the caller has
// already validated; it is here only to satisfy vaultapi.Differ.
func (f *fakeDiffer) Exists(_ context.Context, _ string) (bool, error) {
	return true, nil
}

// fakePublisher records every publish so the specs can assert counts, which is
// what makes a never-publishing build fail them.
type fakePublisher struct {
	changed    []lib.Task
	deleted    []lib.TaskIdentifier
	order      []string
	changedErr error
	deletedErr error
}

func (f *fakePublisher) PublishChanged(_ context.Context, task lib.Task) error {
	f.changed = append(f.changed, task)
	f.order = append(f.order, "changed")
	return f.changedErr
}

func (f *fakePublisher) PublishDeleted(_ context.Context, id lib.TaskIdentifier) error {
	f.deleted = append(f.deleted, id)
	f.order = append(f.order, "deleted")
	return f.deletedErr
}

var _ = Describe("Emitter", func() {
	var (
		ctx       context.Context
		differ    *fakeDiffer
		publisher *fakePublisher
		emitter   vaultapi.Emitter
	)

	taskFile := "---\ntask_identifier: " + probeIdentifier + "\nstatus: hold\n---\n# Body\n"

	BeforeEach(func() {
		ctx = context.Background()
		differ = &fakeDiffer{}
		publisher = &fakePublisher{}
		emitter = vaultapi.NewEmitter(vaultapi.Config{
			VaultPath: "/vault",
			VaultName: "private-personal",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, differ, publisher)
	})

	Describe("Emit", func() {
		It("publishes exactly one changed event for one changed task file", func() {
			differ.changes = []vaultapi.Change{
				{Path: "25 Tasks/Probe Task.md", Status: vaultapi.ChangeModified},
			}
			differ.readAtContent = []byte(taskFile)

			Expect(emitter.Emit(ctx, "aaaaaaa1", "bbbbbbb2")).To(Succeed())

			Expect(publisher.changed).To(HaveLen(1))
			Expect(
				publisher.changed[0].TaskIdentifier,
			).To(Equal(lib.TaskIdentifier(probeIdentifier)))
			Expect(publisher.changed[0].Vault).To(Equal("private-personal"))
			Expect(string(publisher.changed[0].Content)).To(Equal("# Body\n"))
			Expect(publisher.deleted).To(BeEmpty())
		})

		It("reads the new bytes at the diffed commit, not the working tree", func() {
			differ.changes = []vaultapi.Change{
				{Path: "25 Tasks/Probe Task.md", Status: vaultapi.ChangeAdded},
			}
			differ.readAtContent = []byte(taskFile)

			Expect(emitter.Emit(ctx, "aaaaaaa1", "bbbbbbb2")).To(Succeed())

			Expect(differ.readAtHead).To(Equal("bbbbbbb2"))
			Expect(differ.readAtPath).To(Equal("25 Tasks/Probe Task.md"))
		})

		It("publishes nothing when the two heads are identical", func() {
			Expect(emitter.Emit(ctx, "aaaaaaa1", "aaaaaaa1")).To(Succeed())

			Expect(differ.diffCalls).To(Equal(0))
			Expect(publisher.changed).To(BeEmpty())
			Expect(publisher.deleted).To(BeEmpty())
		})

		It("publishes no task event when only a goals file changed", func() {
			differ.changes = []vaultapi.Change{
				{Path: "24 Goals/Some Goal.md", Status: vaultapi.ChangeModified},
			}

			Expect(emitter.Emit(ctx, "aaaaaaa1", "bbbbbbb2")).To(Succeed())

			Expect(publisher.changed).To(BeEmpty())
			Expect(publisher.deleted).To(BeEmpty())
		})

		It("publishes a tombstone keyed by the identifier read from the old commit", func() {
			differ.changes = []vaultapi.Change{
				{Path: "25 Tasks/Probe Task.md", Status: vaultapi.ChangeDeleted},
			}
			differ.readAtContent = []byte(taskFile)

			Expect(emitter.Emit(ctx, "aaaaaaa1", "bbbbbbb2")).To(Succeed())

			Expect(differ.readAtHead).To(Equal("aaaaaaa1"))
			Expect(differ.readAtPath).To(Equal("25 Tasks/Probe Task.md"))
			Expect(publisher.deleted).To(Equal([]lib.TaskIdentifier{probeIdentifier}))
			Expect(publisher.changed).To(BeEmpty())
		})

		It("publishes tombstones before upserts so a rename cannot remove the task", func() {
			// A rename arrives as add(new) + delete(old) sharing one identifier.
			// Upsert-then-tombstone would drop the task from a compacted view.
			differ.changes = []vaultapi.Change{
				{Path: "25 Tasks/New Name.md", Status: vaultapi.ChangeAdded},
				{Path: "25 Tasks/Old Name.md", Status: vaultapi.ChangeDeleted},
			}
			differ.readAtContent = []byte(taskFile)

			Expect(emitter.Emit(ctx, "aaaaaaa1", "bbbbbbb2")).To(Succeed())

			Expect(publisher.order).To(Equal([]string{"deleted", "changed"}))
		})

		It("skips a file whose frontmatter does not parse without failing the batch", func() {
			differ.changes = []vaultapi.Change{
				{Path: "25 Tasks/Broken.md", Status: vaultapi.ChangeModified},
			}
			differ.readAtContent = []byte("no frontmatter here")

			Expect(emitter.Emit(ctx, "aaaaaaa1", "bbbbbbb2")).To(Succeed())
			Expect(publisher.changed).To(BeEmpty())
		})

		It("returns a read error so the caller retries instead of dropping the event", func() {
			differ.changes = []vaultapi.Change{
				{Path: "25 Tasks/Probe Task.md", Status: vaultapi.ChangeModified},
			}
			differ.readAtErr = errors.New("object missing")

			Expect(emitter.Emit(ctx, "aaaaaaa1", "bbbbbbb2")).NotTo(Succeed())
			Expect(publisher.changed).To(BeEmpty())
		})

		It("returns the publish error so the caller keeps its baseline unadvanced", func() {
			differ.changes = []vaultapi.Change{
				{Path: "25 Tasks/Probe Task.md", Status: vaultapi.ChangeModified},
			}
			differ.readAtContent = []byte(taskFile)
			publisher.changedErr = errors.New("kafka unavailable")

			Expect(emitter.Emit(ctx, "aaaaaaa1", "bbbbbbb2")).NotTo(Succeed())
		})

		It("returns a tombstone publish error instead of swallowing it", func() {
			differ.changes = []vaultapi.Change{
				{Path: "25 Tasks/Probe Task.md", Status: vaultapi.ChangeDeleted},
			}
			differ.readAtContent = []byte(taskFile)
			publisher.deletedErr = errors.New("kafka unavailable")

			Expect(emitter.Emit(ctx, "aaaaaaa1", "bbbbbbb2")).NotTo(Succeed())
		})

		It("stops the batch when the context is cancelled", func() {
			differ.changes = []vaultapi.Change{
				{Path: "25 Tasks/Probe Task.md", Status: vaultapi.ChangeModified},
				{Path: "25 Tasks/Probe Task.md", Status: vaultapi.ChangeModified},
			}
			differ.readAtContent = []byte(taskFile)
			cancelled, cancel := context.WithCancel(ctx)
			cancel()

			Expect(emitter.Emit(cancelled, "aaaaaaa1", "bbbbbbb2")).NotTo(Succeed())
			Expect(publisher.changed).To(BeEmpty())
		})

		It("tombstones the slug key when a file gains a task_identifier", func() {
			// A file first published without an identifier is keyed by its slug.
			// Once it gains one, every later event is keyed by the identifier, so
			// unless the slug key is tombstoned a compacted consumer view keeps the
			// slug entry at whatever state it last had — forever.
			differ.changes = []vaultapi.Change{
				{Path: "25 Tasks/Probe Task.md", Status: vaultapi.ChangeModified},
			}
			differ.readAtByHead = map[string][]byte{
				"aaaaaaa1": []byte("---\nstatus: in_progress\nphase: execution\n---\n# Body\n"),
				"bbbbbbb2": []byte(taskFile),
			}

			Expect(emitter.Emit(ctx, "aaaaaaa1", "bbbbbbb2")).To(Succeed())

			Expect(publisher.deleted).To(Equal([]lib.TaskIdentifier{"probe-task"}))
			Expect(publisher.changed).To(HaveLen(1))
			Expect(
				publisher.changed[0].TaskIdentifier,
			).To(Equal(lib.TaskIdentifier(probeIdentifier)))
			Expect(publisher.order).To(Equal([]string{"deleted", "changed"}))
		})

		It("tombstones the old identifier when a task is re-addressed", func() {
			differ.changes = []vaultapi.Change{
				{Path: "25 Tasks/Probe Task.md", Status: vaultapi.ChangeModified},
			}
			differ.readAtByHead = map[string][]byte{
				"aaaaaaa1": []byte(
					"---\ntask_identifier: old-identifier\nstatus: hold\n---\n# Body\n",
				),
				"bbbbbbb2": []byte(taskFile),
			}

			Expect(emitter.Emit(ctx, "aaaaaaa1", "bbbbbbb2")).To(Succeed())

			Expect(publisher.deleted).To(Equal([]lib.TaskIdentifier{"old-identifier"}))
			Expect(publisher.changed).To(HaveLen(1))
			Expect(
				publisher.changed[0].TaskIdentifier,
			).To(Equal(lib.TaskIdentifier(probeIdentifier)))
			Expect(publisher.order).To(Equal([]string{"deleted", "changed"}))
		})

		It("publishes no tombstone when a modified file keeps its identifier", func() {
			differ.changes = []vaultapi.Change{
				{Path: "25 Tasks/Probe Task.md", Status: vaultapi.ChangeModified},
			}
			differ.readAtByHead = map[string][]byte{
				"aaaaaaa1": []byte(
					"---\ntask_identifier: " + probeIdentifier + "\nstatus: in_progress\n---\n# Body\n",
				),
				"bbbbbbb2": []byte(taskFile),
			}

			Expect(emitter.Emit(ctx, "aaaaaaa1", "bbbbbbb2")).To(Succeed())

			Expect(publisher.deleted).To(BeEmpty())
			Expect(publisher.changed).To(HaveLen(1))
		})

		It("still upserts when the old side does not parse", func() {
			differ.changes = []vaultapi.Change{
				{Path: "25 Tasks/Probe Task.md", Status: vaultapi.ChangeModified},
			}
			differ.readAtByHead = map[string][]byte{
				"aaaaaaa1": []byte("no frontmatter here"),
				"bbbbbbb2": []byte(taskFile),
			}

			Expect(emitter.Emit(ctx, "aaaaaaa1", "bbbbbbb2")).To(Succeed())

			Expect(publisher.changed).To(HaveLen(1))
		})

		It("publishes every tombstone before any upsert when two files swap identifiers", func() {
			// A: x -> y, B: y -> x. Interleaving per file would tombstone y after
			// A's upsert of y and drop A from a compacted view.
			differ.changes = []vaultapi.Change{
				{Path: "25 Tasks/A.md", Status: vaultapi.ChangeModified},
				{Path: "25 Tasks/B.md", Status: vaultapi.ChangeModified},
			}
			differ.readAtByHeadPath = map[string][]byte{
				"aaaaaaa1:25 Tasks/A.md": []byte("---\ntask_identifier: x\n---\n"),
				"bbbbbbb2:25 Tasks/A.md": []byte("---\ntask_identifier: y\n---\n"),
				"aaaaaaa1:25 Tasks/B.md": []byte("---\ntask_identifier: y\n---\n"),
				"bbbbbbb2:25 Tasks/B.md": []byte("---\ntask_identifier: x\n---\n"),
			}

			Expect(emitter.Emit(ctx, "aaaaaaa1", "bbbbbbb2")).To(Succeed())

			Expect(publisher.order).To(Equal([]string{"deleted", "deleted", "changed", "changed"}))
			Expect(
				publisher.deleted,
			).To(ConsistOf(lib.TaskIdentifier("x"), lib.TaskIdentifier("y")))
			Expect(publisher.changed).To(HaveLen(2))
		})

		It("returns an old-side read error so the tombstone is retried, not skipped", func() {
			differ.changes = []vaultapi.Change{
				{Path: "25 Tasks/Probe Task.md", Status: vaultapi.ChangeModified},
			}
			differ.readAtContent = []byte(taskFile)
			differ.readAtErrByHead = map[string]error{"aaaaaaa1": errors.New("object missing")}

			Expect(emitter.Emit(ctx, "aaaaaaa1", "bbbbbbb2")).NotTo(Succeed())
			Expect(publisher.changed).To(BeEmpty())
			Expect(publisher.deleted).To(BeEmpty())
		})

		It("returns the old-key tombstone publish error", func() {
			differ.changes = []vaultapi.Change{
				{Path: "25 Tasks/Probe Task.md", Status: vaultapi.ChangeModified},
			}
			differ.readAtByHead = map[string][]byte{
				"aaaaaaa1": []byte("---\nstatus: hold\n---\n# Body\n"),
				"bbbbbbb2": []byte(taskFile),
			}
			publisher.deletedErr = errors.New("kafka unavailable")

			Expect(emitter.Emit(ctx, "aaaaaaa1", "bbbbbbb2")).NotTo(Succeed())
			Expect(publisher.changed).To(BeEmpty())
		})

		It("falls back to the path slug when the file carries no task_identifier", func() {
			differ.changes = []vaultapi.Change{
				{Path: "25 Tasks/Probe Task.md", Status: vaultapi.ChangeAdded},
			}
			differ.readAtContent = []byte("---\nstatus: hold\n---\n# Body\n")

			Expect(emitter.Emit(ctx, "aaaaaaa1", "bbbbbbb2")).To(Succeed())

			Expect(publisher.changed).To(HaveLen(1))
			Expect(publisher.changed[0].TaskIdentifier).To(Equal(lib.TaskIdentifier("probe-task")))
		})
	})

	Describe("Emit on archive moves", func() {
		const (
			livePath    = "25 Tasks/Probe Task.md"
			archivePath = "25 Tasks/archive/2026/12/15/Probe Task.md"
			oldHead     = "aaaaaaa1"
			newHead     = "bbbbbbb2"
		)
		finished := "---\ntask_identifier: " + probeIdentifier +
			"\nstatus: completed\n---\n# Probe\n"
		editedArchive := "---\ntask_identifier: " + probeIdentifier +
			"\nstatus: completed\n---\n# Probe edited\n"
		otherIdentifier := "---\ntask_identifier: 22222222-2222-2222-2222-222222222222" +
			"\nstatus: completed\n---\n# Probe\n"
		reopened := "---\ntask_identifier: " + probeIdentifier +
			"\nstatus: in_progress\n---\n# Reopened\n"

		It("publishes no event for a page moved into the archive in one commit", func() {
			differ.changes = []vaultapi.Change{
				{Path: livePath, Status: vaultapi.ChangeDeleted},
				{Path: archivePath, Status: vaultapi.ChangeAdded},
			}
			differ.readAtByHeadPath = map[string][]byte{
				oldHead + ":" + livePath:    []byte(finished),
				newHead + ":" + archivePath: []byte(finished),
			}

			Expect(emitter.Emit(ctx, oldHead, newHead)).To(Succeed())

			Expect(publisher.changed).To(BeEmpty())
			Expect(publisher.deleted).To(BeEmpty())
		})

		It("publishes no event when the page is moved and changed at once", func() {
			differ.changes = []vaultapi.Change{
				{Path: livePath, Status: vaultapi.ChangeDeleted},
				{Path: archivePath, Status: vaultapi.ChangeAdded},
			}
			differ.readAtByHeadPath = map[string][]byte{
				oldHead + ":" + livePath:    []byte(finished),
				newHead + ":" + archivePath: []byte(editedArchive),
			}

			Expect(emitter.Emit(ctx, oldHead, newHead)).To(Succeed())

			Expect(publisher.changed).To(BeEmpty())
			Expect(publisher.deleted).To(BeEmpty())
		})

		It("publishes only the old tombstone when the moved page carries a new identifier", func() {
			differ.changes = []vaultapi.Change{
				{Path: livePath, Status: vaultapi.ChangeDeleted},
				{Path: archivePath, Status: vaultapi.ChangeAdded},
			}
			differ.readAtByHeadPath = map[string][]byte{
				oldHead + ":" + livePath:    []byte(finished),
				newHead + ":" + archivePath: []byte(otherIdentifier),
			}

			Expect(emitter.Emit(ctx, oldHead, newHead)).To(Succeed())

			Expect(publisher.changed).To(BeEmpty())
			Expect(publisher.deleted).To(Equal([]lib.TaskIdentifier{
				lib.TaskIdentifier(probeIdentifier),
			}))
		})

		It("publishes nothing for the archive add of a move split over two diffs", func() {
			differ.changes = []vaultapi.Change{
				{Path: archivePath, Status: vaultapi.ChangeAdded},
			}
			differ.readAtByHeadPath = map[string][]byte{
				newHead + ":" + archivePath: []byte(finished),
			}

			Expect(emitter.Emit(ctx, oldHead, newHead)).To(Succeed())

			Expect(publisher.changed).To(BeEmpty())
			Expect(publisher.deleted).To(BeEmpty())
		})

		It(
			"publishes one tombstone for the later live delete of a move split over two diffs",
			func() {
				differ.changes = []vaultapi.Change{
					{Path: livePath, Status: vaultapi.ChangeDeleted},
				}
				differ.readAtByHeadPath = map[string][]byte{
					oldHead + ":" + livePath: []byte(finished),
				}

				Expect(emitter.Emit(ctx, oldHead, newHead)).To(Succeed())

				Expect(publisher.changed).To(BeEmpty())
				Expect(publisher.deleted).To(Equal([]lib.TaskIdentifier{
					lib.TaskIdentifier(probeIdentifier),
				}))
			},
		)

		It(
			"publishes exactly one upsert for a page moved back from the archive to the live folder",
			func() {
				differ.changes = []vaultapi.Change{
					{Path: archivePath, Status: vaultapi.ChangeDeleted},
					{Path: livePath, Status: vaultapi.ChangeAdded},
				}
				differ.readAtByHeadPath = map[string][]byte{
					oldHead + ":" + archivePath: []byte(finished),
					newHead + ":" + livePath:    []byte(reopened),
				}

				Expect(emitter.Emit(ctx, oldHead, newHead)).To(Succeed())

				Expect(publisher.deleted).To(BeEmpty())
				Expect(publisher.changed).To(HaveLen(1))
				Expect(
					publisher.changed[0].TaskIdentifier,
				).To(Equal(lib.TaskIdentifier(probeIdentifier)))
				Expect(string(publisher.changed[0].Content)).To(Equal("# Reopened\n"))
			},
		)

		It("publishes nothing for the archive delete of a move back split over two diffs", func() {
			differ.changes = []vaultapi.Change{
				{Path: archivePath, Status: vaultapi.ChangeDeleted},
			}
			differ.readAtByHeadPath = map[string][]byte{
				oldHead + ":" + archivePath: []byte(finished),
			}

			Expect(emitter.Emit(ctx, oldHead, newHead)).To(Succeed())

			Expect(publisher.changed).To(BeEmpty())
			Expect(publisher.deleted).To(BeEmpty())
		})

		It(
			"publishes exactly one upsert for the live add of a move back split over two diffs",
			func() {
				differ.changes = []vaultapi.Change{
					{Path: livePath, Status: vaultapi.ChangeAdded},
				}
				differ.readAtByHeadPath = map[string][]byte{
					newHead + ":" + livePath: []byte(reopened),
				}

				Expect(emitter.Emit(ctx, oldHead, newHead)).To(Succeed())

				Expect(publisher.deleted).To(BeEmpty())
				Expect(publisher.changed).To(HaveLen(1))
				Expect(
					publisher.changed[0].TaskIdentifier,
				).To(Equal(lib.TaskIdentifier(probeIdentifier)))
			},
		)

		It("publishes nothing for changes confined to the archive folder", func() {
			differ.changes = []vaultapi.Change{
				{Path: archivePath, Status: vaultapi.ChangeModified},
				{Path: archivePath, Status: vaultapi.ChangeDeleted},
				{Path: archivePath, Status: vaultapi.ChangeAdded},
			}
			differ.readAtContent = []byte(finished)

			Expect(emitter.Emit(ctx, oldHead, newHead)).To(Succeed())

			Expect(publisher.changed).To(BeEmpty())
			Expect(publisher.deleted).To(BeEmpty())
		})

		It(
			"publishes the live upsert but no tombstone when a page is moved into the archive and recreated live",
			func() {
				differ.changes = []vaultapi.Change{
					{Path: livePath, Status: vaultapi.ChangeDeleted},
					{Path: archivePath, Status: vaultapi.ChangeAdded},
					{Path: livePath, Status: vaultapi.ChangeAdded},
				}
				differ.readAtByHeadPath = map[string][]byte{
					oldHead + ":" + livePath:    []byte(finished),
					newHead + ":" + archivePath: []byte(finished),
					newHead + ":" + livePath:    []byte(reopened),
				}

				Expect(emitter.Emit(ctx, oldHead, newHead)).To(Succeed())

				Expect(publisher.deleted).To(BeEmpty())
				Expect(publisher.changed).To(HaveLen(1))
				Expect(string(publisher.changed[0].Content)).To(Equal("# Reopened\n"))
			},
		)

		It("keeps the tombstone when the added archive page does not parse", func() {
			differ.changes = []vaultapi.Change{
				{Path: livePath, Status: vaultapi.ChangeDeleted},
				{Path: archivePath, Status: vaultapi.ChangeAdded},
			}
			differ.readAtByHeadPath = map[string][]byte{
				oldHead + ":" + livePath:    []byte(finished),
				newHead + ":" + archivePath: []byte("not frontmatter at all"),
			}

			Expect(emitter.Emit(ctx, oldHead, newHead)).To(Succeed())

			Expect(publisher.changed).To(BeEmpty())
			Expect(publisher.deleted).To(Equal([]lib.TaskIdentifier{
				lib.TaskIdentifier(probeIdentifier),
			}))
		})

		It(
			"still publishes one tombstone for a deleted live page with no archive copy in the diff",
			func() {
				differ.changes = []vaultapi.Change{
					{Path: livePath, Status: vaultapi.ChangeDeleted},
				}
				differ.readAtByHeadPath = map[string][]byte{
					oldHead + ":" + livePath: []byte(finished),
				}

				Expect(emitter.Emit(ctx, oldHead, newHead)).To(Succeed())

				Expect(publisher.changed).To(BeEmpty())
				Expect(publisher.deleted).To(Equal([]lib.TaskIdentifier{
					lib.TaskIdentifier(probeIdentifier),
				}))
			},
		)

		It("publishes nothing for a nested path that is neither live nor archive", func() {
			differ.changes = []vaultapi.Change{
				{Path: "25 Tasks/sub/Probe Task.md", Status: vaultapi.ChangeAdded},
				{Path: "25 Tasks/sub/Probe Task.md", Status: vaultapi.ChangeDeleted},
			}
			differ.readAtContent = []byte(finished)

			Expect(emitter.Emit(ctx, oldHead, newHead)).To(Succeed())

			Expect(publisher.changed).To(BeEmpty())
			Expect(publisher.deleted).To(BeEmpty())
		})

		It("publishes one final upsert when an open page is moved and finished at once", func() {
			open := "---\ntask_identifier: " + probeIdentifier +
				"\nstatus: in_progress\n---\n# Open\n"
			differ.changes = []vaultapi.Change{
				{Path: livePath, Status: vaultapi.ChangeDeleted},
				{Path: archivePath, Status: vaultapi.ChangeAdded},
			}
			differ.readAtByHeadPath = map[string][]byte{
				oldHead + ":" + livePath:    []byte(open),
				newHead + ":" + archivePath: []byte(finished),
			}

			Expect(emitter.Emit(ctx, oldHead, newHead)).To(Succeed())

			Expect(publisher.deleted).To(BeEmpty())
			Expect(publisher.changed).To(HaveLen(1))
			Expect(publisher.changed[0].TaskIdentifier).
				To(Equal(lib.TaskIdentifier(probeIdentifier)))
			Expect(publisher.changed[0].Frontmatter["status"]).To(Equal("completed"))
		})

		It("publishes nothing when an open page is moved and stays open", func() {
			open := "---\ntask_identifier: " + probeIdentifier +
				"\nstatus: in_progress\n---\n# Open\n"
			openEdited := "---\ntask_identifier: " + probeIdentifier +
				"\nstatus: in_progress\n---\n# Open edited\n"
			differ.changes = []vaultapi.Change{
				{Path: livePath, Status: vaultapi.ChangeDeleted},
				{Path: archivePath, Status: vaultapi.ChangeAdded},
			}
			differ.readAtByHeadPath = map[string][]byte{
				oldHead + ":" + livePath:    []byte(open),
				newHead + ":" + archivePath: []byte(openEdited),
			}

			Expect(emitter.Emit(ctx, oldHead, newHead)).To(Succeed())

			Expect(publisher.changed).To(BeEmpty())
			Expect(publisher.deleted).To(BeEmpty())
		})

		It("fails and publishes nothing when an added archive page cannot be read", func() {
			differ.changes = []vaultapi.Change{
				{Path: livePath, Status: vaultapi.ChangeDeleted},
				{Path: archivePath, Status: vaultapi.ChangeAdded},
			}
			differ.readAtByHeadPath = map[string][]byte{
				oldHead + ":" + livePath: []byte(finished),
			}
			differ.readAtErrByHead = map[string]error{
				newHead: errors.New("object store read failed"),
			}

			Expect(emitter.Emit(ctx, oldHead, newHead)).NotTo(Succeed())

			Expect(publisher.changed).To(BeEmpty())
			Expect(publisher.deleted).To(BeEmpty())
		})
	})
})
