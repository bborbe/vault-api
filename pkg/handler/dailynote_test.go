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
	"strings"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/handler"
)

// dailyNoteDir is the directory the suite configures, spelled exactly as the
// personal vault spells it — a path with a space and a slash in it, which is the
// shape most likely to break a naive join.
const dailyNoteDir = "60 Periodic Notes/Daily"

// dailyNoteDiskWriter lands the write on disk. The daily-note suite asserts on a read-back
// of the file rather than on the bytes handed to git-rest: the criterion is that
// the page carries the entry, and a recorder would prove only that the handler
// asked.
type dailyNoteDiskWriter struct{ vaultPath string }

func (d *dailyNoteDiskWriter) WriteFile(_ context.Context, path string, content []byte) error {
	full := filepath.Join(d.vaultPath, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		return err
	}
	return os.WriteFile(full, content, 0o600)
}

var _ = Describe("Daily-note write endpoint", func() {
	const secret = "test-secret"

	var (
		ctx       context.Context
		vaultPath string
		router    http.Handler
	)

	// seededPage is the fixture every probe writes against: two sibling task
	// lines in `## Must` plus a second section. A one-line seed cannot tell a
	// correct per-line replace from a whole-section overwrite, which is the lazy
	// implementation this suite exists to refuse.
	const seededPage = `# 2026-12-12

## Must

- [ ] [[Other Task]]
- [ ] [[Task]]
- [ ] [[Third Task]]

## Should

- [ ] [[Deferred Task]]
`

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-daily-note")
		Expect(err).To(BeNil())

		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
			DailyDir:  dailyNoteDir,
		}, fakeMetrics{})

		router = handler.NewHandler(
			ctx,
			index,
			newTestStore(),
			secret,
			vaultPath,
			"25 Tasks",
			"test",
			&dailyNoteDiskWriter{vaultPath: vaultPath},
			libtime.NewCurrentDateTime(),
			&recordingPublisher{},
			&fakeRefClient{}, nil,
		)
	})

	AfterEach(func() {
		Expect(os.RemoveAll(vaultPath)).To(Succeed())
	})

	pagePath := func(date string) string {
		return filepath.Join(vaultPath, dailyNoteDir, date+".md")
	}

	// seed writes a daily note onto disk. An empty body writes nothing, which is
	// how a "date with no page yet" is expressed.
	seed := func(date string, body string) {
		if body == "" {
			return
		}
		full := pagePath(date)
		Expect(os.MkdirAll(filepath.Dir(full), 0o700)).To(Succeed())
		Expect(os.WriteFile(full, []byte(body), 0o600)).To(Succeed())
	}

	read := func(date string) string {
		content, err := os.ReadFile(pagePath(date))
		Expect(err).To(BeNil())
		return string(content)
	}

	put := func(date string, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(
			http.MethodPut,
			"/api/v1/daily-notes/"+date,
			strings.NewReader(body),
		)
		request.Header.Set("X-Gateway-Secret", secret)
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}

	// action reads the action out of a successful response.
	action := func(recorder *httptest.ResponseRecorder) string {
		Expect(recorder.Code).To(Equal(http.StatusOK))
		var body struct {
			Action string `json:"action"`
		}
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		return body.Action
	}

	changedLines := func(before string, after string) int {
		beforeLines := strings.Split(before, "\n")
		afterLines := strings.Split(after, "\n")
		Expect(afterLines).To(HaveLen(len(beforeLines)))
		changed := 0
		for i := range beforeLines {
			if beforeLines[i] != afterLines[i] {
				changed++
			}
		}
		return changed
	}

	It("replaces a task's own line in place, leaving its siblings alone", func() {
		seed("2026-12-12", seededPage)
		recorder := put(
			"2026-12-12",
			`{"section":"Must","entry":"- [/] [[Task]]"}`,
		)
		Expect(action(recorder)).To(Equal("replaced"))
		written := read("2026-12-12")
		Expect(changedLines(seededPage, written)).To(Equal(1))
		Expect(written).To(ContainSubstring("- [ ] [[Other Task]]"))
		Expect(written).To(ContainSubstring("- [/] [[Task]]"))
		Expect(written).To(ContainSubstring("- [ ] [[Third Task]]"))
		Expect(written).To(ContainSubstring("- [ ] [[Deferred Task]]"))
	})

	It("marks a task complete in place", func() {
		seed("2026-12-12", seededPage)
		recorder := put(
			"2026-12-12",
			`{"section":"Must","entry":"- [x] [[Task]]"}`,
		)
		Expect(action(recorder)).To(Equal("replaced"))
		written := read("2026-12-12")
		Expect(changedLines(seededPage, written)).To(Equal(1))
		Expect(written).To(ContainSubstring("- [x] [[Task]]"))
	})

	It("appends an entry whose wikilink matches no line, and does not duplicate it", func() {
		seed("2026-12-12", seededPage)
		body := `{"section":"Must","entry":"- [ ] [[Brand New Task]]"}`
		Expect(action(put("2026-12-12", body))).To(Equal("appended"))
		first := read("2026-12-12")
		Expect(strings.Count(first, "[[Brand New Task]]")).To(Equal(1))
		// The second write finds the line the first one added and replaces it.
		Expect(action(put("2026-12-12", body))).To(Equal("replaced"))
		Expect(read("2026-12-12")).To(Equal(first))
	})

	It("removes a task's line from the source date and is idempotent", func() {
		seed("2026-12-12", seededPage)
		body := `{"section":"Must","entry":"- [ ] [[Task]]","remove":true}`
		Expect(action(put("2026-12-12", body))).To(Equal("removed"))
		written := read("2026-12-12")
		Expect(written).ToNot(ContainSubstring("[[Task]]"))
		Expect(written).To(ContainSubstring("- [ ] [[Other Task]]"))
		Expect(written).To(ContainSubstring("- [ ] [[Third Task]]"))
		// Removing an absent line changes nothing and answers 200.
		Expect(action(put("2026-12-12", body))).To(Equal("unchanged"))
		Expect(read("2026-12-12")).To(Equal(written))
	})

	It("adds a deferred task under the Should section", func() {
		seed("2026-12-13", "# 2026-12-13\n\n## Should\n\n- [ ] [[Existing]]\n")
		Expect(action(put(
			"2026-12-13",
			`{"section":"Should","entry":"- [ ] [[Task]]"}`,
		))).To(Equal("appended"))
		written := read("2026-12-13")
		Expect(written).To(ContainSubstring("- [ ] [[Existing]]"))
		Expect(written).To(ContainSubstring("- [ ] [[Task]]"))
		// Appended inside `## Should`, i.e. after that heading and after the line
		// already sitting under it.
		Expect(strings.Index(written, "## Should")).To(BeNumerically(">", -1))
		Expect(strings.Index(written, "[[Task]]")).To(
			BeNumerically(">", strings.Index(written, "[[Existing]]")),
		)
	})

	It("creates the dated page when it does not exist", func() {
		Expect(action(put(
			"2026-12-14",
			`{"section":"Must","entry":"- [ ] [[Task]]"}`,
		))).To(Equal("appended"))
		Expect(read("2026-12-14")).To(ContainSubstring("- [ ] [[Task]]"))
	})

	It("preserves every section the write does not touch", func() {
		seed("2026-12-12", seededPage)
		untouched := seededPage[strings.Index(seededPage, "## Should"):]
		Expect(action(put(
			"2026-12-12",
			`{"section":"Must","entry":"- [/] [[Task]]"}`,
		))).To(Equal("replaced"))
		Expect(read("2026-12-12")).To(HaveSuffix(untouched))
	})

	It("refuses an impossible date without writing", func() {
		recorder := put("2026-13-45", `{"section":"Must","entry":"- [ ] [[Task]]"}`)
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		Expect(recorder.Body.String()).To(ContainSubstring("invalid_date"))
		entries, err := os.ReadDir(filepath.Join(vaultPath, dailyNoteDir))
		if err == nil {
			Expect(entries).To(BeEmpty())
		}
	})

	It("refuses a date that would escape the daily directory", func() {
		// The router answers an encoded traversal with a 301 to the cleaned path
		// before any handler runs, so the request never reaches the date check.
		// The property under test is that nothing is written outside the directory,
		// not which layer refused it — assert that, and that no page appeared.
		recorder := put("..%2F..%2Fetc", `{"section":"Must","entry":"- [ ] [[Task]]"}`)
		Expect(recorder.Code).ToNot(Equal(http.StatusOK))
		// Nothing was written: not into the daily directory, and not at the vault
		// root the traversal was aiming for.
		Expect(filepath.Join(vaultPath, dailyNoteDir)).ToNot(BeADirectory())
		Expect(filepath.Join(vaultPath, "etc.md")).ToNot(BeAnExistingFile())
	})

	It("refuses a body with no section", func() {
		recorder := put("2026-12-12", `{"entry":"- [ ] [[Task]]"}`)
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		Expect(recorder.Body.String()).To(ContainSubstring("invalid_body"))
	})

	It("refuses an entry that carries no wikilink", func() {
		recorder := put("2026-12-12", `{"section":"Must","entry":"- [ ] plain prose"}`)
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		Expect(recorder.Body.String()).To(ContainSubstring("invalid_body"))
	})

	It("does not mount the route when no daily directory is configured", func() {
		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, fakeMetrics{})
		bare := handler.NewHandler(
			ctx, index, newTestStore(), secret, vaultPath, "25 Tasks", "test",
			&dailyNoteDiskWriter{vaultPath: vaultPath}, libtime.NewCurrentDateTime(),
			&recordingPublisher{}, &fakeRefClient{}, nil,
		)
		request := httptest.NewRequest(
			http.MethodPut,
			"/api/v1/daily-notes/2026-12-12",
			strings.NewReader(`{"section":"Must","entry":"- [ ] [[Task]]"}`),
		)
		request.Header.Set("X-Gateway-Secret", secret)
		recorder := httptest.NewRecorder()
		bare.ServeHTTP(recorder, request)
		Expect(recorder.Code).To(Equal(http.StatusNotFound))
	})

	It("creates the daily directory when it does not exist yet", func() {
		// No seed: the daily directory does not exist at all. The first write must
		// create it rather than fail on the read.
		Expect(action(put(
			"2026-12-15",
			`{"section":"Must","entry":"- [ ] [[Task]]"}`,
		))).To(Equal("appended"))
		Expect(read("2026-12-15")).To(ContainSubstring("- [ ] [[Task]]"))
	})

	It("writes the entry as the first line of a page it creates", func() {
		Expect(action(put(
			"2026-12-16",
			`{"section":"Must","entry":"- [ ] [[Task]]"}`,
		))).To(Equal("appended"))
		// No leading blank line: a TrimRight-then-append would leave one, and the
		// first line of the page would be empty.
		Expect(read("2026-12-16")).To(Equal("- [ ] [[Task]]\n"))
	})

	It("stays idempotent when the named heading does not exist", func() {
		// The page carries the task's line, but under a heading the caller did not
		// name. A section-only search would miss it and append on every retry.
		seed("2026-12-17", "# 2026-12-17\n\n## Must\n\n- [ ] [[Task]]\n")
		body := `{"section":"Should","entry":"- [/] [[Task]]"}`
		Expect(action(put("2026-12-17", body))).To(Equal("replaced"))
		written := read("2026-12-17")
		Expect(strings.Count(written, "[[Task]]")).To(Equal(1))
		Expect(written).To(ContainSubstring("- [/] [[Task]]"))
		// And the second identical write is a replace too, not an append.
		Expect(action(put("2026-12-17", body))).To(Equal("replaced"))
		Expect(read("2026-12-17")).To(Equal(written))
	})

	It("removes the line even when the named heading does not exist", func() {
		seed("2026-12-18", "# 2026-12-18\n\n## Must\n\n- [ ] [[Task]]\n")
		Expect(action(put(
			"2026-12-18",
			`{"section":"Should","entry":"- [ ] [[Task]]","remove":true}`,
		))).To(Equal("removed"))
		Expect(read("2026-12-18")).ToNot(ContainSubstring("[[Task]]"))
	})
})
