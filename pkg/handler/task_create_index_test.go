// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/domain"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/gitrest"
	"github.com/bborbe/vault-api/pkg/handler"
)

// diskWriter writes the file where a real git-rest client would, so the read
// path serves exactly what the write path stored. The package's fakeWriter only
// records calls, which cannot show whether a read after a write resolves.
type diskWriter struct {
	vaultPath string
	writes    []string
	err       error
}

func (d *diskWriter) WriteFile(_ context.Context, path string, content []byte) error {
	if d.err != nil {
		return d.err
	}
	absolute := filepath.Join(d.vaultPath, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(absolute), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(absolute, content, 0o600); err != nil {
		return err
	}
	d.writes = append(d.writes, path)
	return nil
}

func (d *diskWriter) DeleteFile(_ context.Context, path string) error {
	if d.err != nil {
		return d.err
	}
	absolute := filepath.Join(d.vaultPath, filepath.FromSlash(path))
	if err := os.Remove(absolute); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (d *diskWriter) ListFiles(_ context.Context, glob string) ([]string, error) {
	if d.err != nil {
		return nil, d.err
	}
	var files []string
	err := filepath.WalkDir(
		d.vaultPath,
		func(p string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(d.vaultPath, p)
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
		},
	)
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	return files, nil
}

var _ gitrest.Client = (*diskWriter)(nil)

// The create and the write that follows it are one unit of work for every
// caller that addresses a task by the identifier it just created — the
// executor's probe publishes create-task and update-frontmatter back to back.
// These specs pin that pair: no index rebuild runs between the create and the
// read, because a rebuild is exactly what the read path must not depend on.
var _ = Describe("Create then address the created task", func() {
	const secret = "test-secret"

	var (
		ctx       context.Context
		vaultPath string
		tasksDir  string
		index     *vaultapi.Index
		writer    *diskWriter
		router    http.Handler
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-create-index")
		Expect(err).To(BeNil())
		tasksDir = filepath.Join(vaultPath, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())

		index = vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, fakeMetrics{})
		// Build the empty vault once so the archive is scanned and ready; the
		// create-then-address specs below still run no rebuild after the create.
		Expect(index.Build(ctx, newTestStore())).To(Succeed())

		writer = &diskWriter{vaultPath: vaultPath}
		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, 11, 9, 12, 0, 0, 0, time.UTC))
		router = handler.NewHandler(
			ctx, index, newTestStore(), secret, vaultPath, "25 Tasks", "test", writer, clock,
			&recordingPublisher{}, &fakeRefClient{}, nil,
		)
	})

	AfterEach(func() {
		Expect(os.RemoveAll(vaultPath)).To(Succeed())
	})

	call := func(method, path, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		request.Header.Set("X-Gateway-Secret", secret)
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}

	decode := func(recorder *httptest.ResponseRecorder) map[string]any {
		var body map[string]any
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		return body
	}

	It("resolves the created task by identifier, and accepts the write that follows it", func() {
		created := call(
			http.MethodPost,
			"/api/v1/tasks",
			`{"title":"probe-alpha","frontmatter":`+
				`{"task_identifier":"probe-1","status":"in_progress","phase":"planning"}}`,
		)
		Expect(created.Code).To(Equal(http.StatusCreated))
		Expect(writer.writes).To(HaveLen(1))

		// Deliberately no index.Build here: the point is that the create is
		// readable without waiting for the next HEAD-driven rebuild.
		read := call(http.MethodGet, "/api/v1/tasks/probe-1", "")
		Expect(read.Code).To(Equal(http.StatusOK))
		Expect(decode(read)["title"]).To(Equal("probe-alpha"))

		patched := call(
			http.MethodPatch,
			"/api/v1/tasks/probe-1",
			`{"trigger_count":0,"current_job":"","job_started_at":""}`,
		)
		Expect(patched.Code).To(Equal(http.StatusOK))
		frontmatter, ok := decode(patched)["frontmatter"].(map[string]any)
		Expect(ok).To(BeTrue(), "the response carries the frontmatter as an object")
		Expect(frontmatter["trigger_count"]).To(BeNumerically("==", 0))
		Expect(frontmatter["current_job"]).To(Equal(""))
	})

	It("resolves a reopened terminal task by identifier", func() {
		Expect(os.WriteFile(
			filepath.Join(tasksDir, "probe-alpha.md"),
			[]byte("---\ntask_identifier: probe-1\nstatus: completed\n---\nold\n"),
			0o600,
		)).To(Succeed())
		// The index is deliberately NOT built over this file. A create whose
		// identifier the index already carries is refused as task_exists, so the
		// reopen branch is reachable exactly while the index has not caught up with
		// the tree — the same window a create-then-address pair lives in.

		reopened := call(
			http.MethodPost,
			"/api/v1/tasks",
			`{"title":"probe-alpha","reopen":"terminal","frontmatter":`+
				`{"task_identifier":"probe-1","status":"in_progress","phase":"planning"}}`,
		)
		Expect(reopened.Code).To(Equal(http.StatusOK))
		Expect(decode(reopened)["reopened"]).To(Equal(true))

		read := call(http.MethodGet, "/api/v1/tasks/probe-1", "")
		Expect(read.Code).To(Equal(http.StatusOK))
		frontmatter, ok := decode(read)["frontmatter"].(map[string]any)
		Expect(ok).To(BeTrue(), "the read carries the frontmatter as an object")
		Expect(frontmatter["status"]).To(Equal("in_progress"))
	})

	It("still answers 404 for an identifier no create produced", func() {
		created := call(
			http.MethodPost,
			"/api/v1/tasks",
			`{"title":"probe-alpha","frontmatter":`+
				`{"task_identifier":"probe-1","status":"in_progress","phase":"planning"}}`,
		)
		Expect(created.Code).To(Equal(http.StatusCreated))

		// Indexing the create must not turn the read path lenient: an identifier
		// nothing carries is still a miss, which is what lets a genuine
		// "task not found" stay a failure rather than becoming a silent success.
		missing := call(http.MethodGet, "/api/v1/tasks/never-created", "")
		Expect(missing.Code).To(Equal(http.StatusNotFound))
		Expect(decode(missing)["error"]).To(Equal("not_found"))

		missingPatch := call(
			http.MethodPatch, "/api/v1/tasks/never-created", `{"trigger_count":0}`,
		)
		Expect(missingPatch.Code).To(Equal(http.StatusNotFound))
	})
})

// UpsertTask's replace branch is the one that can leak a stale lookup key or a
// stale filter-set membership, and no create exercises it (a second create for
// the same title is refused before the index is touched). It is pinned here
// directly against the index.
var _ = Describe("Index.UpsertTask", func() {
	var (
		ctx       context.Context
		vaultPath string
		index     *vaultapi.Index
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-upsert")
		Expect(err).To(BeNil())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())
		index = vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, fakeMetrics{})
	})

	AfterEach(func() {
		Expect(os.RemoveAll(vaultPath)).To(Succeed())
	})

	page := func(status string) *domain.Page {
		return domain.NewPage(
			map[string]any{"task_identifier": "probe-1", "status": status},
			domain.FileMetadata{
				Name:     "probe-alpha",
				FilePath: filepath.Join(vaultPath, "25 Tasks", "probe-alpha.md"),
			},
			domain.Content("---\ntask_identifier: probe-1\nstatus: "+status+"\n---\nbody\n"),
		)
	}

	It(
		"replaces the entry instead of adding a second one, and drops the stale set membership",
		func() {
			index.UpsertTask(ctx, page("in_progress"))
			index.UpsertTask(ctx, page("completed"))

			task, found, _ := index.GetTask("probe-1")
			Expect(found).To(BeTrue())
			Expect(task.Status).To(Equal("completed"))

			every, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
			Expect(every).To(HaveLen(1), "the same page must not be indexed twice")

			stillOpen, _, _ := index.QueryTasks(context.Background(),
				vaultapi.TaskFilter{Statuses: []string{"in_progress"}},
			)
			Expect(stillOpen).To(BeEmpty(),
				"the replaced entry's old status must leave the filter set")
		},
	)

	It(
		"clears one warning, not one per lookup key, when a previously invalid page becomes valid",
		func() {
			// Two invalid pages, and a title whose name differs from its slug, so the
			// expected count (1) is distinguishable from both alternatives: a per-key
			// decrement would land on 0, and a title that slugifies to itself would make
			// name and slug the same key, leaving only one to remove either way. The
			// unrelated page is what makes the arithmetic visible — without it the
			// `taskWarnings > 0` clamp hides an over-decrement at zero.
			Expect(os.MkdirAll(filepath.Join(vaultPath, "25 Tasks"), 0o700)).To(Succeed())
			for _, name := range []string{"Probe Alpha", "Unrelated"} {
				Expect(os.WriteFile(
					filepath.Join(vaultPath, "25 Tasks", name+".md"),
					[]byte("no frontmatter at all\n"),
					0o600,
				)).To(Succeed())
			}
			Expect(index.Build(ctx, newTestStore())).To(Succeed())
			Expect(index.Readiness().Warnings).To(Equal(2))

			index.UpsertTask(ctx, domain.NewPage(
				map[string]any{"task_identifier": "probe-1", "status": "in_progress"},
				domain.FileMetadata{
					Name:     "Probe Alpha",
					FilePath: filepath.Join(vaultPath, "25 Tasks", "Probe Alpha.md"),
				},
				domain.Content("---\ntask_identifier: probe-1\nstatus: in_progress\n---\nbody\n"),
			))

			// buildTasks records the page under its name AND its slug but counts the
			// warning once, so a per-key decrement would take two off and report 0.
			Expect(index.Readiness().Warnings).To(Equal(1),
				"one page's warning cleared; the unrelated page's remains")
		},
	)

	It("refuses a page the full build would exclude", func() {
		// A page with an unknown status is excluded by buildTasks. The write path
		// must not admit it, or the two indexing paths would disagree about what is
		// addressable — and a created task would be resolvable by an API that would
		// not list it.
		index.UpsertTask(ctx, page("nonsense"))
		_, found, _ := index.GetTask("probe-1")
		Expect(found).To(BeFalse())
	})

	It("describes a page exactly as a full Build of the same file does", func() {
		// Divergence between the incremental and full indexing paths is the failure
		// mode this change exists to prevent, so the two are compared field by field.
		// UpdatedAt is excluded on purpose: the incremental path stamps the injected
		// clock while a Build reads the file's mtime, and only UpdatedSince filtering
		// consumes it.
		const body = "---\ntask_identifier: probe-1\nstatus: in_progress\n" +
			"phase: planning\nassignee: agent-a\ngoals:\n  - '[[A Goal]]'\n---\nbody\n"
		Expect(os.MkdirAll(filepath.Join(vaultPath, "25 Tasks"), 0o700)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(vaultPath, "25 Tasks", "Probe Alpha.md"), []byte(body), 0o600,
		)).To(Succeed())

		index.UpsertTask(ctx, domain.NewPage(
			map[string]any{
				"task_identifier": "probe-1",
				"status":          "in_progress",
				"phase":           "planning",
				"assignee":        "agent-a",
				"goals":           []any{"[[A Goal]]"},
			},
			domain.FileMetadata{
				Name:     "Probe Alpha",
				FilePath: filepath.Join(vaultPath, "25 Tasks", "Probe Alpha.md"),
			},
			domain.Content(body),
		))
		upserted, found, _ := index.GetTask("probe-1")
		Expect(found).To(BeTrue())

		Expect(index.Build(ctx, newTestStore())).To(Succeed())
		built, found, _ := index.GetTask("probe-1")
		Expect(found).To(BeTrue())

		upserted.UpdatedAt = nil
		built.UpdatedAt = nil
		Expect(upserted).To(Equal(built),
			"an incrementally indexed task must be indistinguishable from a built one")
	})

	It(
		"re-points a shared identifier to the last remaining owner and drops a changed identifier's key",
		func() {
			// UpsertTask replaces by path, so a path-preserving replace keeps the title
			// (the page name) and can change the task identifier. Two pages sharing one
			// task_identifier share the byID key, and the full build lets the last one
			// win. Replacing the last owner with a new identifier must re-point the
			// shared key to the remaining owner, and replacing that one too must drop
			// the key instead of leaving it addressable.
			pageFor := func(name, id string) *domain.Page {
				return domain.NewPage(
					map[string]any{"task_identifier": id, "status": "in_progress"},
					domain.FileMetadata{
						Name:     name,
						FilePath: filepath.Join(vaultPath, "25 Tasks", name+".md"),
					},
					domain.Content("---\ntask_identifier: "+id+
						"\nstatus: in_progress\n---\nbody\n"),
				)
			}
			index.UpsertTask(ctx, pageFor("Alpha", "shared-id"))
			index.UpsertTask(ctx, pageFor("Bravo", "shared-id"))

			task, found, _ := index.GetTask("shared-id")
			Expect(found).To(BeTrue())
			Expect(task.Title).To(Equal("Bravo"), "the last task with the identifier owns the key")

			index.UpsertTask(ctx, pageFor("Bravo", "unique-2"))
			task, found, _ = index.GetTask("shared-id")
			Expect(found).To(BeTrue())
			Expect(task.Title).To(Equal("Alpha"), "the remaining owner keeps the shared key")
			renamed, found, _ := index.GetTask("unique-2")
			Expect(found).To(BeTrue())
			Expect(renamed.Title).To(Equal("Bravo"))
			all, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
			Expect(all).To(HaveLen(2), "the same page must not be indexed twice")

			index.UpsertTask(ctx, pageFor("Alpha", "unique-1"))
			_, found, _ = index.GetTask("shared-id")
			Expect(found).To(BeFalse(), "no task carries the old identifier any more")
			final, found, _ := index.GetTask("unique-1")
			Expect(found).To(BeTrue())
			Expect(final.Title).To(Equal("Alpha"))
		},
	)

	It("keeps a shared identifier on a later task when an earlier owner is replaced", func() {
		// The full build registers tasks in slice order, so the last task carrying a
		// shared key owns it. Replacing an earlier owner with a row that still
		// carries the same key must not steal the key from the later owner.
		pageFor := func(name, id string) *domain.Page {
			return domain.NewPage(
				map[string]any{"task_identifier": id, "status": "in_progress"},
				domain.FileMetadata{
					Name:     name,
					FilePath: filepath.Join(vaultPath, "25 Tasks", name+".md"),
				},
				domain.Content("---\ntask_identifier: "+id+
					"\nstatus: in_progress\n---\nbody\n"),
			)
		}
		index.UpsertTask(ctx, pageFor("Alpha", "shared-id"))
		index.UpsertTask(ctx, pageFor("Bravo", "shared-id"))
		task, found, _ := index.GetTask("shared-id")
		Expect(found).To(BeTrue())
		Expect(task.Title).To(Equal("Bravo"))

		index.UpsertTask(ctx, pageFor("Alpha", "shared-id"))
		task, found, _ = index.GetTask("shared-id")
		Expect(found).To(BeTrue())
		Expect(task.Title).To(Equal("Bravo"),
			"replacing the earlier owner must not steal the shared key from the later one")
	})
})
