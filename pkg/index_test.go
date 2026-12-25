// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/bborbe/vault-cli/pkg/domain"
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

var _ = Describe("Index", func() {
	var (
		ctx       context.Context
		vaultPath string
		tasksDir  string
		goalsDir  string
		metrics   *testMetrics
		store     storage.PageStorage
		index     *vaultapi.Index
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-test")
		Expect(err).To(BeNil())
		tasksDir = filepath.Join(vaultPath, "25 Tasks")
		goalsDir = filepath.Join(vaultPath, "24 Goals")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(goalsDir, 0o700)).To(Succeed())

		metrics = &testMetrics{reads: map[string]int64{}}
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		store = vaultapi.NewCountingPageStorage(
			storage.NewPageStorage(storageConfig),
			metrics,
		)
		index = vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, metrics)
	})

	AfterEach(func() {
		Expect(os.RemoveAll(vaultPath)).To(Succeed())
	})

	It("indexes a valid task and filters it from the index", func() {
		writeFile(tasksDir, "Alpha", taskFrontmatter(
			"status: in_progress",
			"phase: execution",
			"assignee: bborbe",
			"task_identifier: 11111111-1111-1111-1111-111111111111",
			"goals:\n    - '[[Some Goal]]'",
		))
		Expect(index.Build(ctx, store)).To(Succeed())

		items, warnings, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{
			Assignee: "bborbe",
			Phases:   []string{"execution"},
		})
		Expect(warnings).To(Equal(0))
		Expect(items).To(HaveLen(1))
		Expect(items[0].ID).To(Equal("11111111-1111-1111-1111-111111111111"))
		Expect(items[0].Title).To(Equal("Alpha"))
		Expect(items[0].Path).To(Equal("25 Tasks/Alpha.md"))
		Expect(items[0].Status).To(Equal("in_progress"))
		Expect(items[0].Phase).To(Equal("execution"))
		Expect(items[0].Assignee).To(Equal("bborbe"))
		Expect(items[0].Goals).To(Equal([]string{"[[Some Goal]]"}))
		Expect(items[0].Vault).To(Equal("test"))

		byGoal, _, _ := index.QueryTasks(
			context.Background(),
			vaultapi.TaskFilter{Goal: "Some Goal"},
		)
		Expect(byGoal).To(HaveLen(1))
	})

	It("parses every task page concurrently and keeps the listing order and warnings", func() {
		const validPages = 40
		for n := 0; n < validPages; n++ {
			writeFile(tasksDir, fmt.Sprintf("Task-%02d", n), taskFrontmatter(
				"status: in_progress",
				"phase: execution",
				fmt.Sprintf("task_identifier: 00000000-0000-0000-0000-%012d", n),
			))
		}
		writeFile(tasksDir, "Task-10-bad", taskFrontmatter(
			"status: unknown_status",
			"phase: execution",
		))
		Expect(index.Build(ctx, store)).To(Succeed())

		items, warnings, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(warnings).To(Equal(1))
		Expect(items).To(HaveLen(validPages))
		for n := 0; n < validPages; n++ {
			Expect(items[n].Title).To(Equal(fmt.Sprintf("Task-%02d", n)))
		}
	})

	It("abandons a build whose reads straddle a commit instead of stamping the newer head", func() {
		writeFile(tasksDir, "Alpha", taskFrontmatter(
			"status: in_progress",
			"phase: execution",
			"task_identifier: 11111111-1111-1111-1111-111111111111",
		))
		Expect(index.Build(ctx, store)).To(Succeed())
		Expect(index.Head()).To(Equal(""))

		// A repository appears (HEAD moves from none to bbbbbbbb) while the next build
		// is reading its pages. Publishing that build would stamp bbbbbbbb over content
		// read with no HEAD at all, and the HEAD-gated refresh loop would then see
		// head == current and never rebuild.
		moving := &headMovingStorage{PageStorage: store, vaultPath: vaultPath, newHead: "bbbbbbbb"}
		Expect(index.Build(ctx, moving)).To(Succeed())
		Expect(index.Head()).To(Equal(""))

		// The head stays behind the tree, so the refresh loop rebuilds and converges.
		Expect(index.Build(ctx, store)).To(Succeed())
		Expect(index.Head()).To(Equal("bbbbbbbb"))
	})

	It("reads the committed tree, not a working tree that diverges from HEAD", func() {
		// The working tree is what git-rest mutates in place, and it can lag HEAD:
		// measured 2026-12-03, the in-cluster index served a set that omitted 10 tasks
		// present at its own HEAD. Building from the commit makes the index a function
		// of the commit alone, so an uncommitted or stale working file cannot change
		// what is served.
		writeFile(tasksDir, "Alpha", taskFrontmatter(
			"status: in_progress",
			"phase: execution",
			"task_identifier: 11111111-1111-1111-1111-111111111111",
		))
		writeFile(goalsDir, "Some Goal", "---\nstatus: in_progress\n---\nbody\n")
		initAndCommit(vaultPath, "seed")
		Expect(vaultapi.ResolveHead(vaultPath)).NotTo(BeEmpty())

		// A working-tree edit that is never committed — the shape of a checkout that
		// is behind its ref.
		writeFile(tasksDir, "Alpha", taskFrontmatter(
			"status: completed",
			"phase: done",
			"task_identifier: 11111111-1111-1111-1111-111111111111",
		))

		Expect(index.Build(ctx, store)).To(Succeed())
		open, _, _ := index.QueryTasks(
			context.Background(),
			vaultapi.TaskFilter{Statuses: []string{"in_progress"}},
		)
		Expect(open).To(HaveLen(1))
		Expect(open[0].Title).To(Equal("Alpha"))
		// A goal read from the export must still be relativized against the export
		// root: against the live vault path the Rel fails and Path becomes an
		// absolute temp path, which then stops matching on upsert and delete.
		goals, _, _ := index.QueryGoals()
		Expect(goals).To(HaveLen(1))
		Expect(goals[0].Path).To(Equal("24 Goals/Some Goal.md"))
	})

	It("publishes a build that read an export even when HEAD moves while it reads", func() {
		// The export is the content of the head it names, so a commit landing mid-read
		// cannot make it a mix. Abandoning here is what made the ownership run fail:
		// measured 2026-12-03, two abandoned rebuilds during git-ai-sync's ~40 s commit
		// cadence turned a fresh read into a 503 and the 17:15Z push failed.
		writeFile(tasksDir, "Alpha", taskFrontmatter(
			"status: in_progress",
			"phase: execution",
			"task_identifier: 11111111-1111-1111-1111-111111111111",
		))
		initAndCommit(vaultPath, "seed")
		head := vaultapi.ResolveHead(vaultPath)
		Expect(head).NotTo(BeEmpty())

		moving := &headMovingStorage{PageStorage: store, vaultPath: vaultPath, newHead: "bbbbbbbb"}
		Expect(index.Build(ctx, moving)).To(Succeed())

		Expect(index.Built()).To(BeTrue())
		Expect(index.Head()).To(Equal(head))
		open, _, _ := index.QueryTasks(
			context.Background(),
			vaultapi.TaskFilter{Statuses: []string{"in_progress"}},
		)
		Expect(open).To(HaveLen(1))
	})

	It("abandons a build whose page set changes without HEAD moving", func() {
		writeFile(tasksDir, "Alpha", taskFrontmatter(
			"status: in_progress",
			"phase: execution",
			"task_identifier: 11111111-1111-1111-1111-111111111111",
		))
		writeHead(vaultPath, "aaaaaaaa")
		Expect(index.Build(ctx, store)).To(Succeed())
		Expect(index.Built()).To(BeTrue())

		// git-rest's `git merge --ff-only` writes the files first and moves HEAD
		// afterwards, so a build can read a mix of two commits while HEAD is unchanged
		// at both ends. The head guard cannot see that; the page-set comparison can.
		touching := &contentWritingStorage{
			PageStorage: store,
			path:        filepath.Join(tasksDir, "Alpha.md"),
			content: taskFrontmatter(
				"status: completed",
				"phase: done",
				"task_identifier: 11111111-1111-1111-1111-111111111111",
			),
		}
		Expect(index.Build(ctx, touching)).To(Succeed())

		// Abandoned: the published set is still the one read before the write.
		Expect(index.Head()).To(Equal("aaaaaaaa"))
		open, _, _ := index.QueryTasks(
			context.Background(),
			vaultapi.TaskFilter{Statuses: []string{"in_progress"}},
		)
		Expect(open).To(HaveLen(1))

		// The next stable build converges on what is on disk.
		Expect(index.Build(ctx, store)).To(Succeed())
		open, _, _ = index.QueryTasks(
			context.Background(),
			vaultapi.TaskFilter{Statuses: []string{"in_progress"}},
		)
		Expect(open).To(BeEmpty())
	})

	It("leaves the index unbuilt when the first build straddles a commit", func() {
		writeFile(tasksDir, "Alpha", taskFrontmatter(
			"status: in_progress",
			"phase: execution",
			"task_identifier: 11111111-1111-1111-1111-111111111111",
		))

		// No repository exists when the build starts, so it reads the live tree with no
		// HEAD to export, and a repository appearing mid-read leaves it straddling a
		// commit. A vault that HAS a resolvable HEAD whose export fails publishes the
		// live tree instead — see the deterministic-export-failure specs.
		moving := &headMovingStorage{PageStorage: store, vaultPath: vaultPath, newHead: "bbbbbbbb"}
		Expect(index.Build(ctx, moving)).To(Succeed())
		Expect(index.Built()).To(BeFalse())
		Expect(index.Readiness().Ready).To(BeFalse())
	})

	It("filters by task_type, short_id and updated_since", func() {
		writeFile(tasksDir, "Alpha", taskFrontmatter(
			"status: in_progress",
			"task_type: sentry-deep-analyzer",
			"short_id: 7811216784",
		))
		writeFile(tasksDir, "Bravo", taskFrontmatter(
			"status: in_progress",
			"task_type: build-fix",
		))
		Expect(index.Build(ctx, store)).To(Succeed())

		byType, _, _ := index.QueryTasks(context.Background(),
			vaultapi.TaskFilter{TaskTypes: []string{"sentry-deep-analyzer"}},
		)
		Expect(byType).To(HaveLen(1))
		Expect(byType[0].Title).To(Equal("Alpha"))
		Expect(byType[0].ShortID).To(Equal("7811216784"))

		byShortID, _, _ := index.QueryTasks(
			context.Background(),
			vaultapi.TaskFilter{ShortID: "7811216784"},
		)
		Expect(byShortID).To(HaveLen(1))

		past := time.Now().Add(-time.Hour)
		recent, _, _ := index.QueryTasks(
			context.Background(),
			vaultapi.TaskFilter{UpdatedSince: &past},
		)
		Expect(recent).To(HaveLen(2))

		future := time.Now().Add(time.Hour)
		none, _, _ := index.QueryTasks(
			context.Background(),
			vaultapi.TaskFilter{UpdatedSince: &future},
		)
		Expect(none).To(BeEmpty())

		// A typed filter matching nothing must return nothing, never fall back to
		// the whole vault — that fallback is the failure this filter set prevents.
		missing, _, _ := index.QueryTasks(context.Background(),
			vaultapi.TaskFilter{TaskTypes: []string{"no-such-type"}},
		)
		Expect(missing).To(BeEmpty())

		// Two types are a union, not a constraint: a caller whose population spans
		// several types asks once and gets both, which is what stops it issuing one
		// query per type and straddling a change between them.
		union, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{
			TaskTypes: []string{"sentry-deep-analyzer", "build-fix"},
		})
		Expect(union).To(HaveLen(2))

		// The union still intersects with the other filters rather than widening them.
		unionFiltered, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{
			TaskTypes: []string{"sentry-deep-analyzer", "build-fix"},
			Statuses:  []string{"in_progress"},
		})
		Expect(unionFiltered).To(HaveLen(2), "both seeded tasks are in_progress")
		unionMiss, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{
			TaskTypes: []string{"sentry-deep-analyzer", "build-fix"},
			Statuses:  []string{"completed"},
		})
		Expect(unionMiss).To(BeEmpty())
	})

	It("serves a task whose phase is not a normalised phase, keeping the raw value", func() {
		// A legacy page carries the STATUS value in phase:. It is a real task, and
		// dropping it hid 33 pages from the index on 2026-12-11 — 27 with
		// `phase: completed`, 4 `aborted`, 1 `ready`, 1 `backlog`, every one of them
		// absent while the valid-phase control was 99.93% served.
		writeFile(tasksDir, "Good", taskFrontmatter("status: next", "phase: planning"))
		writeFile(tasksDir, "Legacy", taskFrontmatter("status: completed", "phase: completed"))
		Expect(index.Build(ctx, store)).To(Succeed())

		items, warnings, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(warnings).To(Equal(0))
		Expect(items).To(HaveLen(2))

		legacy, found, invalid := index.GetTask("Legacy")
		Expect(invalid).To(BeEmpty())
		Expect(found).To(BeTrue())
		Expect(legacy.Status).To(Equal("completed"))
		Expect(legacy.Phase).To(BeEmpty())
		Expect(legacy.PhaseRaw).To(Equal("completed"))
		Expect(legacy.PhaseSet).To(BeTrue())

		// PhaseSet tells an explicitly blank phase from a page that never wrote the
		// key: both project an empty Phase, but only the blank page wrote one.
		writeFile(tasksDir, "Blank", taskFrontmatter("status: next", `phase: ""`))
		Expect(index.Build(ctx, store)).To(Succeed())
		blank, found, _ := index.GetTask("Blank")
		Expect(found).To(BeTrue())
		Expect(blank.Phase).To(BeEmpty())
		Expect(blank.PhaseSet).To(BeTrue())
		good, found, _ := index.GetTask("Good")
		Expect(found).To(BeTrue())
		Expect(good.PhaseSet).To(BeTrue())
		writeFile(tasksDir, "NoPhase", taskFrontmatter("status: next"))
		Expect(index.Build(ctx, store)).To(Succeed())
		noPhase, found, _ := index.GetTask("NoPhase")
		Expect(found).To(BeTrue())
		Expect(noPhase.Phase).To(BeEmpty())
		Expect(noPhase.PhaseSet).To(BeFalse())
	})

	It("serves a page whose frontmatter does not parse but whose status is readable", func() {
		// An unescaped apostrophe in a single-quoted scalar is one character away
		// from valid, and it dropped an OPEN `next` task from 15,535 served rows
		// on 2026-12-11. The page index cannot parse it, so nothing reached
		// taskItem and the task was simply absent — visible only once the API
		// started naming its exclusions. Naming is not serving: the row is now
		// built from a line scan so an open task is never invisible.
		writeFile(tasksDir, "Good", taskFrontmatter("status: next", "phase: todo"))
		writeFile(
			tasksDir,
			"Broken",
			"---\nstatus: next\nphase: todo\ngoals:\n    - '[[It's Bad]]'\n---\n\nBody\n",
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		items, warnings, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(warnings).To(Equal(0), "a degraded-served page is not an omission")
		Expect(items).To(HaveLen(2))

		degraded, found, invalid := index.GetTask("Broken")
		Expect(invalid).To(BeEmpty())
		Expect(found).To(BeTrue())
		Expect(degraded.Status).To(Equal("next"))
		Expect(degraded.Phase).To(Equal("todo"))
		Expect(degraded.Degraded).To(BeTrue())
		Expect(degraded.DegradedReason).To(Equal("unparseable frontmatter"))
		Expect(degraded.Goals).To(BeEmpty(), "only status and phase survive a line scan")

		Expect(index.ExcludedTasks(nil)).To(BeEmpty(),
			"a served page leaves the excluded list")
	})

	It("still excludes a page with no readable status line", func() {
		// The negative half: a zero-byte page has no frontmatter fence and no
		// status, so there is nothing to serve. Degrading must not turn every
		// unparseable file into a task.
		writeFile(tasksDir, "Empty", "")
		Expect(index.Build(ctx, store)).To(Succeed())

		items, warnings, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(items).To(BeEmpty())
		Expect(warnings).To(Equal(1))
		Expect(index.ExcludedTasks(nil)).To(HaveLen(1))
	})

	It("counts an unparseable task file as a warning", func() {
		writeFile(tasksDir, "Broken", "---\nfoo: [\n---\n\nBody\n")
		Expect(index.Build(ctx, store)).To(Succeed())

		items, warnings, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(warnings).To(Equal(1))
		Expect(items).To(BeEmpty())

		_, found, invalid := index.GetTask("broken")
		Expect(found).To(BeFalse())
		Expect(invalid).To(Equal("unparseable frontmatter"))
	})

	It("names an excluded page once, so an omission is attributable", func() {
		// The bare warning count is not attributable: an open task whose
		// frontmatter fails to parse was excluded exactly like a completed page
		// with an unknown status, and the API reported both as one integer.
		// Measured 2026-12-11: an open `next` task was missing from 15,527 served
		// titles behind `warnings: 46`.
		writeFile(tasksDir, "Alpha", taskFrontmatter("status: next"))
		writeFile(tasksDir, "Broken", "---\nfoo: [\n---\n\nBody\n")
		writeFile(tasksDir, "Odd Status", taskFrontmatter("status: nope"))
		Expect(index.Build(ctx, store)).To(Succeed())

		excluded := index.ExcludedTasks(nil)
		Expect(excluded).To(Equal([]vaultapi.ExcludedPage{
			{Vault: "test", Name: "Broken", Reason: "unparseable frontmatter"},
			{Vault: "test", Name: "Odd Status", Reason: "unknown status nope"},
		}))

		_, warnings, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(warnings).To(Equal(len(excluded)),
			"the count and the named rows must describe the same population")
	})

	It("scopes the excluded pages to the requested vault", func() {
		// An unfiltered request reports every served vault; a `vault=` request
		// reports only that one. A count covering vaults the caller did not ask
		// for describes a population its own items cannot be reconciled against.
		writeFile(tasksDir, "Broken", "---\nfoo: [\n---\n\nBody\n")
		Expect(index.Build(ctx, store)).To(Succeed())

		Expect(index.ExcludedTasks(nil)).To(HaveLen(1))
		Expect(index.ExcludedTasks([]string{"test"})).To(HaveLen(1))
		Expect(index.ExcludedTasks([]string{"elsewhere"})).To(BeEmpty())
	})

	It("serves repeated queries without reading files again", func() {
		writeFile(tasksDir, "Alpha", taskFrontmatter("status: next"))
		Expect(index.Build(ctx, store)).To(Succeed())

		afterBuild := metrics.reads[vaultapi.FileReadKindRead]
		Expect(afterBuild).To(BeNumerically(">", 0))

		index.QueryTasks(context.Background(), vaultapi.TaskFilter{Assignee: "bborbe"})
		index.QueryTasks(context.Background(), vaultapi.TaskFilter{Phases: []string{"execution"}})
		index.QueryGoals()
		Expect(metrics.reads[vaultapi.FileReadKindRead]).To(Equal(afterBuild))
	})

	It("loads its pages through the vault-cli page index, never a direct folder listing", func() {
		writeFile(tasksDir, "Alpha", taskFrontmatter("status: next"))
		writeFile(tasksDir, "Beta", taskFrontmatter("status: next"))
		writeFile(goalsDir, "A Goal", "---\npage_type: goal\nstatus: next\n---\n\nBody\n")
		Expect(index.Build(ctx, store)).To(Succeed())

		Expect(metrics.reads[vaultapi.FileReadKindList]).To(Equal(int64(0)))
		// One page read per page (3: two tasks and one goal), plus one body read
		// per TASK page for the two sweep fields the list projection derives from
		// it (2). The page index drops every body it parses, so that second read is
		// the only way to reach it; it happens at build time, never per request.
		Expect(metrics.reads[vaultapi.FileReadKindRead]).To(Equal(int64(5)))
	})

	It("produces the same typed items a direct storage listing yields", func() {
		writeFile(tasksDir, "Alpha", taskFrontmatter(
			"status: in_progress",
			"phase: execution",
			"assignee: bborbe",
			"task_identifier: 11111111-1111-1111-1111-111111111111",
			"task_identifier_previous: 00000000-0000-0000-0000-000000000000",
			"task_type: llm",
			"short_id: abc",
			"stage: dev",
			"cluster: sun",
			"flag: true",
			"current_job: job-1",
			"pr_state: open",
			"completed_date: \"2026-12-01\"",
			"goals:\n    - '[[Some Goal]]'",
		))
		writeFile(tasksDir, "Beta Task", taskFrontmatter("status: next"))
		writeFile(tasksDir, "Bad Status", taskFrontmatter("status: bogus"))
		writeFile(tasksDir, "Bad Phase", taskFrontmatter("status: next", "phase: nope"))
		writeFile(tasksDir, "Broken", "---\nfoo: [\n---\n\nBody\n")
		writeFile(
			goalsDir,
			"A Goal",
			"---\npage_type: goal\nstatus: next\ngoal_identifier: g-1\nassignee: bborbe\nthemes:\n    - '[[T]]'\n---\n\nBody\n",
		)
		writeFile(goalsDir, "Plain Goal", "---\npage_type: goal\n---\n\nBody\n")
		writeFile(goalsDir, "Bad Goal", "---\npage_type: goal\nstatus: bogus\n---\n\nBody\n")
		Expect(index.Build(ctx, store)).To(Succeed())

		taskPages, err := store.ListPages(ctx, vaultPath, "25 Tasks")
		Expect(err).To(BeNil())
		modified := map[string]*time.Time{}
		for _, page := range taskPages {
			modified[page.Name] = page.ModifiedDate
		}
		Expect(modified).To(HaveKey("Alpha"))
		Expect(modified).To(HaveKey("Beta Task"))

		cluster := "sun"
		completed := "2026-12-01"
		tasks, warnings, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(warnings).To(Equal(2))
		Expect(tasks).To(Equal([]vaultapi.TaskItem{
			{
				ID:                     "11111111-1111-1111-1111-111111111111",
				TaskIdentifierPrevious: "00000000-0000-0000-0000-000000000000",
				TaskIdentifier:         "11111111-1111-1111-1111-111111111111",
				Title:                  "Alpha",
				Path:                   "25 Tasks/Alpha.md",
				Status:                 "in_progress",
				Phase:                  "execution",
				PhaseSet:               true,
				TaskType:               "llm",
				ShortID:                "abc",
				Stage:                  "dev",
				Assignee:               "bborbe",
				Goals:                  []string{"[[Some Goal]]"},
				Topics:                 []string{},
				Cluster:                &cluster,
				Flag:                   true,
				FlagYAML:               true,
				Vault:                  "test",
				CurrentJob:             "job-1",
				PRState:                "open",
				ProgressHash:           "e3b0c44298fc1c14",
				Met:                    "—",
				UpdatedAt:              modified["Alpha"],
				CompletedDate:          &completed,
				BlockedBy:              []string{},
				OpenQuestions:          []domain.OpenQuestion{},
				MetricsSessions:        []string{},
			},
			{
				ID:              "bad-phase",
				Title:           "Bad Phase",
				Path:            "25 Tasks/Bad Phase.md",
				Status:          "next",
				PhaseRaw:        "nope",
				PhaseSet:        true,
				ProgressHash:    "e3b0c44298fc1c14",
				Met:             "—",
				Goals:           []string{},
				Topics:          []string{},
				Vault:           "test",
				UpdatedAt:       modified["Bad Phase"],
				BlockedBy:       []string{},
				OpenQuestions:   []domain.OpenQuestion{},
				MetricsSessions: []string{},
			},
			{
				ID:              "beta-task",
				Title:           "Beta Task",
				ProgressHash:    "e3b0c44298fc1c14",
				Met:             "—",
				Path:            "25 Tasks/Beta Task.md",
				Status:          "next",
				Goals:           []string{},
				Topics:          []string{},
				Vault:           "test",
				UpdatedAt:       modified["Beta Task"],
				BlockedBy:       []string{},
				OpenQuestions:   []domain.OpenQuestion{},
				MetricsSessions: []string{},
			},
		}))
		_, _, invalid := index.GetTask("Bad Status")
		Expect(invalid).To(Equal("unknown status bogus"))
		// Bad Phase is served, not rejected: an unnormalised phase no longer drops
		// the page, it only leaves the normalised Phase empty.
		badPhase, found, invalid := index.GetTask("Bad Phase")
		Expect(invalid).To(BeEmpty())
		Expect(found).To(BeTrue())
		Expect(badPhase.Phase).To(BeEmpty())
		Expect(badPhase.PhaseRaw).To(Equal("nope"))
		_, _, invalid = index.GetTask("Broken")
		Expect(invalid).To(Equal("unparseable frontmatter"))

		goals, goalWarnings, _ := index.QueryGoals()
		Expect(goalWarnings).To(Equal(1))
		Expect(goals).To(Equal([]vaultapi.GoalItem{
			{
				ID:              "g-1",
				Title:           "A Goal",
				Path:            "24 Goals/A Goal.md",
				Status:          "next",
				Themes:          []string{"[[T]]"},
				Topics:          []string{},
				Objective:       []string{},
				Objectives:      []string{},
				MetricsSessions: []string{},
				Assignee:        "bborbe",
				Vault:           "test",
			},
			{
				ID:              "plain-goal",
				Title:           "Plain Goal",
				Path:            "24 Goals/Plain Goal.md",
				Themes:          []string{},
				Topics:          []string{},
				Objective:       []string{},
				Objectives:      []string{},
				MetricsSessions: []string{},
				Vault:           "test",
			},
		}))
		_, _, invalid = index.GetGoal("Bad Goal")
		Expect(invalid).To(Equal("unknown status bogus"))
	})

	It(
		"reports phase_set on the degraded path by key presence, and on goal and topic rows",
		func() {
			// A degraded page (unparseable YAML) with an explicitly blank phase still
			// carries the key: phase_set must be true, not inferred from the value.
			writeFile(
				tasksDir,
				"DegradedBlank",
				"---\nstatus: next\nphase: \"\"\nfoo: [\n---\n\nBody\n",
			)
			writeFile(tasksDir, "DegradedNoPhase", "---\nstatus: next\nfoo: [\n---\n\nBody\n")
			writeFile(
				tasksDir,
				"DegradedBarePhase",
				"---\nstatus: next\nphase:\nfoo: [\n---\n\nBody\n",
			)
			writeFile(
				goalsDir,
				"Goal With Phase",
				"---\npage_type: goal\nstatus: next\nphase: planning\n---\n\nBody\n",
			)
			writeFile(
				goalsDir,
				"Goal No Phase",
				"---\npage_type: goal\nstatus: next\n---\n\nBody\n",
			)
			Expect(index.Build(ctx, store)).To(Succeed())

			degradedBlank, found, _ := index.GetTask("DegradedBlank")
			Expect(found).To(BeTrue())
			Expect(degradedBlank.Degraded).To(BeTrue())
			Expect(degradedBlank.Phase).To(BeEmpty())
			Expect(degradedBlank.PhaseSet).To(BeTrue())

			degradedNoPhase, found, _ := index.GetTask("DegradedNoPhase")
			Expect(found).To(BeTrue())
			Expect(degradedNoPhase.PhaseSet).To(BeFalse())

			degradedBare, found, _ := index.GetTask("DegradedBarePhase")
			Expect(found).To(BeTrue())
			Expect(degradedBare.PhaseSet).To(BeFalse(),
				"a bare phase: is a YAML null and reads absent on both the parsed and degraded paths")

			goalWith, found, _ := index.GetGoal("Goal With Phase")
			Expect(found).To(BeTrue())
			Expect(goalWith.Phase).To(Equal("planning"))
			Expect(goalWith.PhaseSet).To(BeTrue())
			goalWithout, found, _ := index.GetGoal("Goal No Phase")
			Expect(found).To(BeTrue())
			Expect(goalWithout.PhaseSet).To(BeFalse())

			topicsDir := filepath.Join(vaultPath, "23 Topics")
			Expect(os.MkdirAll(topicsDir, 0o700)).To(Succeed())
			writeFile(
				topicsDir,
				"Topic With Phase",
				"---\npage_type: topic\nstatus: next\nphase: execution\n---\n\nBody\n",
			)
			writeFile(
				topicsDir,
				"Topic No Phase",
				"---\npage_type: topic\nstatus: next\n---\n\nBody\n",
			)
			storageConfig := storage.DefaultConfig()
			storageConfig.TasksDir = "25 Tasks"
			storageConfig.GoalsDir = "24 Goals"
			storageConfig.TopicsDir = "23 Topics"
			topicStore := vaultapi.NewCountingPageStorage(
				storage.NewPageStorage(storageConfig),
				metrics,
			)
			topicIndex := vaultapi.NewIndex(vaultapi.Config{
				VaultPath: vaultPath,
				VaultName: "test",
				TasksDir:  "25 Tasks",
				GoalsDir:  "24 Goals",
				TopicsDir: "23 Topics",
			}, metrics)
			Expect(topicIndex.Build(ctx, topicStore)).To(Succeed())
			topics, _, _ := topicIndex.QueryTopics()
			byTitle := map[string]vaultapi.TopicItem{}
			for _, topic := range topics {
				byTitle[topic.Title] = topic
			}
			Expect(byTitle["Topic With Phase"].PhaseSet).To(BeTrue())
			Expect(byTitle["Topic No Phase"].PhaseSet).To(BeFalse())
		},
	)

	It("serves approved_at on goal and topic rows and flag_set_at on topic rows", func() {
		writeFile(goalsDir, "Approved Goal",
			"---\npage_type: goal\nstatus: next\nflag: true\nflag_set_by: operator\n"+
				"flag_set_at: \"2026-11-24T18:00:00+01:00\"\napproved_at: \"2026-11-24T19:00:00+01:00\"\n---\n\nBody\n")
		topicsDir := filepath.Join(vaultPath, "23 Topics")
		Expect(os.MkdirAll(topicsDir, 0o700)).To(Succeed())
		writeFile(topicsDir, "Approved Topic",
			"---\npage_type: topic\nstatus: in_progress\nflag: true\nflag_set_by: operator\n"+
				"flag_set_at: \"2026-11-24T18:00:00+01:00\"\napproved_at: \"2026-11-24T19:00:00+01:00\"\n---\n\nBody\n")
		Expect(index.Build(ctx, store)).To(Succeed())

		goal, found, _ := index.GetGoal("Approved Goal")
		Expect(found).To(BeTrue())
		Expect(goal.ApprovedAt).To(Equal("2026-11-24T19:00:00+01:00"))
		Expect(goal.FlagSetAt).NotTo(BeNil())

		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		storageConfig.TopicsDir = "23 Topics"
		topicStore := vaultapi.NewCountingPageStorage(
			storage.NewPageStorage(storageConfig),
			metrics,
		)
		topicIndex := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
			TopicsDir: "23 Topics",
		}, metrics)
		Expect(topicIndex.Build(ctx, topicStore)).To(Succeed())
		topics, _, _ := topicIndex.QueryTopics()
		var topic *vaultapi.TopicItem
		for i := range topics {
			if topics[i].Title == "Approved Topic" {
				topic = &topics[i]
			}
		}
		Expect(topic).NotTo(BeNil())
		Expect(topic.ApprovedAt).To(Equal("2026-11-24T19:00:00+01:00"))
		Expect(topic.FlagSetAt).NotTo(BeNil())
	})

	It("reports blocked_by_scalar for a scalar blocked_by and leaves a list empty", func() {
		writeFile(tasksDir, "Scalar", taskFrontmatter("status: next", "blocked_by: '[[X]]'"))
		writeFile(tasksDir, "List", taskFrontmatter("status: next", "blocked_by:\n    - '[[X]]'"))
		Expect(index.Build(ctx, store)).To(Succeed())

		scalar, found, _ := index.GetTask("Scalar")
		Expect(found).To(BeTrue())
		Expect(scalar.BlockedBy).To(BeEmpty())
		Expect(scalar.BlockedByScalar).To(BeTrue())
		Expect(scalar.BlockedByRaw).To(Equal("[[X]]"))

		list, found, _ := index.GetTask("List")
		Expect(found).To(BeTrue())
		Expect(list.BlockedBy).To(Equal([]string{"[[X]]"}))
		Expect(list.BlockedByScalar).To(BeFalse())
		Expect(list.BlockedByRaw).To(Equal(""))
	})

	It("reports priority_set so an explicit priority: 0 stays distinct from an absent key", func() {
		writeFile(tasksDir, "ZeroPriority", taskFrontmatter("status: next", "priority: 0"))
		writeFile(tasksDir, "NoPriority", taskFrontmatter("status: next"))
		Expect(index.Build(ctx, store)).To(Succeed())

		zero, found, _ := index.GetTask("ZeroPriority")
		Expect(found).To(BeTrue())
		Expect(zero.Priority).To(Equal(0))
		Expect(zero.PrioritySet).To(BeTrue())

		absent, found, _ := index.GetTask("NoPriority")
		Expect(found).To(BeTrue())
		Expect(absent.Priority).To(Equal(0))
		Expect(absent.PrioritySet).To(BeFalse())
	})

	It("serves defer_date_raw and defer_date_invalid for the defer-date grammar", func() {
		writeFile(
			tasksDir,
			"InvalidDefer",
			taskFrontmatter("status: next", "defer_date: 'not-a-date'"),
		)
		writeFile(tasksDir, "NullDefer", taskFrontmatter("status: next", "defer_date: null"))
		writeFile(tasksDir, "BareDefer", taskFrontmatter("status: next", "defer_date:"))
		writeFile(tasksDir, "DateDefer", taskFrontmatter("status: next", "defer_date: 2026-12-01"))
		writeFile(
			tasksDir,
			"ZoneLessDefer",
			taskFrontmatter("status: next", `defer_date: "2026-12-19T06:00:00"`),
		)
		writeFile(
			tasksDir,
			"ZoneLessDeferCEST",
			taskFrontmatter("status: next", `defer_date: "2026-07-01T06:00:00"`),
		)
		writeFile(tasksDir, "NoDefer", taskFrontmatter("status: next"))
		Expect(index.Build(ctx, store)).To(Succeed())

		invalid, found, _ := index.GetTask("InvalidDefer")
		Expect(found).To(BeTrue())
		Expect(invalid.DeferDate).To(BeNil())
		Expect(invalid.DeferDateRaw).To(Equal("not-a-date"))
		Expect(invalid.DeferDateInvalid).To(BeTrue())

		nullDefer, found, _ := index.GetTask("NullDefer")
		Expect(found).To(BeTrue())
		Expect(nullDefer.DeferDateRaw).To(Equal(""))
		Expect(nullDefer.DeferDateInvalid).To(BeFalse())

		bare, found, _ := index.GetTask("BareDefer")
		Expect(found).To(BeTrue())
		Expect(bare.DeferDateRaw).To(Equal(""))
		Expect(bare.DeferDateInvalid).To(BeFalse())

		dateDefer, found, _ := index.GetTask("DateDefer")
		Expect(found).To(BeTrue())
		Expect(dateDefer.DeferDateRaw).To(Equal("2026-12-01"))
		Expect(dateDefer.DeferDateInvalid).To(BeFalse())

		zoneLess, found, _ := index.GetTask("ZoneLessDefer")
		Expect(found).To(BeTrue())
		Expect(zoneLess.DeferDateRaw).To(Equal("2026-12-19T06:00:00"))
		Expect(zoneLess.DeferDateInvalid).To(BeFalse())
		Expect(zoneLess.DeferDate).NotTo(BeNil())
		Expect(zoneLess.DeferDate.Hour()).To(Equal(6))
		Expect(zoneLess.DeferDate.Minute()).To(Equal(0))

		zoneLessCEST, found, _ := index.GetTask("ZoneLessDeferCEST")
		Expect(found).To(BeTrue())
		Expect(zoneLessCEST.DeferDateRaw).To(Equal("2026-07-01T06:00:00"))
		Expect(zoneLessCEST.DeferDateInvalid).To(BeFalse())
		Expect(zoneLessCEST.DeferDate).NotTo(BeNil())
		Expect(zoneLessCEST.DeferDate.Hour()).To(Equal(6))
		Expect(zoneLessCEST.DeferDate.Minute()).To(Equal(0))

		noDefer, found, _ := index.GetTask("NoDefer")
		Expect(found).To(BeTrue())
		Expect(noDefer.DeferDateRaw).To(Equal(""))
		Expect(noDefer.DeferDateInvalid).To(BeFalse())
	})

	It("projects managed_by from both its scalar and its one-item list shape", func() {
		writeFile(
			tasksDir,
			"ScalarManaged",
			taskFrontmatter("status: next", "managed_by: '[[Topic A]]'"),
		)
		writeFile(
			tasksDir,
			"ListManaged",
			taskFrontmatter("status: next", "managed_by:\n    - '[[Topic B]]'"),
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		scalar, found, _ := index.GetTask("ScalarManaged")
		Expect(found).To(BeTrue())
		Expect(scalar.ManagedBy).NotTo(BeNil())
		Expect(*scalar.ManagedBy).To(Equal("[[Topic A]]"))

		list, found, _ := index.GetTask("ListManaged")
		Expect(found).To(BeTrue())
		Expect(list.ManagedBy).NotTo(BeNil())
		Expect(*list.ManagedBy).To(Equal("[[Topic B]]"))
	})

	It("counts one direct page read", func() {
		writeFile(tasksDir, "Alpha", taskFrontmatter("status: next"))
		_, err := store.ReadPage(ctx, vaultPath, "25 Tasks", "Alpha")
		Expect(err).To(BeNil())
		Expect(metrics.reads[vaultapi.FileReadKindRead]).To(Equal(int64(1)))
	})

	It("indexes goals with their themes", func() {
		writeFile(
			goalsDir,
			"A Goal",
			"---\npage_type: goal\nstatus: next\nphase: planning\nassignee: bborbe\npriority: 2\nthemes:\n    - '[[Leverage Autonomous Agents]]'\n---\n\nBody\n",
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		goals, warnings, _ := index.QueryGoals()
		Expect(warnings).To(Equal(0))
		Expect(goals).To(HaveLen(1))
		Expect(goals[0].Title).To(Equal("A Goal"))
		Expect(goals[0].Status).To(Equal("next"))
		Expect(goals[0].Phase).To(Equal("planning"))
		Expect(goals[0].Assignee).To(Equal("bborbe"))
		Expect(goals[0].Priority).To(Equal(2))
		Expect(goals[0].Themes).To(Equal([]string{"[[Leverage Autonomous Agents]]"}))
		Expect(goals[0].Vault).To(Equal("test"))

		goal, found, _ := index.GetGoal("A Goal")
		Expect(found).To(BeTrue())
		Expect(goal.ID).To(Equal("a-goal"))
	})

	It("carries a goal's topics and metrics_sessions and a topic's metrics_sessions", func() {
		topicsDir := filepath.Join(vaultPath, "23 Topics")
		Expect(os.MkdirAll(topicsDir, 0o700)).To(Succeed())
		writeFile(
			goalsDir,
			"Topic Goal",
			"---\npage_type: goal\nstatus: in_progress\ntopics:\n    - '[[Some Topic]]'\n    - '[[Other Topic]]'\nmetrics_sessions:\n    - session_id: g-one\n      started_at: x\n    - session_id: g-two\n      started_at: y\n---\n\nBody\n",
		)
		writeFile(
			topicsDir,
			"A Topic",
			"---\npage_type: topic\nstatus: in_progress\nmetrics_sessions:\n    - session_id: t-one\n      started_at: x\n---\n\nBody\n",
		)
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		storageConfig.TopicsDir = "23 Topics"
		topicStore := vaultapi.NewCountingPageStorage(
			storage.NewPageStorage(storageConfig),
			metrics,
		)
		topicIndex := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
			TopicsDir: "23 Topics",
		}, metrics)
		Expect(topicIndex.Build(ctx, topicStore)).To(Succeed())

		goal, found, _ := topicIndex.GetGoal("Topic Goal")
		Expect(found).To(BeTrue())
		Expect(goal.Topics).To(Equal([]string{"[[Some Topic]]", "[[Other Topic]]"}))
		Expect(goal.MetricsSessions).To(Equal([]string{"g-one", "g-two"}))

		topics, _, _ := topicIndex.QueryTopics()
		Expect(topics).To(HaveLen(1))
		Expect(topics[0].MetricsSessions).To(Equal([]string{"t-one"}))
	})

	It("carries a goal's stopped marker and stop_date", func() {
		writeFile(
			goalsDir,
			"Stopped Goal",
			"---\npage_type: goal\nstatus: in_progress\nstopped: true\nstop_date: 2026-11-29T12:00:00+01:00\n---\n\nBody\n",
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		goal, found, _ := index.GetGoal("Stopped Goal")
		Expect(found).To(BeTrue())
		Expect(goal.Stopped).To(BeTrue())
		Expect(goal.StopDate).NotTo(BeNil())
		Expect(goal.StopDate.Format("2006-01-02")).To(Equal("2026-11-29"))
	})

	It("carries a goal's flag_set_at", func() {
		writeFile(
			goalsDir,
			"Reflagged Goal",
			"---\npage_type: goal\nstatus: in_progress\nflag: true\nflag_set_by: operator\nflag_set_at: 2026-11-30T09:00:00+01:00\nstopped: true\nstop_date: 2026-11-29T12:00:00+01:00\n---\n\nBody\n",
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		goal, found, _ := index.GetGoal("Reflagged Goal")
		Expect(found).To(BeTrue())
		Expect(goal.FlagSetAt).NotTo(BeNil())
		Expect(goal.FlagSetAt.Format("2006-01-02")).To(Equal("2026-11-30"))
	})

	It("carries a task's stopped marker, stop_date and flag provenance", func() {
		writeFile(
			tasksDir,
			"Stopped Task",
			"---\nstatus: in_progress\nphase: execution\nflag: true\nflag_set_by: operator\nflag_set_at: \"2026-12-07T22:57:18.601591+01:00\"\nstopped: \"true\"\nstop_date: \"2026-12-07T22:51:49+01:00\"\n---\n\nBody\n",
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		task, found, _ := index.GetTask("stopped-task")
		Expect(found).To(BeTrue())
		Expect(task.Stopped).To(BeTrue())
		Expect(task.StopDate).NotTo(BeNil())
		Expect(task.StopDate.UTC().Format(time.RFC3339)).To(Equal("2026-12-07T21:51:49Z"))
		Expect(task.FlagSetBy).To(Equal("operator"))
		Expect(task.FlagSetAt).NotTo(BeNil())
		Expect(task.FlagSetAt.After(*task.StopDate)).To(BeTrue())
	})

	It("leaves a task's stopped marker false when the page declares none", func() {
		writeFile(
			tasksDir,
			"Open Task",
			"---\nstatus: in_progress\nphase: execution\n---\n\nBody\n",
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		task, found, _ := index.GetTask("open-task")
		Expect(found).To(BeTrue())
		Expect(task.Stopped).To(BeFalse())
		Expect(task.StopDate).To(BeNil())
		Expect(task.FlagSetBy).To(Equal(""))
		Expect(task.FlagSetAt).To(BeNil())
	})

	It("carries a task's cwd, managed_by, launcher and metrics session ids", func() {
		writeFile(
			tasksDir,
			"Spawning Task",
			"---\nstatus: in_progress\nphase: execution\n"+
				"cwd: /x\nmanaged_by: m\nlauncher: cc-private\n"+
				"metrics_sessions:\n"+
				"    - session_id: s-one\n      started_at: 2026-12-11T10:00:00+01:00\n"+
				"    - session_id: s-two\n      started_at: 2026-12-11T11:00:00+01:00\n"+
				"---\n\nBody\n",
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		task, found, _ := index.GetTask("spawning-task")
		Expect(found).To(BeTrue())
		Expect(task.Cwd).NotTo(BeNil())
		Expect(*task.Cwd).To(Equal("/x"))
		Expect(task.ManagedBy).NotTo(BeNil())
		Expect(*task.ManagedBy).To(Equal("m"))
		Expect(task.Launcher).NotTo(BeNil())
		Expect(*task.Launcher).To(Equal("cc-private"))
		// Both entries, in page order — a consumer resolving "which sessions
		// worked this row" needs the whole set, not the first or the last.
		Expect(task.MetricsSessions).To(Equal([]string{"s-one", "s-two"}))
	})

	It("leaves the four spawning fields empty when the page declares none", func() {
		writeFile(
			tasksDir,
			"Plain Task",
			"---\nstatus: in_progress\nphase: execution\n---\n\nBody\n",
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		task, found, _ := index.GetTask("plain-task")
		Expect(found).To(BeTrue())
		Expect(task.Cwd).To(BeNil())
		Expect(task.ManagedBy).To(BeNil())
		Expect(task.Launcher).To(BeNil())
		// [] rather than nil: the field must serialise as [] and never as null,
		// so a consumer can range over it without a nil check.
		Expect(task.MetricsSessions).NotTo(BeNil())
		Expect(task.MetricsSessions).To(BeEmpty())
	})

	It("carries a task's goal_loop, target and shipping fields", func() {
		writeFile(
			tasksDir,
			"Open Page Task",
			"---\nstatus: in_progress\nphase: execution\n"+
				"goal_loop: true\ntarget: local\nshipping: true\n"+
				"---\n\nBody\n",
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		task, found, _ := index.GetTask("open-page-task")
		Expect(found).To(BeTrue())
		Expect(task.GoalLoop).To(BeTrue())
		Expect(task.Target).NotTo(BeNil())
		Expect(*task.Target).To(Equal("local"))
		Expect(task.Shipping).To(BeTrue())
	})

	It("leaves a task's goal_loop, target and shipping empty when the page declares none", func() {
		writeFile(
			tasksDir,
			"Plain Open Page Task",
			"---\nstatus: in_progress\nphase: execution\n---\n\nBody\n",
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		task, found, _ := index.GetTask("plain-open-page-task")
		Expect(found).To(BeTrue())
		Expect(task.GoalLoop).To(BeFalse())
		Expect(task.Target).To(BeNil())
		Expect(task.Shipping).To(BeFalse())
	})

	It("reports a task's running key presence so an explicit false stays distinguishable", func() {
		writeFile(
			tasksDir,
			"Stood Down Task",
			"---\nstatus: in_progress\nphase: execution\nrunning: false\n---\n\nBody\n",
		)
		writeFile(
			tasksDir,
			"Unset Running Task",
			"---\nstatus: in_progress\nphase: execution\n---\n\nBody\n",
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		stopped, found, _ := index.GetTask("stood-down-task")
		Expect(found).To(BeTrue())
		Expect(stopped.Running).To(BeFalse())
		Expect(stopped.RunningSet).To(BeTrue())

		unset, found, _ := index.GetTask("unset-running-task")
		Expect(found).To(BeTrue())
		Expect(unset.Running).To(BeFalse())
		Expect(unset.RunningSet).To(BeFalse())
	})

	It("carries a task's approval record and card_id", func() {
		writeFile(
			tasksDir,
			"Approved Card Task",
			"---\nstatus: next\nphase: planning\napproved_by: operator\n"+
				"approved_at: \"2026-12-17T09:55:00+01:00\"\n"+
				"card_id: 0123456789abcdef0123456789abcdef\n---\n\nBody\n",
		)
		writeFile(
			tasksDir,
			"Unapproved Card Task",
			"---\nstatus: next\nphase: todo\n---\n\nBody\n",
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		approved, found, _ := index.GetTask("approved-card-task")
		Expect(found).To(BeTrue())
		Expect(approved.ApprovedBy).To(Equal("operator"))
		Expect(approved.ApprovedAt).To(Equal("2026-12-17T09:55:00+01:00"))
		Expect(approved.CardID).To(Equal("0123456789abcdef0123456789abcdef"))

		unapproved, found, _ := index.GetTask("unapproved-card-task")
		Expect(found).To(BeTrue())
		Expect(unapproved.ApprovedBy).To(BeEmpty())
		Expect(unapproved.ApprovedAt).To(BeEmpty())
		Expect(unapproved.CardID).To(BeEmpty())
	})

	It("carries a goal's and a topic's quiet_check_exempt and card_id", func() {
		topicsDir := filepath.Join(vaultPath, "23 Topics")
		Expect(os.MkdirAll(topicsDir, 0o700)).To(Succeed())
		writeFile(
			goalsDir,
			"Exempt Goal",
			"---\npage_type: goal\nstatus: in_progress\n"+
				"quiet_check_exempt: wake-counted\n"+
				"card_id: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n---\n\nBody\n",
		)
		writeFile(
			topicsDir,
			"Exempt Topic",
			"---\npage_type: topic\nstatus: in_progress\n"+
				"quiet_check_exempt: \"wake-counted\"\n"+
				"card_id: bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\n---\n\nBody\n",
		)
		writeFile(
			goalsDir,
			"Plain Goal",
			"---\npage_type: goal\nstatus: in_progress\n---\n\nBody\n",
		)
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		storageConfig.TopicsDir = "23 Topics"
		topicStore := vaultapi.NewCountingPageStorage(
			storage.NewPageStorage(storageConfig),
			metrics,
		)
		topicIndex := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
			TopicsDir: "23 Topics",
		}, metrics)
		Expect(topicIndex.Build(ctx, topicStore)).To(Succeed())

		goal, found, _ := topicIndex.GetGoal("Exempt Goal")
		Expect(found).To(BeTrue())
		Expect(goal.QuietCheckExempt).To(Equal("wake-counted"))
		Expect(goal.CardID).To(Equal("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"))

		plain, found, _ := topicIndex.GetGoal("Plain Goal")
		Expect(found).To(BeTrue())
		Expect(plain.QuietCheckExempt).To(BeEmpty())
		Expect(plain.CardID).To(BeEmpty())

		topics, _, _ := topicIndex.QueryTopics()
		Expect(topics).To(HaveLen(1))
		Expect(topics[0].QuietCheckExempt).To(Equal("wake-counted"))
		Expect(topics[0].CardID).To(Equal("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"))
	})

	It("carries a task's topics, reapproved_at and manager_at_approval", func() {
		writeFile(
			tasksDir,
			"Topics Approval Task",
			"---\nstatus: next\nphase: planning\n"+
				"topics:\n  - '[[Some Topic]]'\n  - '[[Other Topic]]'\n"+
				"reapproved_at: \"2026-12-18T08:00:00+01:00\"\n"+
				"manager_at_approval: some-goal--goal\n"+
				"repo: $HOME/code/some-repo\n---\n\nBody\n",
		)
		writeFile(
			tasksDir,
			"Plain Task",
			"---\nstatus: next\nphase: todo\n---\n\nBody\n",
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		task, found, _ := index.GetTask("topics-approval-task")
		Expect(found).To(BeTrue())
		Expect(task.Topics).To(Equal([]string{"[[Some Topic]]", "[[Other Topic]]"}))
		Expect(task.ReapprovedAt).To(Equal("2026-12-18T08:00:00+01:00"))
		Expect(task.ManagerAtApproval).To(Equal("some-goal--goal"))
		Expect(task.Repo).To(Equal("$HOME/code/some-repo"))

		plain, found, _ := index.GetTask("plain-task")
		Expect(found).To(BeTrue())
		Expect(plain.Topics).NotTo(BeNil())
		Expect(plain.Topics).To(BeEmpty())
		Expect(plain.ReapprovedAt).To(BeEmpty())
		Expect(plain.ManagerAtApproval).To(BeEmpty())
		Expect(plain.Repo).To(BeEmpty())
	})

	It("carries a goal's and a topic's manager_launcher", func() {
		topicsDir := filepath.Join(vaultPath, "23 Topics")
		Expect(os.MkdirAll(topicsDir, 0o700)).To(Succeed())
		writeFile(
			goalsDir,
			"Launcher Goal",
			"---\npage_type: goal\nstatus: in_progress\nmanager_launcher: manager-x\n---\n\nBody\n",
		)
		writeFile(
			topicsDir,
			"Launcher Topic",
			"---\npage_type: topic\nstatus: in_progress\nmanager_launcher: manager-y\n---\n\nBody\n",
		)
		writeFile(
			goalsDir,
			"Plain Launcher Goal",
			"---\npage_type: goal\nstatus: in_progress\n---\n\nBody\n",
		)
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		storageConfig.TopicsDir = "23 Topics"
		topicStore := vaultapi.NewCountingPageStorage(
			storage.NewPageStorage(storageConfig),
			metrics,
		)
		topicIndex := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
			TopicsDir: "23 Topics",
		}, metrics)
		Expect(topicIndex.Build(ctx, topicStore)).To(Succeed())

		goal, found, _ := topicIndex.GetGoal("Launcher Goal")
		Expect(found).To(BeTrue())
		Expect(goal.ManagerLauncher).To(Equal("manager-x"))

		plain, found, _ := topicIndex.GetGoal("Plain Launcher Goal")
		Expect(found).To(BeTrue())
		Expect(plain.ManagerLauncher).To(BeEmpty())

		topics, _, _ := topicIndex.QueryTopics()
		Expect(topics).To(HaveLen(1))
		Expect(topics[0].ManagerLauncher).To(Equal("manager-y"))
	})

	It("carries a topic's page_type and leaves a page declaring none empty", func() {
		topicsDir := filepath.Join(vaultPath, "23 Topics")
		Expect(os.MkdirAll(topicsDir, 0o700)).To(Succeed())
		writeFile(
			topicsDir,
			"Typed Topic",
			"---\npage_type: topic\nstatus: in_progress\n---\n\nBody\n",
		)
		writeFile(
			topicsDir,
			"Plain Topic",
			"---\nstatus: in_progress\n---\n\nBody\n",
		)
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		storageConfig.TopicsDir = "23 Topics"
		topicStore := vaultapi.NewCountingPageStorage(
			storage.NewPageStorage(storageConfig),
			metrics,
		)
		topicIndex := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
			TopicsDir: "23 Topics",
		}, metrics)
		Expect(topicIndex.Build(ctx, topicStore)).To(Succeed())

		topics, _, _ := topicIndex.QueryTopics()
		byTitle := map[string]vaultapi.TopicItem{}
		for _, topic := range topics {
			byTitle[topic.Title] = topic
		}
		Expect(byTitle["Typed Topic"].PageType).To(Equal("topic"))
		Expect(byTitle["Plain Topic"].PageType).To(BeEmpty())
	})

	It("leaves a goal's stopped marker false when the page declares none", func() {
		writeFile(
			goalsDir,
			"Open Goal",
			"---\npage_type: goal\nstatus: in_progress\n---\n\nBody\n",
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		goal, found, _ := index.GetGoal("Open Goal")
		Expect(found).To(BeTrue())
		Expect(goal.Stopped).To(BeFalse())
		Expect(goal.StopDate).To(BeNil())
	})

	It("serves the running field on task and goal projections", func() {
		writeFile(
			tasksDir,
			"Running Task",
			"---\nstatus: in_progress\nphase: execution\nrunning: true\n---\n\nBody\n",
		)
		writeFile(
			tasksDir,
			"Idle Task",
			"---\nstatus: in_progress\nphase: execution\nrunning: false\n---\n\nBody\n",
		)
		writeFile(
			goalsDir,
			"Running Goal",
			"---\npage_type: goal\nstatus: in_progress\nrunning: true\n---\n\nBody\n",
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		runningTask, found, _ := index.GetTask("running-task")
		Expect(found).To(BeTrue())
		Expect(runningTask.Running).To(BeTrue())

		idleTask, found, _ := index.GetTask("idle-task")
		Expect(found).To(BeTrue())
		Expect(idleTask.Running).To(BeFalse())

		runningGoal, found, _ := index.GetGoal("Running Goal")
		Expect(found).To(BeTrue())
		Expect(runningGoal.Running).To(BeTrue())
	})

	It("carries a goal's jira key and leaves it nil when the page declares none", func() {
		writeFile(
			goalsDir,
			"Keyed Goal",
			"---\npage_type: goal\nstatus: next\njira: BRO-22521\n---\n\nBody\n",
		)
		writeFile(
			goalsDir,
			"Unkeyed Goal",
			"---\npage_type: goal\nstatus: next\n---\n\nBody\n",
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		goals, warnings, _ := index.QueryGoals()
		Expect(warnings).To(Equal(0))
		Expect(goals).To(HaveLen(2))

		byTitle := map[string]vaultapi.GoalItem{}
		for _, g := range goals {
			byTitle[g.Title] = g
		}
		// A goal's ticket must be readable from this projection: the card badges
		// from it, and a title that does not lead with the key carries nothing to
		// fall back to.
		Expect(byTitle["Keyed Goal"].Jira).NotTo(BeNil())
		Expect(*byTitle["Keyed Goal"].Jira).To(Equal("BRO-22521"))
		// Nil, not empty: the wire serves the key as null so a consumer can tell
		// "this goal declares no ticket" from "this build has no such field".
		Expect(byTitle["Unkeyed Goal"].Jira).To(BeNil())
	})

	It("counts open tasks per frontmatter stage and task_type, refreshing on every build", func() {
		writeFile(
			tasksDir,
			"Alpha",
			taskFrontmatter("status: in_progress", "task_type: pr-review", "stage: prod"),
		)
		writeFile(
			tasksDir,
			"Beta",
			taskFrontmatter("status: next", "task_type: pr-review", "stage: prod"),
		)
		writeFile(
			tasksDir,
			"Gamma",
			taskFrontmatter("status: completed", "task_type: pr-review", "stage: prod"),
		)
		writeFile(
			tasksDir,
			"Delta",
			taskFrontmatter("status: aborted", "task_type: pr-review", "stage: dev"),
		)
		writeFile(
			tasksDir,
			"Epsilon",
			taskFrontmatter(
				"status: in_progress",
				"task_type: github-release",
				"stage: dev",
				"assignee: github-releaser-agent",
			),
		)
		writeFile(tasksDir, "Zeta", taskFrontmatter("status: in_progress", "stage: prod"))
		writeFile(
			tasksDir,
			"Eta",
			taskFrontmatter("phase: execution", "task_type: pr-review", "stage: dev"),
		)
		writeFile(
			tasksDir,
			"Theta",
			taskFrontmatter("status: in_progress", "task_type: pr-review", `stage: ""`),
		)
		writeFile(tasksDir, "Iota", taskFrontmatter("status: in_progress", "task_type: pr-review"))
		// Kappa carries a claimed job, Lambda a written-back PR state, and Mu
		// neither: the two new labels must separate all three.
		writeFile(
			tasksDir,
			"Kappa",
			taskFrontmatter(
				"status: in_progress",
				"task_type: pr-review",
				"stage: prod",
				"current_job: pr-reviewer-agent-123",
				"pr_state: open",
				"assignee: bborbe",
			),
		)
		writeFile(
			tasksDir,
			"Lambda",
			taskFrontmatter(
				"status: in_progress",
				"task_type: pr-review",
				"stage: prod",
				`current_job: ""`,
				"pr_state: merged",
				// An explicitly empty assignee collapses to the same empty value as an
				// absent one — the sentinel is applied at the gauge, not here.
				`assignee: ""`,
			),
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		// completed and aborted are excluded; a task with no stage, no task_type,
		// no phase or no status line still counts as open, under the matching
		// unknown bucket. Eta carries phase: execution and no status line.
		Expect(metrics.openTasks).To(Equal(map[vaultapi.OpenTaskKey]int{
			{
				Stage:    "prod",
				TaskType: "pr-review",
				Phase:    "unknown",
				JobState: vaultapi.JobNone,
				PRState:  vaultapi.PRStateUnknown,
			}: 2, // Alpha, Beta — neither a job nor a sweep-observed PR
			{
				Stage:    "prod",
				TaskType: "unknown",
				Phase:    "unknown",
				JobState: vaultapi.JobNone,
				PRState:  vaultapi.PRStateUnknown,
			}: 1, // Zeta — no task_type
			{
				Stage:    "dev",
				TaskType: "github-release",
				Phase:    "unknown",
				JobState: vaultapi.JobNone,
				PRState:  vaultapi.PRStateUnknown,
				Assignee: "github-releaser-agent",
			}: 1, // Epsilon — named owner carried raw
			{
				Stage:    "dev",
				TaskType: "pr-review",
				Phase:    "execution",
				JobState: vaultapi.JobNone,
				PRState:  vaultapi.PRStateUnknown,
			}: 1, // Eta — no status line
			{
				Stage:    "unknown",
				TaskType: "pr-review",
				Phase:    "unknown",
				JobState: vaultapi.JobNone,
				PRState:  vaultapi.PRStateUnknown,
			}: 2, // Theta empty stage, Iota missing
			{
				Stage:    "prod",
				TaskType: "pr-review",
				Phase:    "unknown",
				JobState: vaultapi.JobRunning,
				PRState:  "open",
				Assignee: "bborbe",
			}: 1, // Kappa — claimed job, PR open, named owner
			{
				Stage:    "prod",
				TaskType: "pr-review",
				Phase:    "unknown",
				JobState: vaultapi.JobNone,
				PRState:  "merged",
			}: 1, // Lambda — empty current_job, PR merged
		}))
		Expect(metrics.setCalls).To(Equal(1))
	})
})

var _ = Describe("Readiness", func() {
	var (
		ctx       context.Context
		vaultPath string
		store     storage.PageStorage
		metrics   *testMetrics
	)

	newIndex := func(staleAfter time.Duration) *vaultapi.Index {
		return vaultapi.NewIndex(vaultapi.Config{
			VaultPath:  vaultPath,
			VaultName:  "test",
			TasksDir:   "25 Tasks",
			GoalsDir:   "24 Goals",
			StaleAfter: staleAfter,
		}, metrics)
	}

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-readiness-test")
		Expect(err).To(BeNil())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "25 Tasks"), 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())

		metrics = &testMetrics{reads: map[string]int64{}}
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		store = vaultapi.NewCountingPageStorage(
			storage.NewPageStorage(storageConfig),
			metrics,
		)
	})

	AfterEach(func() {
		Expect(os.RemoveAll(vaultPath)).To(Succeed())
	})

	It("is not ready before the first build", func() {
		Expect(newIndex(5 * time.Minute).Readiness().Ready).To(BeFalse())
	})

	It("is ready while the tree is verified and freshly fetched", func() {
		writeFetchHead(vaultPath, time.Now())
		index := newIndex(5 * time.Minute)
		Expect(index.Build(ctx, store)).To(Succeed())
		index.Verify()

		readiness := index.Readiness()
		Expect(readiness.Ready).To(BeTrue())
		Expect(readiness.IndexAgeSeconds).To(BeNumerically("<=", 1))
		Expect(readiness.TreeAgeSeconds).NotTo(BeNil())
		Expect(*readiness.TreeAgeSeconds).To(BeNumerically("<=", 1))
	})

	It("is not ready when the tree has not been fetched inside the window", func() {
		// The index is fresh — the loop is verifying every tick — and the pod is
		// still not ready, because the tree it indexes stopped being refreshed.
		writeFetchHead(vaultPath, time.Now().Add(-2*time.Hour))
		index := newIndex(5 * time.Minute)
		Expect(index.Build(ctx, store)).To(Succeed())
		index.Verify()

		readiness := index.Readiness()
		Expect(readiness.Ready).To(BeFalse())
		Expect(readiness.IndexAgeSeconds).To(BeNumerically("<=", 1))
		Expect(*readiness.TreeAgeSeconds).To(BeNumerically(">=", 7199))
	})

	It("reports a null tree age when the tree carries no fetch to measure", func() {
		index := newIndex(5 * time.Minute)
		Expect(index.Build(ctx, store)).To(Succeed())
		index.Verify()

		readiness := index.Readiness()
		Expect(readiness.Ready).To(BeTrue())
		Expect(readiness.TreeAgeSeconds).To(BeNil())
	})

	It("reports the index as lagging once the repository moves past the built head", func() {
		// A real repository on disk: ResolveHead shells out to git, and the lag is
		// defined against what git reports, so a fixture without one cannot express it.
		initGitRepo(vaultPath)
		writeFile(filepath.Join(vaultPath, "25 Tasks"), "Alpha", taskFrontmatter(
			"status: in_progress",
			"phase: execution",
			"task_identifier: 11111111-1111-1111-1111-111111111111",
		))
		commitAll(vaultPath, "seed")

		index := newIndex(0)
		Expect(index.Build(ctx, store)).To(Succeed())

		// Nothing has moved yet: the index is level with the repository.
		level := index.Readiness()
		Expect(level.RepoHead).NotTo(BeEmpty())
		Expect(level.RepoHead).To(Equal(level.Head))
		Expect(level.IndexLagging).To(BeFalse())

		// A commit the index has not read. This is the state that made a landed
		// write look like a lost one: the value is in git and the index still serves
		// the old row.
		writeFile(filepath.Join(vaultPath, "25 Tasks"), "Beta", taskFrontmatter(
			"status: next",
			"phase: todo",
			"task_identifier: 22222222-2222-2222-2222-222222222222",
		))
		commitAll(vaultPath, "second")

		lagging := index.Readiness()
		Expect(lagging.IndexLagging).To(BeTrue())
		Expect(lagging.RepoHead).NotTo(Equal(lagging.Head))
		Expect(lagging.RepoHead).NotTo(BeEmpty())
		// Ready stays true on purpose: a lagging index still serves reads, and
		// flipping it would report the pod down on every ordinary rebuild window.
		// The caller is told by IndexLagging, not by a red light.
		Expect(lagging.IndexAgeSeconds).To(BeNumerically("<=", 1))
	})

	It("is not ready after a failed rebuild, and recovers on the next good one", func() {
		writeFile(filepath.Join(vaultPath, "25 Tasks"), "Alpha", taskFrontmatter(
			"status: in_progress",
			"phase: execution",
			"task_identifier: 11111111-1111-1111-1111-111111111111",
		))
		index := newIndex(0)
		Expect(index.Build(ctx, store)).To(Succeed())
		Expect(index.Readiness().Ready).To(BeTrue())

		Expect(os.RemoveAll(filepath.Join(vaultPath, "25 Tasks"))).To(Succeed())
		Expect(index.Build(ctx, store)).NotTo(Succeed())

		Expect(index.Readiness().Ready).To(BeFalse())
		Expect(index.Built()).To(BeFalse())
		// The read path keeps serving the last good index rather than emptying.
		items, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(1))

		Expect(os.MkdirAll(filepath.Join(vaultPath, "25 Tasks"), 0o700)).To(Succeed())
		Expect(index.Build(ctx, store)).To(Succeed())
		Expect(index.Readiness().Ready).To(BeTrue())
	})

	It("leaves the staleness rule off when StaleAfter is zero", func() {
		writeFetchHead(vaultPath, time.Now().Add(-48*time.Hour))
		index := newIndex(0)
		Expect(index.Build(ctx, store)).To(Succeed())
		Expect(index.Readiness().Ready).To(BeTrue())
	})
})

var _ = Describe("FetchAge", func() {
	It("reports unknown when the tree carries no FETCH_HEAD", func() {
		vaultPath, err := os.MkdirTemp("", "vault-api-fetch-age-test")
		Expect(err).To(BeNil())
		defer func() {
			Expect(os.RemoveAll(vaultPath)).To(Succeed())
		}()

		_, known := vaultapi.FetchAge(vaultPath)
		Expect(known).To(BeFalse())
	})

	It("reports the age of the last fetch", func() {
		vaultPath, err := os.MkdirTemp("", "vault-api-fetch-age-test")
		Expect(err).To(BeNil())
		defer func() {
			Expect(os.RemoveAll(vaultPath)).To(Succeed())
		}()
		writeFetchHead(vaultPath, time.Now().Add(-90*time.Second))

		age, known := vaultapi.FetchAge(vaultPath)
		Expect(known).To(BeTrue())
		Expect(age).To(BeNumerically("~", 90, 5))
	})
})

type testMetrics struct {
	mu                      sync.Mutex
	reads                   map[string]int64
	openTasks               map[vaultapi.OpenTaskKey]int
	setCalls                int
	writeStalled            bool
	archiveUnreadablePages  int
	archiveNonterminalPages int
}

func (m *testMetrics) AddFileReads(kind string, count int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads[kind] += count
}

func (m *testMetrics) SetOpenTasks(counts map[vaultapi.OpenTaskKey]int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.setCalls++
	m.openTasks = counts
}

func (m *testMetrics) SetGitRestWriteStalled(stalled bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.writeStalled = stalled
}

func (m *testMetrics) SetArchiveUnreadablePages(count int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.archiveUnreadablePages = count
}

func (m *testMetrics) SetArchiveNonterminalPages(count int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.archiveNonterminalPages = count
}

func taskFrontmatter(lines ...string) string {
	body := "---\n"
	for _, line := range lines {
		body += line + "\n"
	}
	return body + "---\n\nBody\n"
}

func writeFile(dir, name, content string) {
	Expect(os.WriteFile(filepath.Join(dir, name+".md"), []byte(content), 0o600)).To(Succeed())
}

// initGitRepo makes vaultPath a real repository so ResolveHead can read a head.
func initGitRepo(vaultPath string) {
	runGit(vaultPath, "init", "-q")
	runGit(vaultPath, "config", "user.email", "test@local")
	runGit(vaultPath, "config", "user.name", "test")
}

// commitAll stages everything and commits, giving the repository a new head.
func commitAll(vaultPath, message string) {
	runGit(vaultPath, "add", "-A")
	runGit(vaultPath, "commit", "-qm", message)
}

func runGit(vaultPath string, args ...string) {
	cmd := exec.Command("git", append([]string{"-C", vaultPath}, args...)...)
	out, err := cmd.CombinedOutput()
	Expect(err).To(BeNil(), "git %v: %s", args, string(out))
}

// writeFetchHead gives the test vault a fetch heartbeat at the given time, which
// is what FetchAge measures. The content is irrelevant — only the mtime is read.
func writeFetchHead(vaultPath string, fetchedAt time.Time) {
	Expect(os.MkdirAll(filepath.Join(vaultPath, ".git"), 0o700)).To(Succeed())
	path := filepath.Join(vaultPath, ".git", "FETCH_HEAD")
	Expect(
		os.WriteFile(
			path,
			[]byte("0000000000000000000000000000000000000000\t\tbranch 'main'\n"),
			0o600,
		),
	).To(Succeed())
	Expect(os.Chtimes(path, fetchedAt, fetchedAt)).To(Succeed())
}

// initAndCommit makes vaultPath a real git repository and commits everything in
// it, so a build can export the commit instead of reading the working tree.
func initAndCommit(vaultPath, message string) {
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", vaultPath}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))
	}
	run("init", "-q")
	// Persist a local identity: later commitAll calls in the same repo run
	// without GIT_* identity env vars, and a CI runner has no global git identity.
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "test")
	run("add", "-A")
	run("commit", "-q", "-m", message)
}

// writeHead gives the test vault a git HEAD that ResolveHead can read, pointing
// at refs/heads/master and carrying the given short SHA.
func writeHead(vaultPath, sha string) {
	gitDir := filepath.Join(vaultPath, ".git")
	Expect(os.MkdirAll(filepath.Join(gitDir, "refs", "heads"), 0o700)).To(Succeed())
	Expect(os.WriteFile(
		filepath.Join(gitDir, "HEAD"),
		[]byte("ref: refs/heads/master\n"),
		0o600,
	)).To(Succeed())
	Expect(os.WriteFile(
		filepath.Join(gitDir, "refs", "heads", "master"),
		[]byte(sha+"\n"),
		0o600,
	)).To(Succeed())
}

// headMovingStorage moves the vault's HEAD on the first page read, simulating
// git-rest checking out a new commit while the index is reading the working tree.
type headMovingStorage struct {
	storage.PageStorage
	vaultPath string
	newHead   string
	moved     sync.Once
}

func (s *headMovingStorage) ReadPage(
	ctx context.Context,
	vaultPath string,
	pagesDir string,
	name string,
) (*domain.Page, error) {
	s.moved.Do(func() {
		writeHead(s.vaultPath, s.newHead)
	})
	return s.PageStorage.ReadPage(ctx, vaultPath, pagesDir, name)
}

// contentWritingStorage rewrites one page on the first read, without touching
// HEAD — the shape of git-rest writing files before it moves the ref.
type contentWritingStorage struct {
	storage.PageStorage
	path    string
	content string
	written sync.Once
}

func (s *contentWritingStorage) touch() {
	s.written.Do(func() {
		Expect(os.WriteFile(s.path, []byte(s.content), 0o600)).To(Succeed())
	})
}

func (s *contentWritingStorage) ListPages(
	ctx context.Context,
	vaultPath string,
	pagesDir string,
) ([]*domain.Page, error) {
	s.touch()
	return s.PageStorage.ListPages(ctx, vaultPath, pagesDir)
}

func (s *contentWritingStorage) ReadPage(
	ctx context.Context,
	vaultPath string,
	pagesDir string,
	name string,
) (*domain.Page, error) {
	s.touch()
	return s.PageStorage.ReadPage(ctx, vaultPath, pagesDir, name)
}
