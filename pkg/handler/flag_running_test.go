// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/handler"
)

// An operator flag sets `running` in the same page write; removing the flag
// removes its provenance and leaves `running` alone. Same rule for all kinds.
var _ = Describe("Flag sets running", func() {
	const (
		secret  = "test-secret"
		flagged = "flag: true\nflag_set_by: operator\nflag_set_at: \"2026-10-01T00:00:00Z\"\n"
	)

	var (
		ctx       context.Context
		vaultPath string
		index     *vaultapi.Index
		writer    *fakeWriter
		router    http.Handler
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-flag-running")
		Expect(err).To(BeNil())
		for _, dir := range []string{"25 Tasks", "24 Goals", "23 Topics"} {
			Expect(os.MkdirAll(filepath.Join(vaultPath, dir), 0o700)).To(Succeed())
		}
		index = vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath, VaultName: "test",
			TasksDir: "25 Tasks", GoalsDir: "24 Goals", TopicsDir: "23 Topics",
		}, fakeMetrics{})
		// Scan the empty archive once so creates and lookups are not failed closed.
		Expect(index.Build(ctx, newTestStore())).To(Succeed())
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

	call := func(method, path, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		request.Header.Set("X-Gateway-Secret", secret)
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}

	// write returns the single persisted page content.
	write := func() string {
		Expect(writer.calls).To(HaveLen(1))
		return string(writer.calls[0].content)
	}

	for _, kind := range []struct{ name, dir, file, identifier, path string }{
		{
			"task", "25 Tasks", "Alpha.md",
			"task_identifier: " + taskIdentifier + "\n", "/api/v1/tasks/" + taskIdentifier,
		},
		{
			"goal", "24 Goals", "Goal.md",
			"goal_identifier: " + goalIdentifier + "\n", "/api/v1/goals/" + goalIdentifier,
		},
		{"topic", "23 Topics", "Topic.md", "", "/api/v1/topics/topic"},
	} {
		Context(kind.name, func() {
			seedStatus := func(status, frontmatter string) {
				content := "---\nstatus: " + status + "\n" + frontmatter + kind.identifier +
					"---\n\nBody\n"
				Expect(os.WriteFile(
					filepath.Join(vaultPath, kind.dir, kind.file), []byte(content), 0o600,
				)).To(Succeed())
				config := storage.DefaultConfig()
				config.TasksDir = "25 Tasks"
				config.GoalsDir = "24 Goals"
				Expect(index.Build(ctx, storage.NewPageStorage(config))).To(Succeed())
			}
			seed := func(frontmatter string) { seedStatus("in_progress", frontmatter) }
			patch := func(body string) string {
				Expect(call(http.MethodPatch, kind.path, body).Code).To(Equal(http.StatusOK))
				return write()
			}

			for _, body := range []string{
				`{"flag":true}`,
				`{"flag":"true"}`,
				`{"flag":" YES "}`,
				`{"flag":true,"running":false}`,
			} {
				It("sets flag and running in one write for "+body, func() {
					seed("running: false\n")
					content := patch(body)
					Expect(content).To(ContainSubstring("flag: "))
					Expect(content).To(ContainSubstring("flag_set_by: operator"))
					Expect(content).To(ContainSubstring("flag_set_at: "))
					Expect(content).To(ContainSubstring("running: true"))
				})
			}

			It("does not set running for a value the index reads as unflagged", func() {
				seed("running: false\n")
				Expect(patch(`{"flag":1}`)).To(ContainSubstring("running: false"))
			})

			for _, body := range []string{`{"flag":false}`, `{"flag":"false"}`} {
				It("removes provenance and keeps running for "+body, func() {
					seed(flagged + "running: true\n")
					content := patch(body)
					Expect(content).To(ContainSubstring("flag: "))
					Expect(content).NotTo(ContainSubstring("flag_set_by"))
					Expect(content).NotTo(ContainSubstring("flag_set_at"))
					Expect(content).To(ContainSubstring("running: true"))
				})
			}

			It("unflags and stops in one write", func() {
				seed(flagged + "running: true\n")
				content := patch(`{"flag":false,"running":false}`)
				Expect(content).To(ContainSubstring("flag: false"))
				Expect(content).NotTo(ContainSubstring("flag_set_by"))
				Expect(content).NotTo(ContainSubstring("flag_set_at"))
				Expect(content).To(ContainSubstring("running: false"))
			})

			It("does not add running when unflagging a page without it", func() {
				seed("")
				content := patch(`{"flag":false}`)
				Expect(content).NotTo(ContainSubstring("flag_set_by"))
				Expect(content).NotTo(ContainSubstring("running:"))
			})

			for _, status := range []string{"completed", "aborted"} {
				It("writes no running when flagging a "+status+" page", func() {
					seedStatus(status, "")
					content := patch(`{"flag":true}`)
					Expect(content).To(ContainSubstring("flag_set_by: operator"))
					Expect(content).NotTo(ContainSubstring("running:"))
				})

				It("removes a leftover running: true when flagging a "+status+" page", func() {
					seedStatus(status, "running: true\n")
					content := patch(`{"flag":true}`)
					Expect(content).To(ContainSubstring("flag_set_by: operator"))
					Expect(content).NotTo(ContainSubstring("running:"))
				})

				It("drops running: true sent with a flag on a "+status+" page", func() {
					seedStatus(status, "")
					Expect(patch(`{"flag":true,"running":true}`)).
						NotTo(ContainSubstring("running:"))
				})

				It("removes running when the same write sets "+status, func() {
					seed("running: true\n")
					// A task reaches completed only through the Success Criteria gate.
					body := `{"flag":true,"status":"` + status + `"}`
					if kind.name == "task" {
						body = `{"flag":true,"status":"` + status + `",` +
							`"body":"# Success Criteria\n\n- [x] done\n\n# Results\n\nok\n"}`
					}
					content := patch(body)
					Expect(content).To(ContainSubstring("status: " + status))
					Expect(content).NotTo(ContainSubstring("running:"))
				})
			}

			// completed is terminal for a task PATCH; a task is reopened by create.
			if kind.name != "task" {
				It("sets running when the same write reopens a completed page", func() {
					seedStatus("completed", "")
					Expect(patch(`{"flag":true,"status":"in_progress"}`)).
						To(ContainSubstring("running: true"))
				})
			}

			It("sets running on a held page", func() {
				seedStatus("hold", "")
				Expect(patch(`{"flag":true}`)).To(ContainSubstring("running: true"))
			})

			It("keeps running when the flag is deleted", func() {
				seed(flagged + "running: true\n")
				Expect(call(http.MethodDelete, kind.path+"/fields/flag", "").Code).
					To(Equal(http.StatusNoContent))
				content := write()
				Expect(content).NotTo(ContainSubstring("flag"))
				Expect(content).To(ContainSubstring("running: true"))
			})
		})
	}

	Context("task creation", func() {
		create := func(frontmatter string) string {
			recorder := call(http.MethodPost, "/api/v1/tasks",
				`{"title":"Alpha","frontmatter":`+frontmatter+`,"body":"Body\n"}`)
			Expect(recorder.Code).To(Equal(http.StatusCreated))
			return write()
		}

		for _, frontmatter := range []string{
			`{"flag":true,"flag_set_by":"operator"}`,
			`{"flag":"yes","flag_set_by":"legacy"}`,
			`{"flag":true,"flag_set_by":"operator","running":false}`,
			`{"flag":true,"flag_set_by":"operator","status":"hold"}`,
		} {
			It("sets running for "+frontmatter, func() {
				Expect(create(frontmatter)).To(ContainSubstring("running: true"))
			})
		}

		for _, frontmatter := range []string{
			`{"flag":true}`,
			`{"flag":true,"flag_set_by":"agent"}`,
			`{"flag":false,"flag_set_by":"operator"}`,
			`{"flag":true,"flag_set_by":"operator","status":"completed"}`,
			`{"flag":true,"flag_set_by":"operator","status":"aborted","running":true}`,
		} {
			It("adds no running for "+frontmatter, func() {
				Expect(create(frontmatter)).NotTo(ContainSubstring("running:"))
			})
		}

		It("keeps running as sent for an agent flag", func() {
			Expect(create(`{"flag":true,"flag_set_by":"agent","running":false}`)).
				To(ContainSubstring("running: false"))
		})

		It("sets running when a terminal task is reopened with an operator flag", func() {
			path := filepath.Join(vaultPath, "25 Tasks", "Alpha.md")
			Expect(os.WriteFile(
				path, []byte("---\nstatus: completed\n---\n\nBody\n"), 0o600,
			)).To(Succeed())
			recorder := call(http.MethodPost, "/api/v1/tasks",
				`{"title":"Alpha","reopen":"terminal",`+
					`"frontmatter":{"flag":true,"flag_set_by":"operator"}}`)
			Expect(recorder.Code).To(Equal(http.StatusOK))
			Expect(write()).To(ContainSubstring("running: true"))
		})
	})

	// Only the task allowlist admits a caller-supplied flag_set_by.
	Context("task with caller-supplied provenance", func() {
		seed := func() {
			content := "---\nstatus: in_progress\ntask_identifier: " + taskIdentifier + "\n---\n\nBody\n"
			Expect(os.WriteFile(
				filepath.Join(vaultPath, "25 Tasks", "Alpha.md"), []byte(content), 0o600,
			)).To(Succeed())
			config := storage.DefaultConfig()
			config.TasksDir = "25 Tasks"
			Expect(index.Build(ctx, storage.NewPageStorage(config))).To(Succeed())
		}
		patch := func(body string) string {
			seed()
			Expect(call(http.MethodPatch, "/api/v1/tasks/"+taskIdentifier, body).Code).
				To(Equal(http.StatusOK))
			return write()
		}

		It("sets running for legacy", func() {
			Expect(patch(`{"flag":true,"flag_set_by":"legacy"}`)).
				To(ContainSubstring("running: true"))
		})

		It("does not set running for an agent flag", func() {
			content := patch(`{"flag":true,"flag_set_by":"agent"}`)
			Expect(content).To(ContainSubstring("flag_set_by: agent"))
			Expect(content).NotTo(ContainSubstring("running:"))
		})

		It("drops supplied provenance on an unflag", func() {
			Expect(patch(`{"flag":false,"flag_set_by":"operator"}`)).
				NotTo(ContainSubstring("flag_set_by"))
		})
	})
})
