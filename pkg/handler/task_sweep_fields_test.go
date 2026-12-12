// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/handler"
)

// The sweep gate's three fields must read the same from the list as from the
// page itself, or the ported sweep silently changes its stall verdicts.
//
// The record endpoint serves `{id, title, frontmatter, body}` and derives none
// of these fields, so the comparison is against the record's RAW material: the
// list row's `progress_hash` must equal the hash of the record's `body`, its
// `met` the tally of that same body, and its `declared_wait` the record's
// frontmatter value. Comparing against a second copy of the derivation would
// pass however wrong the derivation is — the failure mode this spec exists to
// rule out.
var _ = Describe("Sweep fields on the task list", func() {
	const secret = "test-secret"

	var (
		ctx    context.Context
		router http.Handler
	)

	// newVault writes tasks as filename -> page source (frontmatter block plus
	// body) and builds the router over them.
	newVault := func(tasks map[string]string) {
		root := GinkgoT().TempDir()
		tasksDir := filepath.Join(root, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(root, "24 Goals"), 0o700)).To(Succeed())
		for title, source := range tasks {
			Expect(os.WriteFile(
				filepath.Join(tasksDir, title+".md"),
				[]byte(source),
				0o600,
			)).To(Succeed())
		}
		config := storage.DefaultConfig()
		config.TasksDir = "25 Tasks"
		config.GoalsDir = "24 Goals"
		store := storage.NewPageStorage(config)
		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: root,
			VaultName: "private-personal",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, fakeMetrics{})
		Expect(index.Build(ctx, store)).To(Succeed())
		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, 12, 12, 12, 0, 0, 0, time.UTC))
		router = handler.NewHandler(
			ctx, index, store, secret, root, "25 Tasks", "private-personal",
			&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
		)
	}

	call := func(path string, target any) {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("X-Gateway-Secret", secret)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		Expect(recorder.Code).To(Equal(http.StatusOK), "GET %s: %s", path, recorder.Body)
		Expect(json.Unmarshal(recorder.Body.Bytes(), target)).To(Succeed())
	}

	type listRow struct {
		ID           string `json:"id"`
		Title        string `json:"title"`
		ProgressHash string `json:"progress_hash"`
		Met          string `json:"met"`
		DeclaredWait string `json:"declared_wait"`
	}
	type listBody struct {
		Items []listRow `json:"items"`
		Total int       `json:"total"`
	}
	type recordBody struct {
		ID          string         `json:"id"`
		Frontmatter map[string]any `json:"frontmatter"`
		Body        string         `json:"body"`
	}

	// listRowFor returns the one list row carrying title, failing when the row is
	// absent — an empty match would otherwise make every assertion below vacuous.
	listRowFor := func(title string) listRow {
		var body listBody
		call("/api/v1/tasks?vault=private-personal", &body)
		for _, item := range body.Items {
			if item.Title == title {
				return item
			}
		}
		Fail("no list row titled " + title + " among " + strconv.Itoa(body.Total) + " rows")
		return listRow{}
	}

	// assertParity checks one task's list row against its own record.
	assertParity := func(title string) {
		row := listRowFor(title)
		Expect(row.ID).NotTo(BeEmpty(), "list row %q carries no id", title)

		var record recordBody
		call("/api/v1/tasks/"+row.ID, &record)

		Expect(row.ProgressHash).To(Equal(vaultapi.ProgressHash(record.Body)),
			"progress_hash of %q disagrees with the hash of its own body", title)
		Expect(row.Met).To(Equal(vaultapi.CheckboxCount(record.Body, "")),
			"met of %q disagrees with the tally of its own body", title)

		// declared_wait is frontmatter, so the record serves it as a raw value;
		// the list serves it verbatim.
		raw, _ := record.Frontmatter["declared_wait"].(string)
		Expect(row.DeclaredWait).To(Equal(raw),
			"declared_wait of %q disagrees with its own frontmatter", title)
	}

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("serves the same progress hash, tally and declared wait as the page itself", func() {
		newVault(map[string]string{
			"Sweep Subject": "---\nstatus: in_progress\nphase: execution\ntask_identifier: 11111111-1111-4111-8111-111111111111\ndeclared_wait: waiting on the gateway grant\n---\n\n" +
				"# Progress\n\n- 2026-12-01: filed\n- 2026-12-02: planned\n\n# Tasks\n\n- [x] one\n- [ ] two\n- [/] three\n",
		})

		assertParity("Sweep Subject")

		// Pin the values themselves, not only their agreement: a build that
		// computed both sides from the wrong section would agree with itself.
		row := listRowFor("Sweep Subject")
		Expect(row.ProgressHash).To(Equal("1b1314c4ba26ee24"), "progress hash is pinned")
		Expect(row.Met).To(Equal("1/3"), "tally is 1 ticked of 3")
		Expect(row.DeclaredWait).To(Equal("waiting on the gateway grant"))
	})

	It("serves the empty-section hash and the em-dash tally for a page with neither", func() {
		newVault(map[string]string{
			"Bare Subject": "---\nstatus: in_progress\nphase: execution\ntask_identifier: 22222222-2222-4222-8222-222222222222\n---\n\nNo sections here.\n",
		})

		assertParity("Bare Subject")

		row := listRowFor("Bare Subject")
		Expect(
			row.ProgressHash,
		).To(Equal("e3b0c44298fc1c14"), "absent section hashes the empty string")
		Expect(row.Met).To(Equal("—"), "a page with no boxes reads an em dash")
		Expect(row.DeclaredWait).To(BeEmpty())
	})
})
