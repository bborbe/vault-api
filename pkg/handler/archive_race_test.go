// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	"github.com/prometheus/client_golang/prometheus"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/gitrest"
	"github.com/bborbe/vault-api/pkg/handler"
)

// raceTestingT is the part of *testing.T and GinkgoT() the race helpers use, so
// the specs run inside the Ginkgo suite instead of as top-level *testing.T tests.
type raceTestingT interface {
	Helper()
	Fatalf(format string, args ...any)
	Fatal(args ...any)
	Logf(format string, args ...any)
	TempDir() string
}

func gitTestEnv() []string {
	return append(os.Environ(),
		"GIT_AUTHOR_NAME=test",
		"GIT_AUTHOR_EMAIL=test@example.invalid",
		"GIT_COMMITTER_NAME=test",
		"GIT_COMMITTER_EMAIL=test@example.invalid",
	)
}

func runGitTest(t raceTestingT, dir string, args ...string) string {
	t.Helper()
	full := args
	if dir != "" {
		full = append([]string{"-C", dir}, args...)
	}
	cmd := exec.Command("git", full...)
	cmd.Env = gitTestEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", full, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func runGitTestAllowFail(t raceTestingT, dir string, args ...string) (string, error) {
	t.Helper()
	full := args
	if dir != "" {
		full = append([]string{"-C", dir}, args...)
	}
	cmd := exec.Command("git", full...)
	cmd.Env = gitTestEnv()
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func findTestFiles(t raceTestingT, root, pattern string) []string {
	t.Helper()
	cmd := exec.Command("find", root, "-path", pattern)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("find %s %s: %v: %s", root, pattern, err, string(out))
	}
	trimmed := strings.TrimSpace(string(out))
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

func findTestByName(t raceTestingT, root, name string) []string {
	t.Helper()
	cmd := exec.Command("find", root, "-name", name)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("find %s -name %s: %v: %s", root, name, err, string(out))
	}
	trimmed := strings.TrimSpace(string(out))
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

func gatherGaugeValueT(t raceTestingT, name, vault string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "vault" && label.GetValue() == vault {
					return metric.GetGauge().GetValue()
				}
			}
		}
	}
	return -1
}

// gitRestRepoWriter stands in for git-rest against a real git repository: a
// write, a delete and a list all read or commit in that repository, so the
// stale-index sweep's tree read sees what the commits landed.
type gitRestRepoWriter struct {
	mu   sync.Mutex
	repo string
}

func (w *gitRestRepoWriter) commit(path, message string) error {
	cmd := exec.Command("git", "-C", w.repo, "add", "-A", "--", path)
	cmd.Env = gitTestEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git add %s: %v: %s", path, err, string(out))
	}
	cmd = exec.Command("git", "-C", w.repo, "commit", "-m", message)
	cmd.Env = gitTestEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git commit %s: %v: %s", message, err, string(out))
	}
	return nil
}

func (w *gitRestRepoWriter) WriteFile(_ context.Context, path string, content []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	full := filepath.Join(w.repo, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(full, content, 0o600); err != nil {
		return err
	}
	return w.commit(path, "git-rest: update "+path)
}

func (w *gitRestRepoWriter) DeleteFile(_ context.Context, path string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	full := filepath.Join(w.repo, filepath.FromSlash(path))
	if err := os.Remove(full); err != nil {
		if os.IsNotExist(err) {
			return &gitrest.StatusError{
				StatusCode: http.StatusNotFound,
				Body:       err.Error(),
			}
		}
		return err
	}
	return w.commit(path, "git-rest: delete "+path)
}

func (w *gitRestRepoWriter) ListFiles(_ context.Context, glob string) ([]string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var files []string
	err := filepath.WalkDir(
		w.repo,
		func(p string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				if entry.Name() == ".git" {
					return filepath.SkipDir
				}
				return nil
			}
			rel, err := filepath.Rel(w.repo, p)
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

var _ gitrest.Client = (*gitRestRepoWriter)(nil)

func initTestVaultRepo(t raceTestingT, title string) string {
	t.Helper()
	repo := t.TempDir()
	runGitTest(t, repo, "init", "-q")
	runGitTest(t, repo, "config", "user.email", "test@example.invalid")
	runGitTest(t, repo, "config", "user.name", "test")
	writeTestPage(t, repo, "25 Tasks/"+title+".md",
		"---\ntask_identifier: race-id\nstatus: completed\nphase: execution\n---\n\noriginal\n")
	runGitTest(t, repo, "add", "-A")
	runGitTest(t, repo, "commit", "-m", "initial")
	return repo
}

func writeTestPage(t raceTestingT, repo, rel, content string) {
	t.Helper()
	full := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(full), err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

// moveFinishedPage models the cleanup runner's guarded move: it moves a page
// into the archive only when the live page is terminal, and skips otherwise.
func moveFinishedPage(t raceTestingT, repo, title string) bool {
	t.Helper()
	live := filepath.Join(repo, "25 Tasks", title+".md")
	content, err := os.ReadFile(live)
	if err != nil {
		return false
	}
	frontmatter, err := storage.ParseFrontmatterMap(context.Background(), content)
	if err != nil {
		return false
	}
	status := fmt.Sprint(frontmatter["status"])
	if status != "completed" && status != "aborted" {
		return false
	}
	archiveRel := "25 Tasks/archive/2026/12/01/" + title + ".md"
	writeTestPage(t, repo, archiveRel, string(content))
	if err := os.Remove(live); err != nil {
		t.Fatalf("remove live page: %v", err)
	}
	runGitTest(t, repo, "add", "-A")
	runGitTest(t, repo, "commit", "-m", "cleanup: move "+title)
	return true
}

func newRaceRouter(
	t raceTestingT,
	repo string,
	index *vaultapi.Index,
	writer gitrest.Client,
) http.Handler {
	t.Helper()
	clock := libtime.NewCurrentDateTime()
	clock.SetNow(libtime.NewDateTime(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	return handler.NewHandler(
		context.Background(), index, newTestStore(), "", repo, "25 Tasks", "race",
		writer, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
	)
}

func postJSON(router http.Handler, method, path, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}

func buildRaceIndex(t raceTestingT, repo string) *vaultapi.Index {
	t.Helper()
	index := vaultapi.NewIndex(vaultapi.Config{
		VaultPath: repo,
		VaultName: "race",
		TasksDir:  "25 Tasks",
		GoalsDir:  "24 Goals",
	}, vaultapi.NewNoopMetrics())
	if err := index.Build(context.Background(), newTestStore()); err != nil {
		t.Fatalf("build index: %v", err)
	}
	return index
}

var _ = Describe("Archive move races reopen", func() {
	It("leaves one copy when the move commits first on a stale index", func() {
		runMoveFirstInterleaving(GinkgoT())
	})

	It("leaves one copy when the reopen commits first", func() {
		runReopenFirstInterleaving(GinkgoT())
	})
})

func runMoveFirstInterleaving(t raceTestingT) {
	repo := initTestVaultRepo(t, "Race")
	index := buildRaceIndex(t, repo)
	if !moveFinishedPage(t, repo, "Race") {
		t.Fatal("initial page should be terminal and movable")
	}
	writer := &gitRestRepoWriter{repo: repo}
	router := newRaceRouter(t, repo, index, writer)

	recorder := postJSON(
		router, http.MethodPost, "/api/v1/tasks",
		`{"title":"Race","reopen":"terminal","frontmatter":{`+
			`"task_identifier":"race-id","status":"in_progress","phase":"execution"},`+
			`"body":"reopened-a"}`,
	)
	if recorder.Code < 200 || recorder.Code >= 300 {
		t.Fatalf("reopen status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	live := assertOneRaceCopy(t, repo, "reopened-a")
	t.Logf(
		"interleaving=move-commits-first-stale-index status=%d find=1 live=%s",
		recorder.Code, live,
	)
}

func runReopenFirstInterleaving(t raceTestingT) {
	repo := initTestVaultRepo(t, "Race")
	index := buildRaceIndex(t, repo)
	writer := &gitRestRepoWriter{repo: repo}
	router := newRaceRouter(t, repo, index, writer)

	recorder := postJSON(
		router, http.MethodPost, "/api/v1/tasks",
		`{"title":"Race","reopen":"terminal","frontmatter":{`+
			`"task_identifier":"race-id","status":"in_progress","phase":"execution"},`+
			`"body":"reopened-b"}`,
	)
	if recorder.Code != http.StatusOK {
		t.Fatalf("reopen status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	moved := moveFinishedPage(t, repo, "Race")
	if moved {
		t.Fatal("the modelled move must skip a page that is no longer terminal")
	}
	live := assertOneRaceCopy(t, repo, "reopened-b")
	t.Logf(
		"interleaving=reopen-commits-first status=%d find=1 live=%s move_skipped=%v",
		recorder.Code, live, !moved,
	)
}

func assertOneRaceCopy(t raceTestingT, repo, body string) string {
	t.Helper()
	matches := findTestFiles(t, repo, "*Race.md")
	if len(matches) != 1 {
		t.Fatalf("find count=%d matches=%v", len(matches), matches)
	}
	live := filepath.Join(repo, "25 Tasks", "Race.md")
	if matches[0] != live {
		t.Fatalf("live path=%s got=%s", live, matches[0])
	}
	content, err := os.ReadFile(live)
	if err != nil {
		t.Fatalf("read live: %v", err)
	}
	if !strings.Contains(string(content), body) {
		t.Fatalf("live content missing %s: %s", body, content)
	}
	return live
}

var _ = Describe("Archived reopen from another cluster", func() {
	It("is healed back to the live folder on the next write", func() {
		t := GinkgoT()
		ctx := context.Background()
		cloneB := setupTwoCloneHealedVault(t)
		router, vaultName := newHealRouter(ctx, t, cloneB)

		total, _ := listInProgressDelta(t, router)
		gaugeBefore := gatherGaugeValueT(t, "vault_api_archive_nonterminal_pages", vaultName)
		if gaugeBefore != 1 {
			t.Fatalf("gauge before=%v want 1", gaugeBefore)
		}

		read := postJSON(router, http.MethodGet, "/api/v1/tasks/Delta", "")
		if read.Code != http.StatusOK {
			t.Fatalf("read status=%d body=%s", read.Code, read.Body.String())
		}
		if !strings.Contains(read.Body.String(), "reopened from another cluster") {
			t.Fatalf("read missing reopened content: %s", read.Body.String())
		}

		patch := postJSON(
			router,
			http.MethodPatch,
			"/api/v1/tasks/Delta",
			`{"assignee":"operator"}`,
		)
		if patch.Code != http.StatusOK {
			t.Fatalf("patch status=%d body=%s", patch.Code, patch.Body.String())
		}
		live := assertLiveDelta(t, cloneB)
		gaugeAfter := gatherGaugeValueT(t, "vault_api_archive_nonterminal_pages", vaultName)
		if gaugeAfter != 0 {
			t.Fatalf("gauge after=%v want 0", gaugeAfter)
		}

		second := postJSON(router, http.MethodPatch, "/api/v1/tasks/Delta", `{"assignee":"second"}`)
		if second.Code != http.StatusOK {
			t.Fatalf("second write status=%d body=%s", second.Code, second.Body.String())
		}
		t.Logf(
			"heal find=1 live=%s gauge_before=%v gauge_after=%v list_total=%d "+
				"read_status=%d patch_status=%d second_status=%d",
			live, gaugeBefore, gaugeAfter, total,
			read.Code, patch.Code, second.Code,
		)
	})
})

func setupTwoCloneHealedVault(t raceTestingT) string {
	t.Helper()
	tmp := t.TempDir()
	origin := filepath.Join(tmp, "origin.git")
	cloneA := filepath.Join(tmp, "cloneA")
	cloneB := filepath.Join(tmp, "cloneB")

	runGitTest(t, "", "init", "--bare", "-q", origin)
	runGitTest(t, origin, "symbolic-ref", "HEAD", "refs/heads/master")
	runGitTest(t, tmp, "clone", "-q", origin, cloneA)
	runGitTest(t, cloneA, "config", "user.email", "test@example.invalid")
	runGitTest(t, cloneA, "config", "user.name", "test")
	writeTestPage(t, cloneA, "25 Tasks/Delta.md",
		"---\ntask_identifier: delta-id\nstatus: completed\nphase: execution\n---\n\noriginal\n")
	runGitTest(t, cloneA, "add", "-A")
	runGitTest(t, cloneA, "commit", "-m", "initial")
	runGitTest(t, cloneA, "push", "-u", "origin", "master")

	runGitTest(t, tmp, "clone", "-q", origin, cloneB)
	runGitTest(t, cloneB, "config", "user.email", "test@example.invalid")
	runGitTest(t, cloneB, "config", "user.name", "test")

	if err := os.MkdirAll(
		filepath.Join(cloneA, "25 Tasks", "archive", "2026", "12", "01"), 0o700,
	); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	runGitTest(t, cloneA, "mv", "25 Tasks/Delta.md",
		"25 Tasks/archive/2026/12/01/Delta.md")
	runGitTest(t, cloneA, "commit", "-m", "cleanup: move Delta")
	runGitTest(t, cloneA, "push", "origin", "master")

	writeTestPage(t, cloneB, "25 Tasks/Delta.md",
		"---\ntask_identifier: delta-id\nstatus: in_progress\nphase: execution\n---\n\n"+
			"reopened from another cluster\n")
	runGitTest(t, cloneB, "add", "-A")
	runGitTest(t, cloneB, "commit", "-m", "reopen Delta")
	if _, err := runGitTestAllowFail(t, cloneB, "push", "origin", "master"); err == nil {
		t.Fatal("push on the old head should have been rejected")
	}
	runGitTest(t, cloneB, "pull", "--no-rebase", "--no-edit", "origin", "master")
	runGitTest(t, cloneB, "push", "origin", "master")

	before := findTestByName(t, cloneB, "Delta.md")
	if len(before) != 1 ||
		before[0] != filepath.Join(cloneB, "25 Tasks", "archive", "2026", "12", "01", "Delta.md") {
		t.Fatalf("merged vault should hold only the archive copy: %v", before)
	}
	return cloneB
}

func newHealRouter(ctx context.Context, t raceTestingT, cloneB string) (http.Handler, string) {
	t.Helper()
	metrics, vaultName := sharedArchiveMetrics()
	index := vaultapi.NewIndex(vaultapi.Config{
		VaultPath: cloneB,
		VaultName: vaultName,
		TasksDir:  "25 Tasks",
		GoalsDir:  "24 Goals",
	}, metrics)
	if err := index.Build(ctx, newTestStore()); err != nil {
		t.Fatalf("build index: %v", err)
	}
	writer := &gitRestRepoWriter{repo: cloneB}
	clock := libtime.NewCurrentDateTime()
	clock.SetNow(libtime.NewDateTime(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	router := handler.NewHandler(
		ctx, index, newTestStore(), "", cloneB, "25 Tasks", vaultName,
		writer, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
	)
	return router, vaultName
}

func listInProgressDelta(t raceTestingT, router http.Handler) (int, bool) {
	t.Helper()
	list := postJSON(router, http.MethodGet, "/api/v1/tasks?status=in_progress", "")
	if list.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", list.Code, list.Body.String())
	}
	var listBody struct {
		Items []struct {
			Title  string `json:"title"`
			Path   string `json:"path"`
			Status string `json:"status"`
		} `json:"items"`
		Total int `json:"total"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &listBody); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	found := false
	for _, item := range listBody.Items {
		if item.Title == "Delta" &&
			item.Path == "25 Tasks/archive/2026/12/01/Delta.md" &&
			item.Status == "in_progress" {
			found = true
		}
	}
	if !found {
		t.Fatalf("list missing Delta with archived path: %+v", listBody.Items)
	}
	return listBody.Total, found
}

func assertLiveDelta(t raceTestingT, cloneB string) string {
	t.Helper()
	after := findTestByName(t, cloneB, "Delta.md")
	if len(after) != 1 {
		t.Fatalf("find count=%d matches=%v", len(after), after)
	}
	live := filepath.Join(cloneB, "25 Tasks", "Delta.md")
	if after[0] != live {
		t.Fatalf("live path=%s got=%s", live, after[0])
	}
	content, err := os.ReadFile(live)
	if err != nil {
		t.Fatalf("read live: %v", err)
	}
	if !strings.Contains(string(content), "reopened from another cluster") {
		t.Fatalf("live content missing reopened content: %s", content)
	}
	if _, err := os.Stat(filepath.Join(
		cloneB, "25 Tasks", "archive", "2026", "12", "01", "Delta.md",
	)); !os.IsNotExist(err) {
		t.Fatalf("archive path should be gone, stat err=%v", err)
	}
	return live
}
