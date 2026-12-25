// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

var _ = Describe("Index snapshot", func() {
	const (
		build     = "v1.2.3+abc"
		taskCount = 30
	)

	var (
		ctx         context.Context
		vaultPath   string
		snapshotDir string
		store       storage.PageStorage
		cfg         vaultapi.Config
	)

	newIndex := func() *vaultapi.Index {
		return vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
	}

	taskPage := func(status string) string {
		return taskFrontmatter("status: "+status, "phase: execution")
	}

	// served is what a reader sees: id, status and path of every task, plus the
	// warning count, so two indexes can be compared as a reader would.
	type servedState struct {
		rows     []string
		warnings int
	}
	served := func(index *vaultapi.Index) servedState {
		items, warnings, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		rows := make([]string, 0, len(items))
		for _, item := range items {
			rows = append(rows, item.ID+"|"+item.Status+"|"+item.Path)
		}
		sort.Strings(rows)
		return servedState{rows: rows, warnings: warnings}
	}

	freshBuild := func() servedState {
		fresh := newIndex()
		Expect(fresh.Build(ctx, store)).To(Succeed())
		return served(fresh)
	}

	// warmIndex builds an index over the committed vault and persists it, the
	// state a running process leaves behind for its next start.
	warmIndex := func() *vaultapi.IndexSnapshot {
		index := newIndex()
		Expect(index.Build(ctx, store)).To(Succeed())
		snap, _, ok := index.ExportSnapshot(build, time.Now())
		Expect(ok).To(BeTrue())
		return snap
	}

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-snapshot")
		Expect(err).To(BeNil())
		snapshotDir, err = os.MkdirTemp("", "vault-api-snapshot-dir")
		Expect(err).To(BeNil())
		tasksDir := filepath.Join(vaultPath, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())
		for n := 0; n < taskCount; n++ {
			writeFile(tasksDir, fmt.Sprintf("Task %02d", n), taskPage("in_progress"))
		}
		initGitRepo(vaultPath)
		commitAll(vaultPath, "seed")

		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		store = storage.NewPageStorage(storageConfig)
		cfg = vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}
	})

	AfterEach(func() {
		Expect(os.RemoveAll(vaultPath)).To(Succeed())
		Expect(os.RemoveAll(snapshotDir)).To(Succeed())
	})

	Context("catch-up after a forced non-empty diff", func() {
		It("serves exactly what a fresh build serves", func() {
			snap := warmIndex()
			tasksDir := filepath.Join(vaultPath, "25 Tasks")

			// One of each change the diff must carry.
			writeFile(tasksDir, "Task Added", taskPage("next"))
			writeFile(tasksDir, "Task 01", taskPage("completed"))
			Expect(os.Remove(filepath.Join(tasksDir, "Task 02.md"))).To(Succeed())
			Expect(os.Rename(
				filepath.Join(tasksDir, "Task 03.md"),
				filepath.Join(tasksDir, "Task 03 Renamed.md"),
			)).To(Succeed())
			writeFile(tasksDir, "Task 04", "---\nstatus: [broken\n---\n")
			commitAll(vaultPath, "five changes")

			warm := newIndex()
			applied, err := warm.WarmStart(ctx, store, snap, build)
			Expect(err).To(BeNil())
			Expect(applied).To(BeNumerically(">=", 5))
			Expect(warm.Built()).To(BeTrue())

			got := served(warm)
			Expect(got).To(Equal(freshBuild()))
			Expect(got.rows).To(ContainElement("task-added|next|25 Tasks/Task Added.md"))
			Expect(got.rows).To(ContainElement("task-01|completed|25 Tasks/Task 01.md"))
			Expect(got.rows).NotTo(ContainElement(HavePrefix("task-02|")))
			Expect(got.rows).NotTo(ContainElement(HavePrefix("task-03|")))
			Expect(got.rows).To(ContainElement(HavePrefix("task-03-renamed|")))
			Expect(got.rows).NotTo(ContainElement(HavePrefix("task-04|")), "broken page excluded")
			Expect(got.warnings).To(Equal(1), "broken page counted once")
			Expect(warm.IndexedHead()).To(Equal(vaultapi.ResolveHead(vaultPath)))
		})
	})

	Context("empty-vault snapshot", func() {
		It("accepts a snapshot with no rows and no changed pages", func() {
			emptyVault, err := os.MkdirTemp("", "vault-api-empty")
			Expect(err).To(BeNil())
			defer func() { Expect(os.RemoveAll(emptyVault)).To(Succeed()) }()
			Expect(os.MkdirAll(filepath.Join(emptyVault, "25 Tasks"), 0o700)).To(Succeed())
			Expect(os.MkdirAll(filepath.Join(emptyVault, "24 Goals"), 0o700)).To(Succeed())
			Expect(os.WriteFile(
				filepath.Join(emptyVault, "README.md"), []byte("empty\n"), 0o600,
			)).To(Succeed())
			initGitRepo(emptyVault)
			commitAll(emptyVault, "seed empty vault")

			emptyCfg := vaultapi.Config{
				VaultPath: emptyVault,
				VaultName: "empty",
				TasksDir:  "25 Tasks",
				GoalsDir:  "24 Goals",
			}
			storageConfig := storage.DefaultConfig()
			storageConfig.TasksDir = "25 Tasks"
			storageConfig.GoalsDir = "24 Goals"
			emptyStore := storage.NewPageStorage(storageConfig)
			snap := &vaultapi.IndexSnapshot{
				Header: vaultapi.IndexSnapshotHeader{
					Layout:      vaultapi.SnapshotLayout(),
					Build:       build,
					VaultName:   emptyCfg.VaultName,
					VaultPath:   emptyCfg.VaultPath,
					TasksDir:    emptyCfg.TasksDir,
					GoalsDir:    emptyCfg.GoalsDir,
					TopicsDir:   emptyCfg.TopicsDir,
					IndexedHead: vaultapi.ResolveHead(emptyVault),
					SavedAt:     time.Now(),
				},
				Body: vaultapi.IndexSnapshotBody{ArchiveState: vaultapi.ArchiveReady},
			}
			index := vaultapi.NewIndex(emptyCfg, vaultapi.NewNoopMetrics())
			applied, err := index.WarmStart(ctx, emptyStore, snap, build)
			Expect(err).To(BeNil())
			Expect(applied).To(Equal(0))
			Expect(index.Built()).To(BeTrue())
		})

		It("accepts an empty snapshot when the page dirs hold only .gitkeep placeholders", func() {
			placeholderVault, err := os.MkdirTemp("", "vault-api-empty-gitkeep")
			Expect(err).To(BeNil())
			defer func() { Expect(os.RemoveAll(placeholderVault)).To(Succeed()) }()
			Expect(os.MkdirAll(filepath.Join(placeholderVault, "25 Tasks"), 0o700)).To(Succeed())
			Expect(os.MkdirAll(filepath.Join(placeholderVault, "24 Goals"), 0o700)).To(Succeed())
			Expect(os.WriteFile(
				filepath.Join(placeholderVault, "25 Tasks", ".gitkeep"), nil, 0o600,
			)).To(Succeed())
			Expect(os.WriteFile(
				filepath.Join(placeholderVault, "24 Goals", ".gitkeep"), nil, 0o600,
			)).To(Succeed())
			initGitRepo(placeholderVault)
			commitAll(placeholderVault, "seed placeholder vault")

			placeholderCfg := vaultapi.Config{
				VaultPath: placeholderVault,
				VaultName: "placeholder",
				TasksDir:  "25 Tasks",
				GoalsDir:  "24 Goals",
			}
			storageConfig := storage.DefaultConfig()
			storageConfig.TasksDir = "25 Tasks"
			storageConfig.GoalsDir = "24 Goals"
			placeholderStore := storage.NewPageStorage(storageConfig)
			snap := &vaultapi.IndexSnapshot{
				Header: vaultapi.IndexSnapshotHeader{
					Layout:      vaultapi.SnapshotLayout(),
					Build:       build,
					VaultName:   placeholderCfg.VaultName,
					VaultPath:   placeholderCfg.VaultPath,
					TasksDir:    placeholderCfg.TasksDir,
					GoalsDir:    placeholderCfg.GoalsDir,
					TopicsDir:   placeholderCfg.TopicsDir,
					IndexedHead: vaultapi.ResolveHead(placeholderVault),
					SavedAt:     time.Now(),
				},
				Body: vaultapi.IndexSnapshotBody{ArchiveState: vaultapi.ArchiveReady},
			}
			index := vaultapi.NewIndex(placeholderCfg, vaultapi.NewNoopMetrics())
			applied, err := index.WarmStart(ctx, placeholderStore, snap, build)
			Expect(err).To(BeNil())
			Expect(applied).To(Equal(0))
			Expect(index.Built()).To(BeTrue())
		})

		It("rejects an empty snapshot for a vault whose pages exist at that commit", func() {
			snap := &vaultapi.IndexSnapshot{
				Header: vaultapi.IndexSnapshotHeader{
					Layout:      vaultapi.SnapshotLayout(),
					Build:       build,
					VaultName:   cfg.VaultName,
					VaultPath:   cfg.VaultPath,
					TasksDir:    cfg.TasksDir,
					GoalsDir:    cfg.GoalsDir,
					TopicsDir:   cfg.TopicsDir,
					IndexedHead: vaultapi.ResolveHead(vaultPath),
					SavedAt:     time.Now(),
				},
				Body: vaultapi.IndexSnapshotBody{ArchiveState: vaultapi.ArchiveReady},
			}
			index := newIndex()
			_, err := index.WarmStart(ctx, store, snap, build)
			Expect(err).NotTo(BeNil())
			Expect(vaultapi.IsSnapshotRejected(err)).To(BeTrue())
		})
	})

	Context("fail-closed", func() {
		// poison adds a row that exists in no vault: if the snapshot were served,
		// it would show; after the full build every rejection must run, it cannot.
		poison := func(snap *vaultapi.IndexSnapshot) {
			snap.Body.Tasks = append(snap.Body.Tasks, vaultapi.TaskItem{
				ID: "poison", Title: "Poison", Path: "25 Tasks/Poison.md", Status: "next",
			})
		}

		expectFullBuild := func(snap *vaultapi.IndexSnapshot) {
			snapshots := vaultapi.NewFileIndexSnapshotStore(snapshotDir, cfg.VaultName)
			Expect(snapshots.Save(ctx, snap)).To(Succeed())

			index := newIndex()
			Expect(vaultapi.WarmOrBuild(ctx, index, store, snapshots, build)).To(Succeed())

			Expect(served(index)).To(Equal(freshBuild()))
			Expect(served(index).rows).NotTo(ContainElement(HavePrefix("poison|")))
			files, err := filepath.Glob(filepath.Join(snapshotDir, "*.gob"))
			Expect(err).To(BeNil())
			Expect(files).To(BeEmpty(), "a rejected snapshot is removed")
		}

		It("(a) rejects a snapshot whose commit is gone", func() {
			snap := warmIndex()
			poison(snap)
			snap.Header.IndexedHead = "0123456789abcdef0123456789abcdef01234567"
			expectFullBuild(snap)
		})

		It("(b) rejects a snapshot written in another row layout", func() {
			snap := warmIndex()
			poison(snap)
			snap.Header.Layout = "0000000000000000"
			expectFullBuild(snap)
		})

		It("(b) rejects a snapshot from before layouts were recorded", func() {
			snap := warmIndex()
			poison(snap)
			snap.Header.Layout = ""
			expectFullBuild(snap)
		})

		It("(b) rejects a snapshot that names no build", func() {
			snap := warmIndex()
			poison(snap)
			snap.Header.Build = ""
			expectFullBuild(snap)
		})

		It("(c) rejects a truncated snapshot file", func() {
			snap := warmIndex()
			poison(snap)
			snapshots := vaultapi.NewFileIndexSnapshotStore(snapshotDir, cfg.VaultName)
			Expect(snapshots.Save(ctx, snap)).To(Succeed())
			files, err := filepath.Glob(filepath.Join(snapshotDir, "*.gob"))
			Expect(err).To(BeNil())
			Expect(files).To(HaveLen(1))
			info, err := os.Stat(files[0])
			Expect(err).To(BeNil())
			Expect(os.Truncate(files[0], info.Size()/2)).To(Succeed())

			index := newIndex()
			Expect(vaultapi.WarmOrBuild(ctx, index, store, snapshots, build)).To(Succeed())
			Expect(served(index)).To(Equal(freshBuild()))
			_, err = os.Stat(files[0])
			Expect(os.IsNotExist(err)).To(BeTrue(), "a corrupt snapshot is removed")
		})

		It("(d) rejects a snapshot written for another vault configuration", func() {
			snap := warmIndex()
			poison(snap)
			snap.Header.TasksDir = "Tasks"
			expectFullBuild(snap)
		})

		It("(e) rejects a catch-up over the cap", func() {
			snap := warmIndex()
			poison(snap)
			tasksDir := filepath.Join(vaultPath, "25 Tasks")
			for n := 0; n < 7; n++ { // 7 of 30 > 20%
				writeFile(tasksDir, fmt.Sprintf("Task %02d", n), taskPage("completed"))
			}
			commitAll(vaultPath, "too many changes")
			expectFullBuild(snap)
		})

		It("(f) rejects a snapshot whose restored page escapes the vault", func() {
			// The escaped page must exist and parse: only then does the guard
			// discriminate — an unguarded warm start would index it, and the served
			// set would differ from a fresh build's.
			escapeDir := filepath.Base(vaultPath) + "-escape"
			escapePath := filepath.Join(vaultPath, "..", escapeDir)
			Expect(os.MkdirAll(escapePath, 0o700)).To(Succeed())
			defer func() { Expect(os.RemoveAll(escapePath)).To(Succeed()) }()
			Expect(os.WriteFile(
				filepath.Join(escapePath, "Escaped.md"),
				[]byte(taskFrontmatter("status: next", "phase: execution")),
				0o600,
			)).To(Succeed())

			for _, page := range []vaultapi.IndexSnapshotPage{
				{Dir: "../" + escapeDir, Name: "Escaped"},
				{Dir: "../../etc", Name: "passwd"},
				{Dir: "25 Tasks", Name: "../../outside"},
				{Dir: "25 Tasks", Name: ""},
			} {
				snap := warmIndex()
				poison(snap)
				snap.Body.RefreshSeen = append(snap.Body.RefreshSeen, page)
				expectFullBuild(snap)
			}
		})
	})

	Context("snapshot written by another build", func() {
		const olderBuild = "v1.2.2+def"

		var snapshots vaultapi.IndexSnapshotStore

		snapshotFiles := func() []string {
			files, err := filepath.Glob(filepath.Join(snapshotDir, "*.gob"))
			Expect(err).To(BeNil())
			return files
		}

		// outdated marks one row the way older code would have computed it, so the
		// older build's rows are distinguishable from a full build's.
		outdated := func() *vaultapi.IndexSnapshot {
			snap := warmIndex()
			snap.Header.Build = olderBuild
			snap.Body.Tasks[0].Status = "computed-by-older-code"
			return snap
		}

		upgraded := func() *vaultapi.Index {
			Expect(snapshots.Save(ctx, outdated())).To(Succeed())
			index := newIndex()
			Expect(vaultapi.WarmOrBuild(ctx, index, store, snapshots, build)).To(Succeed())
			return index
		}

		BeforeEach(func() {
			snapshots = vaultapi.NewFileIndexSnapshotStore(snapshotDir, cfg.VaultName)
		})

		It("serves its rows at once and keeps the file", func() {
			index := upgraded()

			Expect(index.Built()).To(BeTrue())
			Expect(index.StaleBuild()).To(Equal(olderBuild))
			Expect(served(index).rows).To(HaveLen(taskCount))
			Expect(
				served(index).rows,
			).To(ContainElement(ContainSubstring("computed-by-older-code")))
			Expect(snapshotFiles()).To(HaveLen(1), "a restart mid-rebuild needs it")
		})

		It("never re-stamps the older build's rows as its own", func() {
			index := upgraded()

			_, _, ok := index.ExportSnapshot(build, time.Now())
			Expect(ok).To(BeFalse())
			vaultapi.SaveSnapshotIfChanged(
				ctx,
				index,
				snapshots,
				build,
				vaultapi.IndexSnapshotKey{},
			)

			restarted := newIndex()
			Expect(vaultapi.WarmOrBuild(ctx, restarted, store, snapshots, build)).To(Succeed())
			Expect(restarted.StaleBuild()).To(Equal(olderBuild), "the rebuild is still owed")
		})

		It("replaces every row with a full build's and persists the result", func() {
			index := upgraded()

			Expect(index.RebuildStale(ctx, store)).To(Succeed())

			Expect(index.StaleBuild()).To(BeEmpty())
			Expect(served(index)).To(Equal(freshBuild()))
			vaultapi.SaveSnapshotIfChanged(
				ctx,
				index,
				snapshots,
				build,
				vaultapi.IndexSnapshotKey{},
			)
			restarted := newIndex()
			Expect(vaultapi.WarmOrBuild(ctx, restarted, store, snapshots, build)).To(Succeed())
			Expect(restarted.StaleBuild()).To(BeEmpty())
			Expect(served(restarted)).To(Equal(freshBuild()))
		})

		It("keeps uncommitted edits, new pages and deletions across the swap", func() {
			index := upgraded()
			tasksDir := filepath.Join(vaultPath, "25 Tasks")
			writeFile(tasksDir, "Task 05", taskPage("completed"))
			writeFile(tasksDir, "Untracked", taskPage("next"))
			Expect(os.Remove(filepath.Join(tasksDir, "Task 06.md"))).To(Succeed())

			Expect(index.RebuildStale(ctx, store)).To(Succeed())

			rows := served(index).rows
			Expect(rows).To(HaveLen(taskCount))
			Expect(rows).To(ContainElement(HaveSuffix("|completed|25 Tasks/Task 05.md")))
			Expect(rows).To(ContainElement(HaveSuffix("|next|25 Tasks/Untracked.md")))
			Expect(rows).NotTo(ContainElement(ContainSubstring("Task 06.md")))

			// Reverting the edit is visible only through the carried-over refresh
			// state: no diff names the page any more.
			writeFile(tasksDir, "Task 05", taskPage("in_progress"))
			_, _, err := index.RefreshChangedNoFingerprint(ctx, store)
			Expect(err).To(BeNil())
			Expect(served(index).rows).To(
				ContainElement(HaveSuffix("|in_progress|25 Tasks/Task 05.md")),
			)
		})

		It("announces the rows the rebuild changed", func() {
			index := upgraded()
			sink := &recordingSink{}
			index.SetChangeSink(sink)

			Expect(index.RebuildStale(ctx, store)).To(Succeed())

			Expect(sink.events).NotTo(BeEmpty())
		})

		It("keeps serving the older rows when the rebuild fails", func() {
			index := upgraded()
			before := served(index)
			hidden := vaultPath + "-hidden"
			Expect(os.Rename(vaultPath, hidden)).To(Succeed())

			Expect(index.RebuildStale(ctx, store)).NotTo(Succeed())

			Expect(os.Rename(hidden, vaultPath)).To(Succeed())
			Expect(index.Built()).To(BeTrue())
			Expect(index.StaleBuild()).To(Equal(olderBuild))
			Expect(served(index)).To(Equal(before))
		})

		It("does nothing for rows this build computed", func() {
			index := newIndex()
			Expect(index.Build(ctx, store)).To(Succeed())
			published := index.Publishes()

			Expect(index.RebuildStale(ctx, store)).To(Succeed())

			Expect(index.Publishes()).To(Equal(published))
		})
	})

	Context("file store", func() {
		It("round-trips a snapshot", func() {
			snap := warmIndex()
			snapshots := vaultapi.NewFileIndexSnapshotStore(snapshotDir, cfg.VaultName)
			Expect(snapshots.Save(ctx, snap)).To(Succeed())

			loaded, err := snapshots.Load(ctx, newIndex(), build)
			Expect(err).To(BeNil())
			Expect(loaded.Header.IndexedHead).To(Equal(snap.Header.IndexedHead))
			Expect(loaded.Body.Tasks).To(HaveLen(taskCount))
		})

		It("finds nothing when no snapshot was written", func() {
			snapshots := vaultapi.NewFileIndexSnapshotStore(snapshotDir, cfg.VaultName)
			loaded, err := snapshots.Load(ctx, newIndex(), build)
			Expect(err).To(BeNil())
			Expect(loaded).To(BeNil())
		})

		It("persists nothing when no directory is configured", func() {
			snapshots := vaultapi.NewFileIndexSnapshotStore("", cfg.VaultName)
			Expect(snapshots.Save(ctx, warmIndex())).To(Succeed())
			loaded, err := snapshots.Load(ctx, newIndex(), build)
			Expect(err).To(BeNil())
			Expect(loaded).To(BeNil())
		})

		It("saves only when the published state moved", func() {
			index := newIndex()
			Expect(index.Build(ctx, store)).To(Succeed())
			snapshots := vaultapi.NewFileIndexSnapshotStore(snapshotDir, cfg.VaultName)

			first := vaultapi.SaveSnapshotIfChanged(
				ctx,
				index,
				snapshots,
				build,
				vaultapi.IndexSnapshotKey{},
			)
			Expect(first).NotTo(Equal(vaultapi.IndexSnapshotKey{}))
			files, err := filepath.Glob(filepath.Join(snapshotDir, "*.gob"))
			Expect(err).To(BeNil())
			Expect(files).To(HaveLen(1))
			Expect(os.Remove(files[0])).To(Succeed())

			Expect(
				vaultapi.SaveSnapshotIfChanged(ctx, index, snapshots, build, first),
			).To(Equal(first))
			files, err = filepath.Glob(filepath.Join(snapshotDir, "*.gob"))
			Expect(err).To(BeNil())
			Expect(files).To(BeEmpty(), "an unchanged index is not rewritten")
		})

		It("leaves the snapshot alone when this binary has no build identity", func() {
			snap := warmIndex()
			snapshots := vaultapi.NewFileIndexSnapshotStore(snapshotDir, cfg.VaultName)
			Expect(snapshots.Save(ctx, snap)).To(Succeed())

			// An unstamped build must not be read as "the snapshot is wrong": it
			// builds in full and keeps the file for the next stamped build.
			index := newIndex()
			Expect(vaultapi.WarmOrBuild(ctx, index, store, snapshots, "")).To(Succeed())
			Expect(served(index)).To(Equal(freshBuild()))

			files, err := filepath.Glob(filepath.Join(snapshotDir, "*.gob"))
			Expect(err).To(BeNil())
			Expect(files).To(HaveLen(1), "an unstamped build destroys nothing")
		})
	})

})
