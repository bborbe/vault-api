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
	"strings"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/handler"
)

var _ = Describe("Task answer endpoint", func() {
	const secret = "test-secret"

	// The body carries prose before and after the section, a blank line and an
	// item outside the section, so "exactly one changed line" is a real claim: a
	// handler that re-rendered the body would move all of them.
	const answerBody = "## Notes\n" +
		"\n" +
		"intro line\n" +
		"\n" +
		"# Open Questions\n" +
		"\n" +
		"1. Which database?\n" +
		"2. Which region?\n" +
		"3. When?\n" +
		"\n" +
		"# Progress\n" +
		"\n" +
		"- nothing yet\n"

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
		vaultPath, err = os.MkdirTemp("", "vault-api-answer")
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
		clock.SetNow(libtime.NewDateTime(2026, 12, 10, 12, 0, 0, 0, time.UTC))
		router = handler.NewHandler(
			ctx, index, newTestStore(), secret, vaultPath, "25 Tasks", "test", writer, clock,
			&recordingPublisher{}, &fakeRefClient{}, nil,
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

	// seed writes one task carrying the shared body and rebuilds the index.
	seed := func() {
		Expect(os.WriteFile(
			filepath.Join(tasksDir, "Alpha.md"),
			[]byte(
				"---\ntask_identifier: task-1\nstatus: in_progress\nphase: planning\n---\n"+answerBody,
			),
			0o600,
		)).To(Succeed())
		Expect(index.Build(ctx, store())).To(Succeed())
	}

	// seedWithoutSection writes a task whose body has no Open Questions section,
	// which is the state a caller answers into when it addressed the wrong task.
	seedWithoutSection := func() {
		Expect(os.WriteFile(
			filepath.Join(tasksDir, "Alpha.md"),
			[]byte(
				"---\ntask_identifier: task-1\nstatus: in_progress\n---\n## Notes\n\nno questions here\n",
			),
			0o600,
		)).To(Succeed())
		Expect(index.Build(ctx, store())).To(Succeed())
	}

	fileBytes := func() []byte {
		raw, err := os.ReadFile(filepath.Join(tasksDir, "Alpha.md"))
		Expect(err).To(BeNil())
		return raw
	}

	call := func(body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(
			http.MethodPatch, "/api/v1/tasks/task-1/answers", bytes.NewBufferString(body),
		)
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

	// unchanged asserts the refusal wrote nothing: the writer was never called and
	// the file on disk is byte-identical to what it was before the request.
	unchanged := func(before []byte) {
		Expect(writer.calls).To(BeEmpty(), "a refusal must not reach the writer")
		Expect(fileBytes()).To(Equal(before))
	}

	It("records one answer and changes exactly one line", func() {
		seed()
		before := fileBytes()

		recorder := call(`{"answers":[{"index":2,"answer":"eu-west-1"}]}`)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(decode(recorder)["body"]).To(Equal(strings.Replace(
			answerBody, "2. Which region?", "2. Which region? → **eu-west-1**", 1,
		)))

		Expect(writer.calls).To(HaveLen(1))
		Expect(writer.calls[0].path).To(Equal("25 Tasks/Alpha.md"))
		Expect(diffLines(string(before), writer.calls[0].content)).To(Equal([]string{
			"2. Which region? → **eu-west-1**",
		}))
	})

	It("replaces an existing answer in place instead of appending a second", func() {
		seed()
		Expect(call(`{"answers":[{"index":2,"answer":"eu-west-1"}]}`).Code).
			To(Equal(http.StatusOK))
		Expect(call(`{"answers":[{"index":2,"answer":"us-east-1"}]}`).Code).
			To(Equal(http.StatusOK))

		Expect(writer.calls).To(HaveLen(2))
		Expect(strings.Count(writer.calls[1].content, "Which region?")).To(Equal(1))
		Expect(writer.calls[1].content).To(ContainSubstring("2. Which region? → **us-east-1**"))
		Expect(writer.calls[1].content).NotTo(ContainSubstring("eu-west-1"))
	})

	It("refuses an index that names no question and writes nothing", func() {
		seed()
		before := fileBytes()

		recorder := call(`{"answers":[{"index":9,"answer":"nowhere"}]}`)
		Expect(recorder.Code).To(Equal(http.StatusUnprocessableEntity))
		body := decode(recorder)
		Expect(body["error"]).To(Equal("unknown_open_question"))
		Expect(body["reason"]).To(ContainSubstring("no open question 9"))
		Expect(body["reason"]).To(ContainSubstring("has 3 item(s)"))
		unchanged(before)
	})

	It("refuses index 0, which addresses nothing", func() {
		seed()
		before := fileBytes()

		recorder := call(`{"answers":[{"index":0,"answer":"zero"}]}`)
		Expect(recorder.Code).To(Equal(http.StatusUnprocessableEntity))
		Expect(decode(recorder)["error"]).To(Equal("unknown_open_question"))
		unchanged(before)
	})

	It("refuses every answer when one of a mixed batch is out of range", func() {
		seed()
		before := fileBytes()

		recorder := call(
			`{"answers":[{"index":1,"answer":"valid"},{"index":9,"answer":"nowhere"}]}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusUnprocessableEntity))
		Expect(decode(recorder)["error"]).To(Equal("unknown_open_question"))
		unchanged(before)
	})

	It("refuses two answers for one question and writes nothing", func() {
		seed()
		before := fileBytes()

		recorder := call(`{"answers":[{"index":1,"answer":"first"},{"index":1,"answer":"second"}]}`)
		Expect(recorder.Code).To(Equal(http.StatusUnprocessableEntity))
		Expect(decode(recorder)["error"]).To(Equal("duplicate_answer"))
		unchanged(before)
	})

	It("refuses an answer carrying markdown emphasis and writes nothing", func() {
		seed()
		before := fileBytes()

		recorder := call(`{"answers":[{"index":1,"answer":"**critical**"}]}`)
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		Expect(decode(recorder)["error"]).To(Equal("unrecordable_answer"))
		unchanged(before)
	})

	It("refuses an answer carrying the question/answer delimiter and writes nothing", func() {
		seed()
		before := fileBytes()

		recorder := call(`{"answers":[{"index":1,"answer":"a → **b"}]}`)
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		Expect(decode(recorder)["error"]).To(Equal("unrecordable_answer"))
		unchanged(before)
	})

	It("refuses an answer carrying a line break and writes nothing", func() {
		seed()
		before := fileBytes()

		recorder := call(`{"answers":[{"index":1,"answer":"line one\n# Progress\nline two"}]}`)
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		Expect(decode(recorder)["error"]).To(Equal("unrecordable_answer"))
		unchanged(before)
	})

	It("refuses every index when the task has no Open Questions section", func() {
		seedWithoutSection()
		before := fileBytes()

		recorder := call(`{"answers":[{"index":1,"answer":"anything"}]}`)
		Expect(recorder.Code).To(Equal(http.StatusUnprocessableEntity))
		Expect(decode(recorder)["error"]).To(Equal("unknown_open_question"))
		Expect(decode(recorder)["reason"]).To(ContainSubstring("has 0 item(s)"))
		unchanged(before)
	})

	It("refuses an empty answers list rather than answering 200 for a no-op", func() {
		seed()
		before := fileBytes()

		recorder := call(`{"answers":[]}`)
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		Expect(decode(recorder)["error"]).To(Equal("invalid_body"))
		unchanged(before)
	})

	It("refuses a body that omits answers rather than writing the wrong field", func() {
		seed()
		before := fileBytes()

		recorder := call(`{"body":"## Notes\n"}`)
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		Expect(decode(recorder)["error"]).To(Equal("invalid_body"))
		unchanged(before)
	})

	It("answers 404 for an identifier no task answers to", func() {
		seed()

		request := httptest.NewRequest(
			http.MethodPatch, "/api/v1/tasks/nope/answers",
			bytes.NewBufferString(`{"answers":[{"index":1,"answer":"x"}]}`),
		)
		request.Header.Set("X-Gateway-Secret", secret)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)

		Expect(recorder.Code).To(Equal(http.StatusNotFound))
		Expect(writer.calls).To(BeEmpty())
	})
})

// diffLines returns the lines of after that are not the line at the same
// position in before, and fails the spec when the two files differ in length.
// It is how "exactly one changed line" is asserted without trusting a diff tool's
// output format.
func diffLines(before, after string) []string {
	beforeLines := strings.Split(before, "\n")
	afterLines := strings.Split(after, "\n")
	Expect(afterLines).To(HaveLen(len(beforeLines)), "no line may be added or removed")

	changed := make([]string, 0)
	for i := range beforeLines {
		if beforeLines[i] != afterLines[i] {
			changed = append(changed, afterLines[i])
		}
	}
	return changed
}
