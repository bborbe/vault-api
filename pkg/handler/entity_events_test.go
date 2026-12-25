// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	lib "github.com/bborbe/agent"
	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/gitrest"
	"github.com/bborbe/vault-api/pkg/handler"
)

// committingWriter writes a file and commits it, standing in for git-rest so the
// endpoint → commit → emitter seam (SC4) can be driven end-to-end with no broker.
type committingWriter struct {
	repo string
}

func (w *committingWriter) WriteFile(_ context.Context, path string, content []byte) error {
	if err := os.WriteFile(filepath.Join(w.repo, path), content, 0o600); err != nil {
		return err
	}
	if err := gitRun(w.repo, "add", path); err != nil {
		return err
	}
	return gitRun(w.repo, "commit", "-m", "git-rest: update "+path)
}

func (w *committingWriter) DeleteFile(_ context.Context, path string) error {
	full := filepath.Join(w.repo, path)
	if err := os.Remove(full); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := gitRun(w.repo, "add", "-A", path); err != nil {
		return err
	}
	return gitRun(w.repo, "commit", "-m", "git-rest: delete "+path)
}

func (w *committingWriter) ListFiles(_ context.Context, glob string) ([]string, error) {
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

var _ gitrest.Client = (*committingWriter)(nil)

func gitRun(repo string, args ...string) error {
	cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=vault-obsidian-personal",
		"GIT_AUTHOR_EMAIL=vault-obsidian-personal@quant.benjamin-borbe.de",
		"GIT_COMMITTER_NAME=vault-obsidian-personal",
		"GIT_COMMITTER_EMAIL=vault-obsidian-personal@quant.benjamin-borbe.de",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git %v: %v: %s", args, err, out)
	}
	return nil
}

func gitHead(repo string) string {
	out, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
	Expect(err).To(BeNil())
	return strings.TrimSpace(string(out))
}

// recordingTaskPublisher records the change and delete events the emitter
// produces, so the seam asserts counts without a broker.
type recordingTaskPublisher struct {
	changed []lib.Task
	deleted []lib.TaskIdentifier
}

func (r *recordingTaskPublisher) PublishChanged(_ context.Context, task lib.Task) error {
	r.changed = append(r.changed, task)
	return nil
}

func (r *recordingTaskPublisher) PublishDeleted(_ context.Context, id lib.TaskIdentifier) error {
	r.deleted = append(r.deleted, id)
	return nil
}

// SC4: a write driven THROUGH the endpoint produces exactly one PublishChanged for
// the modified task file and zero PublishDeleted, over the commit range the
// endpoint's own write produced (endpoint → git-rest commit → head-detect → event).
var _ = Describe("Endpoint → emitter seam (SC4)", func() {
	const secret = "test-secret"
	const taskID = "11111111-1111-1111-1111-111111111111"

	var (
		ctx    context.Context
		repo   string
		index  *vaultapi.Index
		router http.Handler
		pub    *recordingTaskPublisher
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		repo, err = os.MkdirTemp("", "vault-api-seam")
		Expect(err).To(BeNil())
		Expect(os.MkdirAll(filepath.Join(repo, "25 Tasks"), 0o700)).To(Succeed())
		Expect(gitRun(repo, "init", "-q")).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(repo, "25 Tasks", "Alpha.md"),
			[]byte(
				"---\ntask_identifier: "+taskID+"\nstatus: in_progress\nphase: execution\n---\n\nBody\n",
			),
			0o600,
		)).To(Succeed())
		Expect(gitRun(repo, "add", "-A")).To(Succeed())
		Expect(gitRun(repo, "commit", "-m", "seed")).To(Succeed())

		index = vaultapi.NewIndex(vaultapi.Config{
			VaultPath: repo, VaultName: "test", TasksDir: "25 Tasks",
		}, fakeMetrics{})
		store := storage.DefaultConfig()
		store.TasksDir = "25 Tasks"
		Expect(index.Build(ctx, storage.NewPageStorage(store))).To(Succeed())

		pub = &recordingTaskPublisher{}
		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, time.October, 23, 12, 0, 0, 0, time.UTC))
		router = handler.NewHandler(
			ctx, index, newTestStore(), secret, repo, "25 Tasks", "test",
			&committingWriter{repo: repo}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
		)
	})

	AfterEach(func() {
		Expect(os.RemoveAll(repo)).To(Succeed())
	})

	call := func(method, path, body string) int {
		request := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		request.Header.Set("X-Gateway-Secret", secret)
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder.Code
	}

	It("publishes exactly one change event for an endpoint write", func() {
		oldHead := gitHead(repo)
		code := call(http.MethodPatch, "/api/v1/tasks/"+taskID, `{"assignee":"operator"}`)
		Expect(code).To(Equal(http.StatusOK))
		newHead := gitHead(repo)
		Expect(newHead).ToNot(Equal(oldHead))

		emitter := vaultapi.NewEmitter(
			vaultapi.Config{VaultPath: repo, VaultName: "test", TasksDir: "25 Tasks"},
			vaultapi.NewGitDiffer(repo),
			pub,
		)
		Expect(emitter.Emit(ctx, oldHead, newHead)).To(Succeed())
		Expect(pub.changed).To(HaveLen(1))
		Expect(string(pub.changed[0].TaskIdentifier)).To(Equal(taskID))
		Expect(pub.deleted).To(BeEmpty())
	})
})
