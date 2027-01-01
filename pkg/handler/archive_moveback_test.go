// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/golang/glog"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/vault-api/pkg/gitrest"
	"github.com/bborbe/vault-api/pkg/handler"
)

const moveBackBetaID = "11111111-2222-3333-4444-555555555555"

func newArchiveDiskFixture(ctx context.Context, vaultName string) *archiveFixture {
	fixture := newArchiveFixture(ctx, vaultName, fakeMetrics{})
	fixture.writer.diskRoot = fixture.vaultPath
	return fixture
}

func findByBaseName(vaultPath, name string) ([]string, error) {
	cmd := exec.Command("find", vaultPath, "-name", name)
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(string(out))
	if trimmed == "" {
		return nil, nil
	}
	return strings.Split(trimmed, "\n"), nil
}

func captureArchiveSweepLog() *[]string {
	lines := []string{}
	handler.ArchiveSweepLog = func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	return &lines
}

func restoreArchiveSweepLog() {
	handler.ArchiveSweepLog = glog.Warningf
}

func archivedBetaContent(identifier, status, body string) string {
	return "---\ntask_identifier: " + identifier + "\nstatus: " + status +
		"\n---\n\n" + body + "\n"
}

var _ = Describe("Archive move-back", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It(
		"reopens a terminal archived task, inherits its identifier and leaves one live file",
		func() {
			fixture := newArchiveDiskFixture(ctx, "archive-moveback-reopen")
			defer fixture.cleanup()
			fixture.writeLive(
				"Alpha",
				"---\ntask_identifier: task-alpha\nstatus: in_progress\n---\n\nAlpha\n",
			)
			fixture.writeArchived(
				"2026/12/01", "Beta", archivedBetaContent(moveBackBetaID, "completed", "Beta"),
			)
			fixture.build()

			recorder := fixture.call(
				http.MethodPost, "/api/v1/tasks",
				`{"title":"Beta","reopen":"terminal",`+
					`"frontmatter":{"status":"in_progress","phase":"execution"},"body":"reopened"}`,
			)
			Expect(recorder.Code).To(Equal(http.StatusOK))
			body := fixture.decode(recorder)
			Expect(body["reopened"]).To(Equal(true))
			Expect(body["path"]).To(Equal("25 Tasks/Beta.md"))
			Expect(body["id"]).To(Equal(moveBackBetaID))

			live, err := os.ReadFile(filepath.Join(fixture.tasksDir, "Beta.md"))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(live)).To(ContainSubstring("reopened"))
			Expect(string(live)).To(ContainSubstring("task_identifier: " + moveBackBetaID))
			_, err = os.Stat(filepath.Join(
				fixture.tasksDir, "archive", "2026", "12", "01", "Beta.md",
			))
			Expect(os.IsNotExist(err)).To(BeTrue())
			matches, err := findByBaseName(fixture.vaultPath, "Beta.md")
			Expect(err).NotTo(HaveOccurred())
			Expect(matches).To(HaveLen(1))
			Expect(matches[0]).To(Equal(filepath.Join(fixture.tasksDir, "Beta.md")))
			GinkgoWriter.Printf(
				"reopen status=%d find=%d live=%s archived_exists=false\n",
				recorder.Code, len(matches), matches[0],
			)
			_, archivedFound := fixture.index.GetArchivedTask("Beta")
			Expect(archivedFound).To(BeFalse())
			_, liveFound, _ := fixture.index.GetTask(moveBackBetaID)
			Expect(liveFound).To(BeTrue())
		},
	)

	It("reopens when the request carries the archived entry's own identifier", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-moveback-own-id")
		defer fixture.cleanup()
		fixture.writeArchived(
			"2026/12/01", "Beta", archivedBetaContent(moveBackBetaID, "completed", "Beta"),
		)
		fixture.build()

		recorder := fixture.call(
			http.MethodPost, "/api/v1/tasks",
			`{"title":"Beta","reopen":"terminal","frontmatter":{`+
				`"task_identifier":"`+moveBackBetaID+`",`+
				`"status":"in_progress","phase":"execution"},"body":"reopened"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		body := fixture.decode(recorder)
		Expect(body["reopened"]).To(Equal(true))
		Expect(body["id"]).To(Equal(moveBackBetaID))
		live, err := os.ReadFile(filepath.Join(fixture.tasksDir, "Beta.md"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(live)).To(ContainSubstring("task_identifier: " + moveBackBetaID))
		_, err = os.Stat(filepath.Join(
			fixture.tasksDir, "archive", "2026", "12", "01", "Beta.md",
		))
		Expect(os.IsNotExist(err)).To(BeTrue())
	})

	It("refuses a create for an archived task without reopen and writes nothing", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-moveback-refuse")
		defer fixture.cleanup()
		fixture.writeArchived(
			"2026/12/01", "Beta", archivedBetaContent(moveBackBetaID, "completed", "Beta"),
		)
		fixture.build()

		recorder := fixture.call(
			http.MethodPost, "/api/v1/tasks",
			`{"title":"Beta","frontmatter":{"status":"in_progress"},"body":"new"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusConflict))
		body := fixture.decode(recorder)
		Expect(body["error"]).To(Equal("task_exists"))
		Expect(body["path"]).To(Equal("25 Tasks/archive/2026/12/01/Beta.md"))
		Expect(body["task_identifier"]).To(Equal(moveBackBetaID))
		Expect(body["status"]).To(Equal("completed"))
		Expect(fixture.writer.calls).To(BeEmpty())
		Expect(fixture.writer.deletes).To(BeEmpty())
		_, err := os.Stat(filepath.Join(fixture.tasksDir, "Beta.md"))
		Expect(os.IsNotExist(err)).To(BeTrue())
		GinkgoWriter.Printf("refused create status=%d find=0\n", recorder.Code)
	})

	It("refuses a reopen when two archived pages share the identifier", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-moveback-dup-id")
		defer fixture.cleanup()
		fixture.writeArchived(
			"2026/12/01", "Beta", archivedBetaContent(moveBackBetaID, "completed", "Beta"),
		)
		fixture.writeArchived(
			"2026/12/02", "Gamma", archivedBetaContent(moveBackBetaID, "completed", "Gamma"),
		)
		fixture.build()

		recorder := fixture.call(
			http.MethodPost, "/api/v1/tasks",
			`{"title":"Beta","reopen":"terminal","frontmatter":{`+
				`"task_identifier":"`+moveBackBetaID+`",`+
				`"status":"in_progress"},"body":"reopened"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusConflict))
		Expect(fixture.decode(recorder)["path"]).To(
			Equal("25 Tasks/archive/2026/12/02/Gamma.md"),
		)
		Expect(fixture.writer.calls).To(BeEmpty())
		Expect(fixture.writer.deletes).To(BeEmpty())
	})

	It("heals a non-terminal archived page on reopen and then answers 409 naming it live", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-moveback-heal")
		defer fixture.cleanup()
		fixture.writeArchived(
			"2026/12/01", "Delta",
			"---\ntask_identifier: task-delta\nstatus: in_progress\n---\n\nreopened\n",
		)
		fixture.build()

		recorder := fixture.call(
			http.MethodPost, "/api/v1/tasks",
			`{"title":"Delta","reopen":"terminal","frontmatter":{"status":"in_progress"},`+
				`"body":"request body"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusConflict))
		body := fixture.decode(recorder)
		Expect(body["error"]).To(Equal("task_exists"))
		Expect(body["path"]).To(Equal("25 Tasks/Delta.md"))
		Expect(body["task_identifier"]).To(Equal("task-delta"))
		Expect(body["status"]).To(Equal("in_progress"))

		live, err := os.ReadFile(filepath.Join(fixture.tasksDir, "Delta.md"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(live)).To(ContainSubstring("reopened"))
		Expect(string(live)).NotTo(ContainSubstring("request body"))
		_, err = os.Stat(filepath.Join(
			fixture.tasksDir, "archive", "2026", "12", "01", "Delta.md",
		))
		Expect(os.IsNotExist(err)).To(BeTrue())
		matches, err := findByBaseName(fixture.vaultPath, "Delta.md")
		Expect(err).NotTo(HaveOccurred())
		Expect(matches).To(HaveLen(1))
		Expect(matches[0]).To(Equal(filepath.Join(fixture.tasksDir, "Delta.md")))
		GinkgoWriter.Printf(
			"heal status=%d find=%d live=%s\n", recorder.Code, len(matches), matches[0],
		)
	})

	It("moves an archived task back on a PATCH", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-moveback-patch")
		defer fixture.cleanup()
		fixture.writeArchived(
			"2026/12/01", "Beta", archivedBetaContent(moveBackBetaID, "completed", "Beta"),
		)
		fixture.build()

		recorder := fixture.call(
			http.MethodPatch, "/api/v1/tasks/"+moveBackBetaID, `{"assignee":"operator"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(fixture.decode(recorder)["path"]).To(Equal("25 Tasks/Beta.md"))
		assertMovedBack(fixture, "Beta", recorder.Code)
	})

	It("moves an archived task back on a PUT content", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-moveback-put")
		defer fixture.cleanup()
		fixture.writeArchived(
			"2026/12/01", "Beta", archivedBetaContent(moveBackBetaID, "completed", "Beta"),
		)
		fixture.build()

		recorder := fixture.call(
			http.MethodPut, "/api/v1/tasks/Beta/content", `{"body":"replaced\n"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(fixture.decode(recorder)["path"]).To(Equal("25 Tasks/Beta.md"))
		assertMovedBack(fixture, "Beta", recorder.Code)
		live, err := os.ReadFile(filepath.Join(fixture.tasksDir, "Beta.md"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(live)).To(ContainSubstring("replaced"))
	})

	It("moves an archived task back on a PATCH status", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-moveback-status")
		defer fixture.cleanup()
		fixture.writeArchived(
			"2026/12/01", "Beta",
			"---\ntask_identifier: "+moveBackBetaID+
				"\nstatus: next\nphase: planning\n---\n\nBeta\n",
		)
		fixture.build()

		recorder := fixture.call(
			http.MethodPatch, "/api/v1/tasks/"+moveBackBetaID+"/status",
			`{"status":"in_progress"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(fixture.decode(recorder)["path"]).To(Equal("25 Tasks/Beta.md"))
		assertMovedBack(fixture, "Beta", recorder.Code)
	})

	It("moves an archived task back on an approve", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-moveback-approve")
		defer fixture.cleanup()
		fixture.writeArchived(
			"2026/12/01", "Beta",
			"---\ntask_identifier: "+moveBackBetaID+
				"\nstatus: next\nphase: todo\n---\n\nBeta\n",
		)
		fixture.build()

		recorder := fixture.call(
			http.MethodPost, "/api/v1/tasks/"+moveBackBetaID+"/approve",
			`{"approved_by":"operator"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(fixture.decode(recorder)["path"]).To(Equal("25 Tasks/Beta.md"))
		assertMovedBack(fixture, "Beta", recorder.Code)
	})

	It("moves an archived task back on a readdress", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-moveback-readdress")
		defer fixture.cleanup()
		fixture.writeArchived(
			"2026/12/01", "Beta", archivedBetaContent(moveBackBetaID, "completed", "Beta"),
		)
		fixture.build()

		recorder := fixture.call(
			http.MethodPost, "/api/v1/tasks/"+moveBackBetaID+"/readdress",
			`{"task_identifier":"task-beta-new"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		body := fixture.decode(recorder)
		Expect(body["id"]).To(Equal("task-beta-new"))
		Expect(body["path"]).To(Equal("25 Tasks/Beta.md"))
		assertMovedBack(fixture, "Beta", recorder.Code)
	})

	It(
		"keeps the old identifier on a failed readdress delete, sweeps it, then readdresses",
		func() {
			fixture := newArchiveDiskFixture(ctx, "archive-moveback-readdress-delete-fail")
			defer fixture.cleanup()
			fixture.writeArchived(
				"2026/12/01", "Beta", archivedBetaContent(moveBackBetaID, "completed", "Beta"),
			)
			fixture.build()
			fixture.writer.deleteErr = &gitrest.StatusError{
				StatusCode: http.StatusInternalServerError,
				Body:       "boom",
			}

			first := fixture.call(
				http.MethodPost, "/api/v1/tasks/"+moveBackBetaID+"/readdress",
				`{"task_identifier":"task-beta-new"}`,
			)
			Expect(first.Code).To(Equal(http.StatusInternalServerError))
			firstBody := fixture.decode(first)
			Expect(firstBody["error"]).To(Equal("archive_move_failed"))
			Expect(firstBody["archived_path"]).To(
				Equal("25 Tasks/archive/2026/12/01/Beta.md"),
			)
			livePath := filepath.Join(fixture.tasksDir, "Beta.md")
			live, err := os.ReadFile(livePath)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(live)).To(ContainSubstring("task_identifier: " + moveBackBetaID))
			Expect(string(live)).NotTo(ContainSubstring("task-beta-new"))
			archived, err := os.ReadFile(filepath.Join(
				fixture.tasksDir, "archive", "2026", "12", "01", "Beta.md",
			))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(archived)).To(ContainSubstring("task_identifier: " + moveBackBetaID))

			fixture.writer.deleteErr = nil
			second := fixture.call(
				http.MethodPatch, "/api/v1/tasks/"+moveBackBetaID, `{"assignee":"operator"}`,
			)
			Expect(second.Code).To(Equal(http.StatusOK))
			assertMovedBack(fixture, "Beta", second.Code)

			third := fixture.call(
				http.MethodPost, "/api/v1/tasks/"+moveBackBetaID+"/readdress",
				`{"task_identifier":"task-beta-new"}`,
			)
			Expect(third.Code).To(Equal(http.StatusOK))
			Expect(fixture.decode(third)["id"]).To(Equal("task-beta-new"))
			assertMovedBack(fixture, "Beta", third.Code)
		},
	)

	It("refuses a move-back when a live page with another identifier holds the path", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-moveback-live-occupant")
		defer fixture.cleanup()
		fixture.writeLive(
			"Alpha",
			"---\ntask_identifier: live-id\nstatus: in_progress\n---\n\nLive body\n",
		)
		fixture.writeArchived(
			"2026/12/01", "Alpha",
			"---\ntask_identifier: other-id\nstatus: completed\n---\n\nArchived body\n",
		)
		fixture.build()
		livePath := filepath.Join(fixture.tasksDir, "Alpha.md")

		patch := fixture.call(
			http.MethodPatch, "/api/v1/tasks/other-id", `{"assignee":"operator"}`,
		)
		Expect(patch.Code).To(Equal(http.StatusConflict))
		patchBody := fixture.decode(patch)
		Expect(patchBody["error"]).To(Equal("task_exists"))
		Expect(patchBody["path"]).To(Equal("25 Tasks/Alpha.md"))
		Expect(patchBody["task_identifier"]).To(Equal("live-id"))
		live, err := os.ReadFile(livePath)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(live)).To(ContainSubstring("Live body"))
		Expect(string(live)).NotTo(ContainSubstring("Archived body"))
		_, err = os.Stat(filepath.Join(
			fixture.tasksDir, "archive", "2026", "12", "01", "Alpha.md",
		))
		Expect(err).NotTo(HaveOccurred())

		readdress := fixture.call(
			http.MethodPost, "/api/v1/tasks/other-id/readdress",
			`{"task_identifier":"new-id"}`,
		)
		Expect(readdress.Code).To(Equal(http.StatusConflict))
		readdressBody := fixture.decode(readdress)
		Expect(readdressBody["error"]).To(Equal("task_exists"))
		Expect(readdressBody["path"]).To(Equal("25 Tasks/Alpha.md"))
		live, err = os.ReadFile(livePath)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(live)).To(ContainSubstring("Live body"))
		Expect(string(live)).NotTo(ContainSubstring("Archived body"))
	})

	It("sweeps the old identifier on a direct readdress after a failed delete", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-moveback-readdress-retry")
		defer fixture.cleanup()
		fixture.writeArchived(
			"2026/12/01", "Beta", archivedBetaContent(moveBackBetaID, "completed", "Beta"),
		)
		fixture.build()
		fixture.writer.deleteErr = &gitrest.StatusError{
			StatusCode: http.StatusInternalServerError,
			Body:       "boom",
		}
		first := fixture.call(
			http.MethodPost, "/api/v1/tasks/"+moveBackBetaID+"/readdress",
			`{"task_identifier":"task-beta-new"}`,
		)
		Expect(first.Code).To(Equal(http.StatusInternalServerError))

		fixture.writer.deleteErr = nil
		second := fixture.call(
			http.MethodPost, "/api/v1/tasks/"+moveBackBetaID+"/readdress",
			`{"task_identifier":"task-beta-new"}`,
		)
		Expect(second.Code).To(Equal(http.StatusOK))
		Expect(fixture.decode(second)["id"]).To(Equal("task-beta-new"))
		assertMovedBack(fixture, "Beta", second.Code)
		live, err := os.ReadFile(filepath.Join(fixture.tasksDir, "Beta.md"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(live)).To(ContainSubstring("task_identifier: task-beta-new"))
		Expect(string(live)).NotTo(ContainSubstring(moveBackBetaID))
	})

	It("answers 502 and keeps the old identifier when the second identity write fails", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-moveback-readdress-second-write")
		defer fixture.cleanup()
		fixture.writeArchived(
			"2026/12/01", "Beta", archivedBetaContent(moveBackBetaID, "completed", "Beta"),
		)
		fixture.build()
		fixture.writer.writeHook = func(_ string, content []byte) error {
			if strings.Contains(string(content), "task-beta-new") {
				return errors.New("second write failed")
			}
			return nil
		}
		first := fixture.call(
			http.MethodPost, "/api/v1/tasks/"+moveBackBetaID+"/readdress",
			`{"task_identifier":"task-beta-new"}`,
		)
		Expect(first.Code).To(Equal(http.StatusBadGateway))
		Expect(fixture.decode(first)["error"]).To(Equal("git_rest_failed"))
		livePath := filepath.Join(fixture.tasksDir, "Beta.md")
		live, err := os.ReadFile(livePath)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(live)).To(ContainSubstring("task_identifier: " + moveBackBetaID))
		Expect(string(live)).NotTo(ContainSubstring("task-beta-new"))
		_, err = os.Stat(filepath.Join(
			fixture.tasksDir, "archive", "2026", "12", "01", "Beta.md",
		))
		Expect(os.IsNotExist(err)).To(BeTrue())

		fixture.writer.writeHook = nil
		retry := fixture.call(
			http.MethodPost, "/api/v1/tasks/"+moveBackBetaID+"/readdress",
			`{"task_identifier":"task-beta-new"}`,
		)
		Expect(retry.Code).To(Equal(http.StatusOK))
		Expect(fixture.decode(retry)["id"]).To(Equal("task-beta-new"))
		assertMovedBack(fixture, "Beta", retry.Code)
	})

	It("moves an archived task back on a field delete", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-moveback-delete-field")
		defer fixture.cleanup()
		fixture.writeArchived(
			"2026/12/01", "Beta",
			"---\ntask_identifier: "+moveBackBetaID+
				"\nstatus: next\nrunning: true\n---\n\nBeta\n",
		)
		fixture.build()

		recorder := fixture.call(
			http.MethodDelete, "/api/v1/tasks/Beta/fields/running", "",
		)
		Expect(recorder.Code).To(Equal(http.StatusNoContent))
		assertMovedBack(fixture, "Beta", recorder.Code)
		live, err := os.ReadFile(filepath.Join(fixture.tasksDir, "Beta.md"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(live)).NotTo(ContainSubstring("running:"))
	})

	It(
		"answers 500 archive_move_failed when the delete fails and the next write removes it",
		func() {
			fixture := newArchiveDiskFixture(ctx, "archive-moveback-delete-fail")
			defer fixture.cleanup()
			fixture.writeArchived(
				"2026/12/01", "Beta", archivedBetaContent(moveBackBetaID, "completed", "Beta"),
			)
			fixture.build()
			fixture.writer.deleteErr = &gitrest.StatusError{
				StatusCode: http.StatusInternalServerError,
				Body:       "boom",
			}

			first := fixture.call(
				http.MethodPatch, "/api/v1/tasks/"+moveBackBetaID, `{"assignee":"first"}`,
			)
			Expect(first.Code).To(Equal(http.StatusInternalServerError))
			firstBody := fixture.decode(first)
			Expect(firstBody["error"]).To(Equal("archive_move_failed"))
			Expect(firstBody["archived_path"]).To(
				Equal("25 Tasks/archive/2026/12/01/Beta.md"),
			)
			livePath := filepath.Join(fixture.tasksDir, "Beta.md")
			live, err := os.ReadFile(livePath)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(live)).To(ContainSubstring("first"))
			_, err = os.Stat(filepath.Join(
				fixture.tasksDir, "archive", "2026", "12", "01", "Beta.md",
			))
			Expect(err).NotTo(HaveOccurred())

			fixture.writer.deleteErr = nil
			second := fixture.call(
				http.MethodPatch, "/api/v1/tasks/"+moveBackBetaID, `{"assignee":"second"}`,
			)
			Expect(second.Code).To(Equal(http.StatusOK))
			assertMovedBack(fixture, "Beta", second.Code)
		},
	)

	It(
		"answers 502 git_rest_failed and keeps the page archived when the move-back write fails",
		func() {
			fixture := newArchiveDiskFixture(ctx, "archive-moveback-write-fail")
			defer fixture.cleanup()
			content := archivedBetaContent(moveBackBetaID, "completed", "Beta")
			fixture.writeArchived("2026/12/01", "Beta", content)
			fixture.build()
			fixture.writer.err = errors.New("git-rest unavailable")

			recorder := fixture.call(
				http.MethodPatch, "/api/v1/tasks/"+moveBackBetaID, `{"assignee":"operator"}`,
			)
			Expect(recorder.Code).To(Equal(http.StatusBadGateway))
			Expect(fixture.decode(recorder)["error"]).To(Equal("git_rest_failed"))
			Expect(fixture.writer.deletes).To(BeEmpty())
			_, err := os.Stat(filepath.Join(fixture.tasksDir, "Beta.md"))
			Expect(os.IsNotExist(err)).To(BeTrue())
			archived, err := os.ReadFile(filepath.Join(
				fixture.tasksDir, "archive", "2026", "12", "01", "Beta.md",
			))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(archived)).To(Equal(content))
		},
	)

	It("logs a ListFiles failure and still answers the reopen", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-moveback-list-fail")
		defer fixture.cleanup()
		fixture.writeArchived(
			"2026/12/01", "Beta", archivedBetaContent(moveBackBetaID, "completed", "Beta"),
		)
		fixture.build()
		lines := captureArchiveSweepLog()
		defer restoreArchiveSweepLog()
		fixture.writer.listErr = errors.New("list boom")

		recorder := fixture.call(
			http.MethodPost, "/api/v1/tasks",
			`{"title":"Beta","reopen":"terminal",`+
				`"frontmatter":{"status":"in_progress"},"body":"reopened"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(fixture.decode(recorder)["reopened"]).To(Equal(true))
		Expect(*lines).NotTo(BeEmpty())
		Expect((*lines)[0]).To(ContainSubstring("25 Tasks/Beta.md"))
		Expect((*lines)[0]).To(ContainSubstring("list boom"))
		_, err := os.Stat(filepath.Join(fixture.tasksDir, "Beta.md"))
		Expect(err).NotTo(HaveOccurred())
	})

	It("deletes a leftover archive copy with the same identifier on a plain live write", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-sweep-same-id")
		defer fixture.cleanup()
		fixture.writeLive(
			"Alpha",
			"---\ntask_identifier: shared-id\nstatus: in_progress\n---\n\nAlpha\n",
		)
		fixture.writeArchived(
			"2026/12/01", "Alpha",
			"---\ntask_identifier: shared-id\nstatus: completed\n---\n\nAlpha\n",
		)
		fixture.build()

		recorder := fixture.call(
			http.MethodPatch, "/api/v1/tasks/shared-id", `{"assignee":"operator"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		assertMovedBack(fixture, "Alpha", recorder.Code)
	})

	It("keeps a same-title archive copy with a different identifier", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-sweep-other-id")
		defer fixture.cleanup()
		fixture.writeLive(
			"Alpha",
			"---\ntask_identifier: live-id\nstatus: in_progress\n---\n\nAlpha\n",
		)
		fixture.writeArchived(
			"2026/12/01", "Alpha",
			"---\ntask_identifier: other-id\nstatus: completed\n---\n\nAlpha\n",
		)
		fixture.build()

		recorder := fixture.call(
			http.MethodPatch, "/api/v1/tasks/live-id", `{"assignee":"operator"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(fixture.writer.deletes).To(BeEmpty())
		_, err := os.Stat(filepath.Join(
			fixture.tasksDir, "archive", "2026", "12", "01", "Alpha.md",
		))
		Expect(err).NotTo(HaveOccurred())
	})

	It("keeps an archive copy with no identifier and logs its path", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-sweep-no-id")
		defer fixture.cleanup()
		fixture.writeLive(
			"Alpha",
			"---\ntask_identifier: live-id\nstatus: in_progress\n---\n\nAlpha\n",
		)
		fixture.writeArchived(
			"2026/12/01", "Alpha",
			"---\nstatus: completed\n---\n\nAlpha\n",
		)
		fixture.build()
		lines := captureArchiveSweepLog()
		defer restoreArchiveSweepLog()

		recorder := fixture.call(
			http.MethodPatch, "/api/v1/tasks/live-id", `{"assignee":"operator"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(fixture.writer.deletes).To(BeEmpty())
		Expect(*lines).NotTo(BeEmpty())
		Expect((*lines)[0]).To(ContainSubstring("25 Tasks/archive/2026/12/01/Alpha.md"))
		_, err := os.Stat(filepath.Join(
			fixture.tasksDir, "archive", "2026", "12", "01", "Alpha.md",
		))
		Expect(err).NotTo(HaveOccurred())
	})

	It("keeps an archive copy when the live page has no identifier and logs its path", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-sweep-no-live-id")
		defer fixture.cleanup()
		fixture.writeLive(
			"Alpha", "---\nstatus: in_progress\n---\n\nAlpha\n",
		)
		fixture.writeArchived(
			"2026/12/01", "Alpha",
			"---\ntask_identifier: archived-id\nstatus: completed\n---\n\nAlpha\n",
		)
		fixture.build()
		lines := captureArchiveSweepLog()
		defer restoreArchiveSweepLog()

		recorder := fixture.call(
			http.MethodPatch, "/api/v1/tasks/Alpha", `{"assignee":"operator"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(fixture.writer.deletes).To(BeEmpty())
		Expect(*lines).NotTo(BeEmpty())
		Expect((*lines)[0]).To(ContainSubstring("25 Tasks/archive/2026/12/01/Alpha.md"))
	})

	It("deletes nothing when the live write fails", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-sweep-write-fail")
		defer fixture.cleanup()
		fixture.writeLive(
			"Alpha",
			"---\ntask_identifier: shared-id\nstatus: in_progress\n---\n\nAlpha\n",
		)
		fixture.writeArchived(
			"2026/12/01", "Alpha",
			"---\ntask_identifier: shared-id\nstatus: completed\n---\n\nAlpha\n",
		)
		fixture.build()
		fixture.writer.err = errors.New("git-rest unavailable")

		recorder := fixture.call(
			http.MethodPatch, "/api/v1/tasks/shared-id", `{"assignee":"operator"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusBadGateway))
		Expect(fixture.writer.deletes).To(BeEmpty())
		_, err := os.Stat(filepath.Join(
			fixture.tasksDir, "archive", "2026", "12", "01", "Alpha.md",
		))
		Expect(err).NotTo(HaveOccurred())
	})

	It("treats a 404 from DeleteFile as success during the sweep", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-sweep-404")
		defer fixture.cleanup()
		fixture.writeLive(
			"Alpha",
			"---\ntask_identifier: shared-id\nstatus: in_progress\n---\n\nAlpha\n",
		)
		fixture.writeArchived(
			"2026/12/01", "Alpha",
			"---\ntask_identifier: shared-id\nstatus: completed\n---\n\nAlpha\n",
		)
		fixture.build()
		lines := captureArchiveSweepLog()
		defer restoreArchiveSweepLog()
		fixture.writer.deleteErr = &gitrest.StatusError{StatusCode: http.StatusNotFound}

		recorder := fixture.call(
			http.MethodPatch, "/api/v1/tasks/shared-id", `{"assignee":"operator"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(*lines).To(BeEmpty())
		Expect(fixture.index.ArchivedEntries()).To(BeEmpty())
	})

	It("answers 500 read_failed when the live path cannot be read", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-occupant-read-error")
		defer fixture.cleanup()
		fixture.writeArchived(
			"2026/12/01", "Beta", archivedBetaContent(moveBackBetaID, "completed", "Beta"),
		)
		Expect(os.MkdirAll(filepath.Join(fixture.tasksDir, "Beta.md"), 0o700)).To(Succeed())
		fixture.build()

		recorder := fixture.call(
			http.MethodPatch, "/api/v1/tasks/"+moveBackBetaID, `{"assignee":"operator"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusInternalServerError))
		body := fixture.decode(recorder)
		Expect(body["error"]).To(Equal("read_failed"))
		Expect(body["path"]).To(Equal("25 Tasks/Beta.md"))
		Expect(fixture.writer.calls).To(BeEmpty())
	})

	It("answers 500 read_failed when the live occupant frontmatter cannot be parsed", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-occupant-parse-error")
		defer fixture.cleanup()
		fixture.writeLive("Beta", "---\nbad: [unclosed\n---\n\nBroken\n")
		fixture.writeArchived(
			"2026/12/01", "Beta", archivedBetaContent(moveBackBetaID, "completed", "Beta"),
		)
		fixture.build()

		recorder := fixture.call(
			http.MethodPatch, "/api/v1/tasks/"+moveBackBetaID, `{"assignee":"operator"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusInternalServerError))
		body := fixture.decode(recorder)
		Expect(body["error"]).To(Equal("read_failed"))
		Expect(body["path"]).To(Equal("25 Tasks/Beta.md"))
		Expect(fixture.writer.calls).To(BeEmpty())
	})

	It("reopens a live terminal task and deletes its same-identifier archived leftover", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-reopen-live-leftover")
		defer fixture.cleanup()
		fixture.writeLive(
			"Alpha",
			"---\ntask_identifier: task-alpha\nstatus: completed\n---\n\nold\n",
		)
		fixture.writeArchived(
			"2026/12/01", "Alpha",
			archivedBetaContent("task-alpha", "completed", "leftover"),
		)
		fixture.build()

		recorder := fixture.call(
			http.MethodPost, "/api/v1/tasks",
			`{"title":"Alpha","reopen":"terminal","frontmatter":{`+
				`"task_identifier":"task-alpha","status":"in_progress","phase":"execution"},`+
				`"body":"reopened"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(fixture.decode(recorder)["reopened"]).To(Equal(true))
		live, err := os.ReadFile(filepath.Join(fixture.tasksDir, "Alpha.md"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(live)).To(ContainSubstring("reopened"))
		_, err = os.Stat(filepath.Join(
			fixture.tasksDir, "archive", "2026", "12", "01", "Alpha.md",
		))
		Expect(os.IsNotExist(err)).To(BeTrue())
	})

	It("deletes a same-title archived leftover when a reopen mints a new identifier", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-reopen-live-minted-id")
		defer fixture.cleanup()
		fixture.writeLive(
			"Alpha",
			"---\ntask_identifier: old-id\nstatus: completed\n---\n\nold\n",
		)
		fixture.writeArchived(
			"2026/12/01", "Alpha",
			archivedBetaContent("old-id", "completed", "leftover"),
		)
		fixture.build()

		recorder := fixture.call(
			http.MethodPost, "/api/v1/tasks",
			`{"title":"Alpha","reopen":"terminal",`+
				`"frontmatter":{"status":"in_progress","phase":"execution"},"body":"reopened"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		_, err := os.Stat(filepath.Join(
			fixture.tasksDir, "archive", "2026", "12", "01", "Alpha.md",
		))
		Expect(os.IsNotExist(err)).To(BeTrue())
		live, err := os.ReadFile(filepath.Join(fixture.tasksDir, "Alpha.md"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(live)).NotTo(ContainSubstring("task_identifier: old-id"))
	})

	It("deletes a same-title archived copy with a different identifier on a reopen", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-reopen-live-different-id")
		defer fixture.cleanup()
		fixture.writeLive(
			"Alpha",
			"---\ntask_identifier: live-id\nstatus: completed\n---\n\nold\n",
		)
		fixture.writeArchived(
			"2026/12/01", "Alpha",
			archivedBetaContent("other-id", "completed", "leftover"),
		)
		fixture.build()

		recorder := fixture.call(
			http.MethodPost, "/api/v1/tasks",
			`{"title":"Alpha","reopen":"terminal",`+
				`"frontmatter":{"status":"in_progress","phase":"execution"},"body":"reopened"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		_, err := os.Stat(filepath.Join(
			fixture.tasksDir, "archive", "2026", "12", "01", "Alpha.md",
		))
		Expect(os.IsNotExist(err)).To(BeTrue())
	})

	It("deletes a stale-index archived copy found only through ListFiles on a reopen", func() {
		fixture := newArchiveFixture(ctx, "archive-reopen-stale-list", fakeMetrics{})
		defer fixture.cleanup()
		fixture.writeLive(
			"Alpha",
			"---\ntask_identifier: task-alpha\nstatus: completed\n---\n\nold\n",
		)
		fixture.writer.files = []string{"25 Tasks/archive/2026/12/01/Alpha.md"}
		fixture.build()

		recorder := fixture.call(
			http.MethodPost, "/api/v1/tasks",
			`{"title":"Alpha","reopen":"terminal",`+
				`"frontmatter":{"status":"in_progress","phase":"execution"},"body":"reopened"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(fixture.writer.deletes).To(Equal([]string{"25 Tasks/archive/2026/12/01/Alpha.md"}))
	})

	It("refuses a reopen whose supplied identifier shadows another archived page by title", func() {
		fixture := newArchiveDiskFixture(ctx, "archive-reopen-shadow-title")
		defer fixture.cleanup()
		fixture.writeArchived(
			"2026/12/01", "Beta",
			archivedBetaContent("task-beta", "completed", "Beta"),
		)
		fixture.writeArchived(
			"2026/12/01", "Gamma",
			archivedBetaContent("task-gamma", "completed", "Gamma"),
		)
		fixture.build()

		recorder := fixture.call(
			http.MethodPost, "/api/v1/tasks",
			`{"title":"Beta","reopen":"terminal","frontmatter":{`+
				`"task_identifier":"Gamma","status":"in_progress","phase":"execution"},`+
				`"body":"reopened"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusConflict))
		body := fixture.decode(recorder)
		Expect(body["error"]).To(Equal("task_exists"))
		Expect(body["path"]).To(Equal("25 Tasks/archive/2026/12/01/Gamma.md"))
	})
})

func assertMovedBack(fixture *archiveFixture, name string, status int) {
	matches, err := findByBaseName(fixture.vaultPath, name+".md")
	Expect(err).NotTo(HaveOccurred())
	Expect(matches).To(HaveLen(1))
	Expect(matches[0]).To(Equal(filepath.Join(fixture.tasksDir, name+".md")))
	_, err = os.Stat(filepath.Join(
		fixture.tasksDir, "archive", "2026", "12", "01", name+".md",
	))
	Expect(os.IsNotExist(err)).To(BeTrue())
	GinkgoWriter.Printf(
		"move-back status=%d find=%d live=%s archived_exists=false\n",
		status, len(matches), matches[0],
	)
}
