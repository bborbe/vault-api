// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/gitrest"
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

func (d *dailyNoteDiskWriter) DeleteFile(_ context.Context, path string) error {
	full := filepath.Join(d.vaultPath, path)
	if err := os.Remove(full); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (d *dailyNoteDiskWriter) ListFiles(_ context.Context, glob string) ([]string, error) {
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

var _ gitrest.Client = (*dailyNoteDiskWriter)(nil)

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
		// The heading is the section the request named, not a literal `## Should`:
		// a create that hardcodes Should would satisfy the defer-shaped spec above
		// and pass the whole suite, so this is the assertion that tells the two
		// apart. A page created under the wrong heading is a page the caller cannot
		// find its entry under.
		Expect(read("2026-12-14")).To(Equal("# 2026-12-14\n\n## Must\n\n- [ ] [[Task]]\n"))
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

	It("creates a page with the header a local daily-note op writes", func() {
		Expect(action(put(
			"2026-12-16",
			`{"section":"Should","entry":"- [ ] [[Task]]"}`,
		))).To(Equal("appended"))
		// The date as the title, a blank line, the section heading, a blank line,
		// then the entry — the shape vault-cli's Defer op writes for a missing
		// page. A bare entry line would make a ported write change what a freshly
		// created daily note looks like.
		Expect(strings.Split(read("2026-12-16"), "\n")).To(Equal([]string{
			"# 2026-12-16", "", "## Should", "", "- [ ] [[Task]]", "",
		}))
	})

	It("creates the page byte-identical to what the local Defer op writes", func() {
		// The expected value is the literal format at
		// vault-cli@1d75453:pkg/ops/defer.go:245 rendered for this date and entry,
		// spelled out rather than recomputed with the same expression: recomputing
		// it would let a change on either side cancel out and the comparison pass
		// on two equally wrong shapes.
		Expect(action(put(
			"2026-12-21",
			`{"section":"Should","entry":"- [ ] [[Task]]"}`,
		))).To(Equal("appended"))
		Expect(read("2026-12-21")).To(Equal("# 2026-12-21\n\n## Should\n\n- [ ] [[Task]]\n"))
	})

	It("replaces a line on a page it created instead of re-adding the header", func() {
		Expect(action(put(
			"2026-12-19",
			`{"section":"Should","entry":"- [ ] [[Task]]"}`,
		))).To(Equal("appended"))
		created := read("2026-12-19")
		Expect(action(put(
			"2026-12-19",
			`{"section":"Should","entry":"- [/] [[Task]]"}`,
		))).To(Equal("replaced"))
		written := read("2026-12-19")
		// One line for the wikilink, one header, one heading: a second write
		// rewrites the line in place rather than appending or re-creating the page.
		Expect(strings.Count(written, "[[Task]]")).To(Equal(1))
		Expect(strings.Count(written, "# 2026-12-19")).To(Equal(1))
		Expect(strings.Count(written, "## Should")).To(Equal(1))
		Expect(written).To(ContainSubstring("- [/] [[Task]]"))
		Expect(strings.Split(written, "\n")).To(HaveLen(len(strings.Split(created, "\n"))))
	})

	It("removes a line from a page it created and leaves the header intact", func() {
		Expect(action(put(
			"2026-12-20",
			`{"section":"Should","entry":"- [ ] [[Task]]"}`,
		))).To(Equal("appended"))
		Expect(action(put(
			"2026-12-20",
			`{"section":"Should","entry":"- [ ] [[Task]]","remove":true}`,
		))).To(Equal("removed"))
		written := read("2026-12-20")
		Expect(written).ToNot(ContainSubstring("[[Task]]"))
		Expect(written).To(ContainSubstring("# 2026-12-20"))
		Expect(written).To(ContainSubstring("## Should"))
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
