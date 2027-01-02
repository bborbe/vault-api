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

const goalIdentifier = "22222222-2222-2222-2222-222222222222"

// Goal/topic write-route tests: PATCH allowlist + enum validation + guards,
// approve (with the task approve guards), DELETE field.
var _ = Describe("Entity write routes", func() {
	const secret = "test-secret"

	var (
		ctx       context.Context
		vaultPath string
		goalsDir  string
		topicsDir string
		index     *vaultapi.Index
		writer    *fakeWriter
		router    http.Handler
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-entity")
		Expect(err).To(BeNil())
		goalsDir = filepath.Join(vaultPath, "24 Goals")
		topicsDir = filepath.Join(vaultPath, "23 Topics")
		Expect(os.MkdirAll(goalsDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(topicsDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "25 Tasks"), 0o700)).To(Succeed())

		index = vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath, VaultName: "test",
			TasksDir: "25 Tasks", GoalsDir: "24 Goals", TopicsDir: "23 Topics",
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

	seedGoal := func(frontmatter string) {
		content := "---\n" + frontmatter + "goal_identifier: " + goalIdentifier + "\n---\n\nBody\n"
		Expect(
			os.WriteFile(filepath.Join(goalsDir, "Goal.md"), []byte(content), 0o600),
		).To(Succeed())
		Expect(index.Build(ctx, store())).To(Succeed())
	}

	seedTopic := func(frontmatter string) {
		content := "---\n" + frontmatter + "---\n\nBody\n"
		Expect(
			os.WriteFile(filepath.Join(topicsDir, "Topic.md"), []byte(content), 0o600),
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

	goalPath := "/api/v1/goals/" + goalIdentifier
	topicPath := "/api/v1/topics/topic"

	It("patches a goal status", func() {
		seedGoal("status: next\n")
		recorder := call(http.MethodPatch, goalPath, `{"status":"in_progress"}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).To(ContainSubstring("status: in_progress"))
	})

	It("patches a topic status", func() {
		seedTopic("status: next\n")
		recorder := call(http.MethodPatch, topicPath, `{"status":"in_progress"}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(writer.calls).To(HaveLen(1))
	})

	// `running` is the board's liveness bit, and vault-ui's RunGoal/RunTopic sets it
	// on every start. Both kinds must accept it. The persisted frontmatter is
	// asserted as well as the status code: a 200 that dropped the key would read as
	// admitted while leaving the row un-runnable.
	It("patches running on a goal", func() {
		seedGoal("status: next\n")
		recorder := call(http.MethodPatch, goalPath, `{"running":true}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).To(ContainSubstring("running: true"))
	})

	// The topic spec sends the board's own shape. GoalSet/TopicSet pass the value
	// as the string "true" (vault-ui pkg/mutations/goals.go), which persists quoted
	// — so a bool-only spec would prove a shape the producer never emits.
	It("patches running on a topic", func() {
		seedTopic("status: next\n")
		recorder := call(http.MethodPatch, topicPath, `{"running":"true"}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).To(ContainSubstring(`running: "true"`))
	})

	It("refuses a non-allowlisted goal field", func() {
		seedGoal("status: next\n")
		recorder := call(http.MethodPatch, goalPath, `{"task_identifier":"x"}`)
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		Expect(decode(recorder)["error"]).To(Equal("unknown_field"))
		Expect(writer.calls).To(BeEmpty())
	})

	It("refuses flag_set_by on a goal", func() {
		seedGoal("status: next\n")
		recorder := call(http.MethodPatch, goalPath, `{"flag_set_by":"operator"}`)
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		Expect(decode(recorder)["error"]).To(Equal("unknown_field"))
		Expect(writer.calls).To(BeEmpty())
	})

	It("refuses an unknown goal status", func() {
		seedGoal("status: next\n")
		recorder := call(http.MethodPatch, goalPath, `{"status":"bogus"}`)
		Expect(recorder.Code).To(Equal(http.StatusUnprocessableEntity))
		Expect(decode(recorder)["error"]).To(Equal("unknown_status"))
		Expect(writer.calls).To(BeEmpty())
	})

	It("allows hold when the goal carries a defer date", func() {
		seedGoal("status: next\ndefer_date: \"2030-01-01\"\n")
		recorder := call(http.MethodPatch, goalPath, `{"status":"hold"}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).To(ContainSubstring("status: hold"))
		Expect(writer.calls[0].content).To(ContainSubstring("defer_date"))
	})

	It("refuses a session overwrite on a goal", func() {
		seedGoal("status: next\nclaude_session_id: 11111111-1111-1111-1111-111111111111\n")
		recorder := call(
			http.MethodPatch,
			goalPath,
			`{"claude_session_id":"33333333-3333-3333-3333-333333333333"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusConflict))
		Expect(decode(recorder)["error"]).To(Equal("session_uuid_immutable"))
		Expect(writer.calls).To(BeEmpty())
	})

	It("refuses a bare session clear on a goal", func() {
		seedGoal("status: next\nclaude_session_id: 11111111-1111-1111-1111-111111111111\n")
		recorder := call(http.MethodDelete, goalPath+"/fields/claude_session_id", "")
		Expect(recorder.Code).To(Equal(http.StatusConflict))
		Expect(decode(recorder)["error"]).To(Equal("session_reset_required"))
	})

	It("clears a goal session with reset", func() {
		seedGoal("status: next\nclaude_session_id: 11111111-1111-1111-1111-111111111111\n")
		recorder := call(http.MethodDelete, goalPath+"/fields/claude_session_id?reset=true", "")
		Expect(recorder.Code).To(Equal(http.StatusNoContent))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).ToNot(ContainSubstring("claude_session_id:"))
	})

	It("writes a session and its host on a goal", func() {
		seedGoal("status: next\n")
		recorder := call(
			http.MethodPatch,
			goalPath,
			`{"claude_session_id":"33333333-3333-3333-3333-333333333333","claude_session_host":"burn"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).To(ContainSubstring("claude_session_host: burn"))
	})

	It("drops a goal's old host when the id changes without one", func() {
		seedGoal(
			"status: next\nclaude_session_id: Display Name\nclaude_session_host: k8s/nukeprod\n",
		)
		recorder := call(
			http.MethodPatch,
			goalPath,
			`{"claude_session_id":"33333333-3333-3333-3333-333333333333"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(writer.calls[0].content).To(ContainSubstring("33333333-3333-3333-3333-333333333333"))
		Expect(writer.calls[0].content).NotTo(ContainSubstring("claude_session_host"))
	})

	It("clears a goal's host with its session", func() {
		seedGoal(
			"status: next\nclaude_session_id: 11111111-1111-1111-1111-111111111111\nclaude_session_host: burn\n",
		)
		recorder := call(http.MethodDelete, goalPath+"/fields/claude_session_id?reset=true", "")
		Expect(recorder.Code).To(Equal(http.StatusNoContent))
		Expect(writer.calls[0].content).NotTo(ContainSubstring("claude_session"))
	})

	It("writes a session and its host on a topic", func() {
		seedTopic("status: next\n")
		recorder := call(
			http.MethodPatch,
			topicPath,
			`{"claude_session_id":"33333333-3333-3333-3333-333333333333","claude_session_host":"burn"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).To(ContainSubstring("claude_session_host: burn"))
	})

	It("drops a topic's old host when the id changes without one", func() {
		seedTopic(
			"status: next\nclaude_session_id: Display Name\nclaude_session_host: k8s/nukeprod\n",
		)
		recorder := call(
			http.MethodPatch,
			topicPath,
			`{"claude_session_id":"33333333-3333-3333-3333-333333333333"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(writer.calls[0].content).To(ContainSubstring("33333333-3333-3333-3333-333333333333"))
		Expect(writer.calls[0].content).NotTo(ContainSubstring("claude_session_host"))
	})

	It("clears a topic's host with its session", func() {
		seedTopic(
			"status: next\nclaude_session_id: 11111111-1111-1111-1111-111111111111\nclaude_session_host: burn\n",
		)
		recorder := call(http.MethodDelete, topicPath+"/fields/claude_session_id?reset=true", "")
		Expect(recorder.Code).To(Equal(http.StatusNoContent))
		Expect(writer.calls[0].content).NotTo(ContainSubstring("claude_session"))
	})

	It("clears a goal's running bit", func() {
		seedGoal("status: in_progress\nrunning: true\n")
		recorder := call(http.MethodDelete, goalPath+"/fields/running", "")
		Expect(recorder.Code).To(Equal(http.StatusNoContent))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).ToNot(ContainSubstring("running:"))
	})

	It("clears a goal's flag and its provenance", func() {
		seedGoal(
			"status: in_progress\nflag: true\n" +
				"flag_set_by: operator\nflag_set_at: \"2026-12-10T00:00:00Z\"\n",
		)
		recorder := call(http.MethodDelete, goalPath+"/fields/flag", "")
		Expect(recorder.Code).To(Equal(http.StatusNoContent))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).ToNot(ContainSubstring("flag:"))
		Expect(writer.calls[0].content).ToNot(ContainSubstring("flag_set_by:"))
		Expect(writer.calls[0].content).ToNot(ContainSubstring("flag_set_at:"))
	})

	It("refuses a standalone goal provenance clear under a truthy flag", func() {
		seedGoal("status: in_progress\nflag: true\nflag_set_by: operator\n")
		recorder := call(http.MethodDelete, goalPath+"/fields/flag_set_by", "")
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		Expect(decode(recorder)["error"]).To(Equal("field_not_clearable"))
		Expect(writer.calls).To(BeEmpty())
	})

	It("clears goal provenance once no flag remains", func() {
		seedGoal("status: in_progress\nflag_set_by: operator\n")
		recorder := call(http.MethodDelete, goalPath+"/fields/flag_set_by", "")
		Expect(recorder.Code).To(Equal(http.StatusNoContent))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).ToNot(ContainSubstring("flag_set_by:"))
	})

	It("answers a clear of an already-absent goal key without writing", func() {
		seedGoal("status: in_progress\n")
		recorder := call(http.MethodDelete, goalPath+"/fields/flag_set_by", "")
		Expect(recorder.Code).To(Equal(http.StatusNoContent))
		Expect(writer.calls).To(BeEmpty())
	})

	It("clears a goal's defer_date", func() {
		seedGoal("status: in_progress\ndefer_date: \"2026-12-23\"\n")
		recorder := call(http.MethodDelete, goalPath+"/fields/defer_date", "")
		Expect(recorder.Code).To(Equal(http.StatusNoContent))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).ToNot(ContainSubstring("defer_date:"))
	})

	It("clears a topic's due_date", func() {
		seedTopic("status: in_progress\ndue_date: \"2026-12-31\"\n")
		recorder := call(http.MethodDelete, topicPath+"/fields/due_date", "")
		Expect(recorder.Code).To(Equal(http.StatusNoContent))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).ToNot(ContainSubstring("due_date:"))
	})

	It("clears a topic's flag and its provenance", func() {
		seedTopic(
			"status: in_progress\nflag: true\n" +
				"flag_set_by: operator\nflag_set_at: \"2026-12-10T00:00:00Z\"\n",
		)
		recorder := call(http.MethodDelete, topicPath+"/fields/flag", "")
		Expect(recorder.Code).To(Equal(http.StatusNoContent))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).ToNot(ContainSubstring("flag:"))
		Expect(writer.calls[0].content).ToNot(ContainSubstring("flag_set_by:"))
		Expect(writer.calls[0].content).ToNot(ContainSubstring("flag_set_at:"))
	})

	It("refuses a standalone topic provenance clear under a truthy flag", func() {
		seedTopic("status: in_progress\nflag: true\nflag_set_by: operator\n")
		recorder := call(http.MethodDelete, topicPath+"/fields/flag_set_by", "")
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		Expect(decode(recorder)["error"]).To(Equal("field_not_clearable"))
		Expect(writer.calls).To(BeEmpty())
	})

	It("approves a goal", func() {
		seedGoal("status: next\nphase: todo\n")
		recorder := call(http.MethodPost, goalPath+"/approve", `{"approved_by":"operator"}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).To(ContainSubstring("phase: planning"))
	})

	It("refuses a whitespace approver", func() {
		seedGoal("status: next\nphase: todo\n")
		recorder := call(http.MethodPost, goalPath+"/approve", `{"approved_by":"   "}`)
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		Expect(decode(recorder)["error"]).To(Equal("blank_approver"))
		Expect(writer.calls).To(BeEmpty())
	})

	It("refuses approving a goal not in the inbox", func() {
		seedGoal("status: in_progress\nphase: execution\n")
		recorder := call(http.MethodPost, goalPath+"/approve", `{"approved_by":"operator"}`)
		Expect(recorder.Code).To(Equal(http.StatusConflict))
		Expect(decode(recorder)["error"]).To(Equal("not_approvable"))
		Expect(writer.calls).To(BeEmpty())
	})

	It("allows a defer date on a hold goal", func() {
		seedGoal("status: hold\n")
		recorder := call(http.MethodPatch, goalPath, `{"defer_date":"2030-01-01"}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).To(ContainSubstring("defer_date"))
	})

	It("refuses an unknown goal phase", func() {
		seedGoal("status: next\n")
		recorder := call(http.MethodPatch, goalPath, `{"phase":"bogus"}`)
		Expect(recorder.Code).To(Equal(http.StatusUnprocessableEntity))
		Expect(decode(recorder)["error"]).To(Equal("unknown_phase"))
		Expect(writer.calls).To(BeEmpty())
	})

	It("refuses re-approving a goal that already carries a record", func() {
		seedGoal(
			"status: next\nphase: todo\napproved_by: operator\napproved_at: \"2026-10-01T00:00:00Z\"\n",
		)
		recorder := call(http.MethodPost, goalPath+"/approve", `{"approved_by":"operator"}`)
		Expect(recorder.Code).To(Equal(http.StatusConflict))
		Expect(decode(recorder)["error"]).To(Equal("already_approved"))
		Expect(writer.calls).To(BeEmpty())
	})

	It("allows a defer date on an on_hold goal", func() {
		seedGoal("status: on_hold\n")
		recorder := call(http.MethodPatch, goalPath, `{"defer_date":"2030-01-01"}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].content).To(ContainSubstring("defer_date"))
	})
})
