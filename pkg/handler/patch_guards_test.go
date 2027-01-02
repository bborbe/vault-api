// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/handler"
)

// Guard tests for the collapsed PATCH/DELETE path: each guard asserts the named
// 4xx code and that nothing was written.
var _ = Describe("Patch and delete guards", func() {
	const secret = "test-secret"

	var (
		ctx       context.Context
		vaultPath string
		tasksDir  string
		index     *vaultapi.Index
		writer    *fakeWriter
		router    http.Handler
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-guards")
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

		writer = &fakeWriter{}
		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, time.October, 23, 12, 0, 0, 0, time.UTC))

		router = handler.NewHandler(
			ctx, index, newTestStore(), secret, vaultPath, "25 Tasks", "test",
			writer, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
		)
	})

	AfterEach(func() {
		Expect(os.RemoveAll(vaultPath)).To(Succeed())
	})

	store := func() storage.PageStorage {
		config := storage.DefaultConfig()
		config.TasksDir = "25 Tasks"
		config.GoalsDir = "24 Goals"
		return storage.NewPageStorage(config)
	}

	seed := func(frontmatter, body string) {
		content := "---\n" + frontmatter + "task_identifier: " + taskIdentifier + "\n---\n" + body
		Expect(
			os.WriteFile(filepath.Join(tasksDir, "Alpha.md"), []byte(content), 0o600),
		).To(Succeed())
		Expect(index.Build(ctx, store())).To(Succeed())
	}

	call := func(method, path, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		request.Header.Set("X-Gateway-Secret", secret)
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}

	decode := func(r *httptest.ResponseRecorder) map[string]any {
		var body map[string]any
		_ = json.Unmarshal(r.Body.Bytes(), &body)
		return body
	}

	taskPath := "/api/v1/tasks/" + taskIdentifier

	It("writes flag provenance on a flag PATCH", func() {
		seed("status: in_progress\nphase: execution\n", taskBody)
		recorder := call(http.MethodPatch, taskPath, `{"flag":true}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).To(ContainSubstring("flag_set_by: operator"))
	})

	It("refuses overwriting a live session UUID", func() {
		seed(
			"status: in_progress\nphase: execution\nclaude_session_id: 11111111-1111-1111-1111-111111111111\n",
			taskBody,
		)
		recorder := call(
			http.MethodPatch,
			taskPath,
			`{"claude_session_id":"22222222-2222-2222-2222-222222222222"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusConflict))
		Expect(decode(recorder)["error"]).To(Equal("session_uuid_immutable"))
		Expect(writer.calls).To(BeEmpty())
	})

	It("refuses a past defer date", func() {
		seed("status: in_progress\nphase: execution\n", taskBody)
		recorder := call(http.MethodPatch, taskPath, `{"defer_date":"2020-01-01"}`)
		Expect(recorder.Code).To(Equal(http.StatusConflict))
		Expect(decode(recorder)["error"]).To(Equal("defer_date_required"))
		Expect(writer.calls).To(BeEmpty())
	})

	It("refuses status completed while a Success Criteria box is open", func() {
		seed("status: in_progress\nphase: execution\n", "# Success Criteria\n\n- [ ] open\n")
		recorder := call(http.MethodPatch, taskPath, `{"status":"completed"}`)
		Expect(recorder.Code).To(Equal(http.StatusConflict))
		Expect(decode(recorder)["error"]).To(Equal("complete_gate_failed"))
		Expect(writer.calls).To(BeEmpty())
	})

	It("allows status completed when the gate is satisfied", func() {
		seed(
			"status: in_progress\nphase: execution\n",
			"# Success Criteria\n\n- [x] done\n\n# Results\n\nevidence\n",
		)
		recorder := call(http.MethodPatch, taskPath, `{"status":"completed"}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(writer.calls).To(HaveLen(1))
	})

	It(
		"allows an agent task with no Success Criteria section to complete without an evidence section",
		func() {
			seed(
				"status: in_progress\nphase: ai_review\ntask_type: pr-review\n",
				"## Review\n\nverdict approve\n",
			)
			recorder := call(http.MethodPatch, taskPath, `{"status":"completed"}`)
			Expect(recorder.Code).To(Equal(http.StatusOK))
			Expect(writer.calls).To(HaveLen(1))
		},
	)

	It("still refuses an agent task with an open Success Criteria box", func() {
		seed(
			"status: in_progress\nphase: execution\ntask_type: pr-review\n",
			"# Success Criteria\n\n- [ ] open\n",
		)
		recorder := call(http.MethodPatch, taskPath, `{"status":"completed"}`)
		Expect(recorder.Code).To(Equal(http.StatusConflict))
		Expect(decode(recorder)["error"]).To(Equal("complete_gate_failed"))
		Expect(writer.calls).To(BeEmpty())
	})

	It(
		"still refuses a human page with no Success Criteria section and no evidence section",
		func() {
			seed("status: in_progress\nphase: execution\n", "just some notes\n")
			recorder := call(http.MethodPatch, taskPath, `{"status":"completed"}`)
			Expect(recorder.Code).To(Equal(http.StatusConflict))
			Expect(decode(recorder)["error"]).To(Equal("complete_gate_failed"))
			Expect(writer.calls).To(BeEmpty())
		},
	)

	It("allows the controller result PATCH to complete an agent task with body and status", func() {
		seed(
			"status: in_progress\nphase: ai_review\ntask_type: pr-review\nassignee: pr-reviewer-agent\n",
			"## Plan\n\nplan\n",
		)
		recorder := call(
			http.MethodPatch,
			taskPath,
			`{"status":"completed","phase":"done","last_result_status":"done","current_job":"","assignee":"pr-reviewer-agent","trigger_count":2,"trigger_scope":"ai_review:9ba0f185","body":"## Plan\n\nplan\n\n## Review\n\nverdict approve\n"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).To(ContainSubstring("status: completed"))
		Expect(writer.calls[0].content).To(ContainSubstring("## Review"))
	})

	It("refuses a TDR decision field on a generic PATCH", func() {
		seed("type: Trading Decision Record\nstatus: in_progress\n", taskBody)
		recorder := call(http.MethodPatch, taskPath, `{"selected_option":"x"}`)
		Expect(recorder.Code).To(Equal(http.StatusConflict))
		Expect(decode(recorder)["error"]).To(Equal("tdr_decision_is_boss_only"))
		Expect(writer.calls).To(BeEmpty())
	})

	It("refuses a bare session clear without reset", func() {
		seed(
			"status: in_progress\nphase: execution\nclaude_session_id: 11111111-1111-1111-1111-111111111111\n",
			taskBody,
		)
		recorder := call(http.MethodDelete, taskPath+"/fields/claude_session_id", "")
		Expect(recorder.Code).To(Equal(http.StatusConflict))
		Expect(decode(recorder)["error"]).To(Equal("session_reset_required"))
		Expect(writer.calls).To(BeEmpty())
	})

	It("allows a session clear with reset", func() {
		seed(
			"status: in_progress\nphase: execution\nclaude_session_id: 11111111-1111-1111-1111-111111111111\n",
			taskBody,
		)
		recorder := call(http.MethodDelete, taskPath+"/fields/claude_session_id?reset=true", "")
		Expect(recorder.Code).To(Equal(http.StatusNoContent))
		Expect(writer.calls).To(HaveLen(1))
		// A cleared key is removed, not rewritten to null — `claude_session_id: null`
		// would leave the key present, which is not the same as having no session.
		Expect(writer.calls[0].content).ToNot(ContainSubstring("claude_session_id:"))
	})
	It("writes the executor's spawn patch with the session host", func() {
		seed("status: in_progress\nphase: execution\n", taskBody)
		recorder := call(
			http.MethodPatch,
			taskPath,
			`{"claude_session_id":"33333333-3333-3333-3333-333333333333","claude_session_host":"k8s/nukedev","current_job":"job-1","job_started_at":"2027-01-02T10:00:00Z"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).To(ContainSubstring("claude_session_host: k8s/nukedev"))
		Expect(writer.calls[0].content).To(ContainSubstring("current_job: job-1"))
		Expect(writer.calls[0].content).To(ContainSubstring("job_started_at:"))
	})

	It("drops the old host when the id changes without one", func() {
		seed(
			"status: in_progress\nphase: execution\nclaude_session_id: Display Name\nclaude_session_host: k8s/nukeprod\n",
			taskBody,
		)
		recorder := call(
			http.MethodPatch,
			taskPath,
			`{"claude_session_id":"33333333-3333-3333-3333-333333333333"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).NotTo(ContainSubstring("claude_session_host"))
	})

	It("drops the host when the id is blanked, whatever the request names", func() {
		seed(
			"status: in_progress\nphase: execution\nclaude_session_id: Display Name\nclaude_session_host: burn\n",
			taskBody,
		)
		recorder := call(
			http.MethodPatch,
			taskPath,
			`{"claude_session_id":"","claude_session_host":"burn"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).NotTo(ContainSubstring("claude_session_host"))
	})

	It("keeps the host when the same id is written again", func() {
		seed(
			"status: in_progress\nphase: execution\nclaude_session_id: 11111111-1111-1111-1111-111111111111\nclaude_session_host: burn\n",
			taskBody,
		)
		recorder := call(
			http.MethodPatch,
			taskPath,
			`{"claude_session_id":"11111111-1111-1111-1111-111111111111"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).To(ContainSubstring("claude_session_host: burn"))
	})

	It("clears the host with the session", func() {
		seed(
			"status: in_progress\nphase: execution\nclaude_session_id: 11111111-1111-1111-1111-111111111111\nclaude_session_host: burn\n",
			taskBody,
		)
		recorder := call(http.MethodDelete, taskPath+"/fields/claude_session_id?reset=true", "")
		Expect(recorder.Code).To(Equal(http.StatusNoContent))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).NotTo(ContainSubstring("claude_session"))
	})

	DescribeTable(
		"never leaves a host that describes no session",
		func(frontmatter, body string) {
			seed("status: in_progress\nphase: execution\n"+frontmatter, taskBody)
			recorder := call(http.MethodPatch, taskPath, body)
			Expect(recorder.Code).To(Equal(http.StatusOK))
			Expect(writer.calls).To(HaveLen(1))
			Expect(writer.calls[0].content).NotTo(ContainSubstring("claude_session_host"))
		},
		Entry(
			"blank host",
			"claude_session_id: 11111111-1111-1111-1111-111111111111\nclaude_session_host: burn\n",
			`{"claude_session_host":"","priority":2}`,
		),
		Entry(
			"null host",
			"claude_session_id: 11111111-1111-1111-1111-111111111111\nclaude_session_host: burn\n",
			`{"claude_session_host":null,"priority":2}`,
		),
		Entry("host on a page without a session", "",
			`{"claude_session_host":"burn","priority":2}`),
	)

	It("removes a stray host when the session is reset", func() {
		seed("status: in_progress\nphase: execution\nclaude_session_host: burn\n", taskBody)
		recorder := call(http.MethodDelete, taskPath+"/fields/claude_session_id?reset=true", "")
		Expect(recorder.Code).To(Equal(http.StatusNoContent))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).NotTo(ContainSubstring("claude_session_host"))
	})

	It("admits claude_session_started on the PATCH path", func() {
		seed("status: in_progress\nphase: execution\n", taskBody)
		recorder := call(
			http.MethodPatch,
			taskPath,
			`{"claude_session_started":"2026-12-10T00:00:00Z"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(writer.calls).To(HaveLen(1))
	})
	It("refuses to clear a non-clearable field", func() {
		seed("status: in_progress\nphase: execution\n", taskBody)
		recorder := call(http.MethodDelete, taskPath+"/fields/status", "")
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		Expect(decode(recorder)["error"]).To(Equal("field_not_clearable"))
		Expect(writer.calls).To(BeEmpty())
	})

	It("clears the running bit", func() {
		seed("status: in_progress\nphase: execution\nrunning: true\n", taskBody)
		recorder := call(http.MethodDelete, taskPath+"/fields/running", "")
		Expect(recorder.Code).To(Equal(http.StatusNoContent))
		Expect(writer.calls).To(HaveLen(1))
		// The rendered file, not the status code: a 204 that left the key in
		// place would pass a status-only assertion and change nothing.
		Expect(writer.calls[0].content).ToNot(ContainSubstring("running:"))
	})

	It("clears a stale planned_date on defer", func() {
		seed(
			"status: in_progress\nphase: todo\nplanned_date: \"2026-12-21\"\n"+
				"defer_date: \"2026-12-23\"\n",
			taskBody,
		)
		recorder := call(http.MethodDelete, taskPath+"/fields/planned_date", "")
		Expect(recorder.Code).To(Equal(http.StatusNoContent))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).ToNot(ContainSubstring("planned_date:"))
		Expect(writer.calls[0].content).To(ContainSubstring("defer_date:"))
		Expect(writer.calls[0].content).To(ContainSubstring("status: in_progress"))
	})

	It("clears the flag and its provenance in one write", func() {
		seed(
			"status: completed\nphase: done\nflag: true\n"+
				"flag_set_by: operator\nflag_set_at: \"2026-12-10T00:00:00Z\"\n",
			taskBody,
		)
		recorder := call(http.MethodDelete, taskPath+"/fields/flag", "")
		Expect(recorder.Code).To(Equal(http.StatusNoContent))
		Expect(writer.calls).To(HaveLen(1))
		// The three keys describe one act: a cleared flag with provenance left
		// behind would attribute a writer to a flag that is no longer set.
		Expect(writer.calls[0].content).ToNot(ContainSubstring("flag:"))
		Expect(writer.calls[0].content).ToNot(ContainSubstring("flag_set_by:"))
		Expect(writer.calls[0].content).ToNot(ContainSubstring("flag_set_at:"))
		Expect(writer.calls[0].content).To(ContainSubstring("status: completed"))
	})

	It("refuses a standalone provenance clear under a truthy flag", func() {
		seed(
			"status: in_progress\nphase: execution\nflag: true\nflag_set_by: operator\n",
			taskBody,
		)
		recorder := call(http.MethodDelete, taskPath+"/fields/flag_set_by", "")
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		Expect(decode(recorder)["error"]).To(Equal("field_not_clearable"))
		Expect(writer.calls).To(BeEmpty())
	})

	It("clears provenance once no flag remains", func() {
		seed("status: in_progress\nphase: execution\nflag_set_by: operator\n", taskBody)
		recorder := call(http.MethodDelete, taskPath+"/fields/flag_set_by", "")
		Expect(recorder.Code).To(Equal(http.StatusNoContent))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).ToNot(ContainSubstring("flag_set_by:"))
	})

	It("answers a clear of an already-absent key without writing", func() {
		seed("status: in_progress\nphase: execution\n", taskBody)
		recorder := call(http.MethodDelete, taskPath+"/fields/flag_set_by", "")
		Expect(recorder.Code).To(Equal(http.StatusNoContent))
		Expect(writer.calls).To(BeEmpty())
	})

	It("refuses a null session overwrite", func() {
		seed(
			"status: in_progress\nphase: execution\nclaude_session_id: 11111111-1111-1111-1111-111111111111\n",
			taskBody,
		)
		recorder := call(http.MethodPatch, taskPath, `{"claude_session_id":""}`)
		Expect(recorder.Code).To(Equal(http.StatusConflict))
		Expect(decode(recorder)["error"]).To(Equal("session_uuid_immutable"))
		Expect(writer.calls).To(BeEmpty())
	})

	It("gates completion on a replacement body", func() {
		seed(
			"status: in_progress\nphase: execution\n",
			"# Success Criteria\n\n- [x] done\n\n# Results\n\nevidence\n",
		)
		recorder := call(
			http.MethodPatch,
			taskPath,
			`{"body":"# Success Criteria\n\n- [ ] open\n","status":"completed"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusConflict))
		Expect(decode(recorder)["error"]).To(Equal("complete_gate_failed"))
	})
	It("allows clearing a defer date", func() {
		seed("status: in_progress\nphase: execution\ndefer_date: \"2030-01-01\"\n", taskBody)
		recorder := call(http.MethodPatch, taskPath, `{"defer_date":""}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(writer.calls).To(HaveLen(1))
	})

	It("allows hold when the file already carries a defer date", func() {
		seed("status: in_progress\nphase: execution\ndefer_date: \"2030-01-01\"\n", taskBody)
		recorder := call(http.MethodPatch, taskPath, `{"status":"hold"}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).To(ContainSubstring("status: hold"))
		Expect(writer.calls[0].content).To(ContainSubstring("defer_date"))
	})
})
