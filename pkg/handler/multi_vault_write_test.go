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
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/gitrest"
	"github.com/bborbe/vault-api/pkg/handler"
)

// A board write that names a non-primary vault must land in that vault's tree.
// The local board serves every configured vault, but its writes resolved through
// the primary index only, so a write to a private-trading task answered
// `404 not_found` and could not land at all.
//
// The write therefore names its vault. These specs pin the two properties that
// make the name safe: the named vault is the only one written, and an id that
// vault does not hold is a 404 rather than a write somewhere else.
var _ = Describe("Multi-vault task writes", func() {
	const secret = "test-secret"

	var (
		ctx          context.Context
		roots        []string
		primary      *vaultapi.Index
		attached     *vaultapi.Index
		primaryRoot  string
		attachedRoot string
		router       http.Handler
		// primaryWriter records what the primary vault's writer was asked to
		// write. An attached-vault write must leave it untouched.
		primaryWriter *fakeWriter
		published     *recordingPublisher
	)

	newVault := func(name string, tasks map[string]string) (*vaultapi.Index, string) {
		root, err := os.MkdirTemp("", "vault-api-mv-"+name)
		Expect(err).To(BeNil())
		tasksDir := filepath.Join(root, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(root, "24 Goals"), 0o700)).To(Succeed())
		for title, content := range tasks {
			Expect(os.WriteFile(
				filepath.Join(tasksDir, title+".md"), []byte(content), 0o600,
			)).To(Succeed())
		}
		config := storage.DefaultConfig()
		config.TasksDir = "25 Tasks"
		config.GoalsDir = "24 Goals"
		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: root,
			VaultName: name,
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, fakeMetrics{})
		Expect(index.Build(ctx, storage.NewPageStorage(config))).To(Succeed())
		roots = append(roots, root)
		return index, root
	}

	// taskPage is a task page carrying an explicit identifier, so both vaults can
	// hold the SAME id — the case that makes a vault-less write ambiguous.
	taskPage := func(identifier string) string {
		return "---\ntask_identifier: " + identifier +
			"\nstatus: in_progress\nrole: agent\n---\n\nBody\n"
	}

	// answerablePage carries the section the answers route edits.
	answerablePage := func(identifier string) string {
		return "---\ntask_identifier: " + identifier +
			"\nstatus: in_progress\nrole: agent\n---\n\n" +
			"# Open Questions\n\n1. Which database?\n2. Which region?\n"
	}

	patch := func(id, vault string, fields map[string]any) *httptest.ResponseRecorder {
		body, err := json.Marshal(fields)
		Expect(err).To(BeNil())
		path := "/api/v1/tasks/" + url.PathEscape(id)
		if vault != "" {
			path += "?vault=" + url.QueryEscape(vault)
		}
		request := httptest.NewRequest(http.MethodPatch, path, bytes.NewBuffer(body))
		request.Header.Set("X-Gateway-Secret", secret)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}

	flagOf := func(root, title string) string {
		content, err := os.ReadFile(filepath.Join(root, "25 Tasks", title+".md"))
		Expect(err).To(BeNil())
		for _, line := range strings.Split(string(content), "\n") {
			if strings.HasPrefix(line, "flag:") {
				return strings.TrimSpace(strings.TrimPrefix(line, "flag:"))
			}
		}
		return ""
	}

	// call issues one request against the router, naming the vault when asked.
	call := func(method, path, vault, body string) *httptest.ResponseRecorder {
		if vault != "" {
			path += "?vault=" + url.QueryEscape(vault)
		}
		request := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		request.Header.Set("X-Gateway-Secret", secret)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}

	// pageOf returns a vault page's content, so a spec can assert what landed.
	pageOf := func(root, title string) string {
		content, err := os.ReadFile(filepath.Join(root, "25 Tasks", title+".md"))
		Expect(err).To(BeNil())
		return string(content)
	}

	BeforeEach(func() {
		ctx = context.Background()
		roots = nil
		primary, primaryRoot = newVault("private-personal", map[string]string{
			"Shared Task":  taskPage("22222222-2222-2222-2222-222222222222"),
			"Only Primary": taskPage("33333333-3333-3333-3333-333333333333"),
		})
		attached, attachedRoot = newVault("private-trading", map[string]string{
			"Shared Task":     taskPage("22222222-2222-2222-2222-222222222222"),
			"Only Trading":    taskPage("44444444-4444-4444-4444-444444444444"),
			"Answerable Task": answerablePage("55555555-5555-5555-5555-555555555555"),
		})
		primary.Attach(attached)
		// The attached vault gets a writer that really lands bytes in ITS tree, so
		// the spec can assert the file changed where it should.
		primary.SetAttachedWriters(map[string]gitrest.Client{
			"private-trading": vaultapi.NewLocalFileWriter(attachedRoot),
		})

		primaryWriter = &fakeWriter{}
		published = &recordingPublisher{}
		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, 12, 11, 12, 0, 0, 0, time.UTC))
		router = handler.NewHandler(
			ctx, primary, newTestStore(), secret, primaryRoot, "25 Tasks", "private-personal",
			primaryWriter, clock, published, &fakeRefClient{}, nil,
		)
	})

	AfterEach(func() {
		for _, root := range roots {
			Expect(os.RemoveAll(root)).To(Succeed())
		}
	})

	It("writes a named attached vault's task into that vault's own tree", func() {
		recorder := patch(
			"22222222-2222-2222-2222-222222222222", "private-trading",
			map[string]any{"flag": true},
		)
		Expect(recorder.Code).To(Equal(http.StatusOK), recorder.Body.String())
		Expect(flagOf(attachedRoot, "Shared Task")).To(Equal("true"))
		// The primary vault holds a task under the same id and must be untouched.
		Expect(flagOf(primaryRoot, "Shared Task")).To(BeEmpty())
		Expect(primaryWriter.calls).To(BeEmpty())
	})

	It("never writes into the primary vault for a write naming an attached vault", func() {
		// The id exists ONLY in the primary. Naming the attached vault must not
		// fall back to the primary — that fallback is the whole defect.
		recorder := patch(
			"33333333-3333-3333-3333-333333333333", "private-trading",
			map[string]any{"flag": true},
		)
		Expect(recorder.Code).To(Equal(http.StatusNotFound), recorder.Body.String())
		Expect(recorder.Body.String()).To(ContainSubstring("not_found"))
		Expect(primaryWriter.calls).To(BeEmpty())
		Expect(flagOf(primaryRoot, "Only Primary")).To(BeEmpty())
	})

	It("never writes into an attached vault for a write naming the primary vault", func() {
		recorder := patch(
			"44444444-4444-4444-4444-444444444444", "private-personal",
			map[string]any{"flag": true},
		)
		Expect(recorder.Code).To(Equal(http.StatusNotFound), recorder.Body.String())
		Expect(flagOf(attachedRoot, "Only Trading")).To(BeEmpty())
	})

	It("answers 404 for a vault name this instance does not serve", func() {
		recorder := patch(
			"44444444-4444-4444-4444-444444444444", "no-such-vault",
			map[string]any{"flag": true},
		)
		Expect(recorder.Code).To(Equal(http.StatusNotFound), recorder.Body.String())
		Expect(primaryWriter.calls).To(BeEmpty())
		Expect(flagOf(attachedRoot, "Only Trading")).To(BeEmpty())
	})

	It("answers 404 for an id no vault holds, named or not", func() {
		for _, vault := range []string{"", "private-personal", "private-trading"} {
			recorder := patch("99999999-9999-9999-9999-999999999999", vault,
				map[string]any{"flag": true})
			Expect(recorder.Code).To(Equal(http.StatusNotFound), vault)
		}
		Expect(primaryWriter.calls).To(BeEmpty())
	})

	It("keeps an unnamed write on the primary vault", func() {
		recorder := patch(
			"33333333-3333-3333-3333-333333333333", "", map[string]any{"flag": true},
		)
		Expect(recorder.Code).To(Equal(http.StatusOK), recorder.Body.String())
		Expect(primaryWriter.calls).To(HaveLen(1))
		Expect(primaryWriter.calls[0].path).To(Equal("25 Tasks/Only Primary.md"))
		// An unnamed write is never redirected into an attached vault either.
		Expect(flagOf(attachedRoot, "Only Trading")).To(BeEmpty())
	})

	It("recognises the primary vault by its registered name, not only its event name", func() {
		// A deployment may set --event-vault-name away from --vault-name. A write
		// naming the REGISTERED name must still reach the primary, or every board
		// write to the primary vault would answer 404 in that configuration.
		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, 12, 11, 12, 0, 0, 0, time.UTC))
		eventNamedRouter := handler.NewHandler(
			ctx, primary, newTestStore(), secret, primaryRoot, "25 Tasks", "personal",
			primaryWriter, clock, published, &fakeRefClient{}, nil,
		)
		body, err := json.Marshal(map[string]any{"flag": true})
		Expect(err).To(BeNil())
		request := httptest.NewRequest(
			http.MethodPatch,
			"/api/v1/tasks/"+url.PathEscape("33333333-3333-3333-3333-333333333333")+
				"?vault=private-personal",
			bytes.NewBuffer(body),
		)
		request.Header.Set("X-Gateway-Secret", secret)
		recorder := httptest.NewRecorder()
		eventNamedRouter.ServeHTTP(recorder, request)

		Expect(recorder.Code).To(Equal(http.StatusOK), recorder.Body.String())
		Expect(primaryWriter.calls).To(HaveLen(1))
		Expect(primaryWriter.calls[0].path).To(Equal("25 Tasks/Only Primary.md"))
	})

	It("refuses an attached write when this instance has no writer for that vault", func() {
		// The git-rest deployment: one repository URL, so an attached vault's file
		// has nowhere to go. A refusal is the only honest answer.
		primary.SetAttachedWriters(nil)
		recorder := patch(
			"44444444-4444-4444-4444-444444444444", "private-trading",
			map[string]any{"flag": true},
		)
		Expect(recorder.Code).To(Equal(http.StatusServiceUnavailable), recorder.Body.String())
		Expect(recorder.Body.String()).To(ContainSubstring("vault_write_unavailable"))
		Expect(primaryWriter.calls).To(BeEmpty())
		Expect(flagOf(attachedRoot, "Only Trading")).To(BeEmpty())
	})

	It("publishes the change event under the vault that was written", func() {
		recorder := patch(
			"44444444-4444-4444-4444-444444444444", "private-trading",
			map[string]any{"flag": true},
		)
		Expect(recorder.Code).To(Equal(http.StatusOK), recorder.Body.String())
		Expect(published.changed).To(HaveLen(1))
		Expect(string(published.changed[0].Vault)).To(Equal("private-trading"))
	})

	It("serves the named vault's read without touching the other vault", func() {
		for _, tc := range []struct{ id, vault, want string }{
			{"33333333-3333-3333-3333-333333333333", "private-personal", "Only Primary"},
			{"44444444-4444-4444-4444-444444444444", "private-trading", "Only Trading"},
			// An id the named vault does not hold is a 404 even though the other
			// vault holds it.
			{"33333333-3333-3333-3333-333333333333", "private-trading", ""},
		} {
			request := httptest.NewRequest(
				http.MethodGet,
				"/api/v1/tasks/"+url.PathEscape(tc.id)+"?vault="+url.QueryEscape(tc.vault),
				nil,
			)
			request.Header.Set("X-Gateway-Secret", secret)
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			if tc.want == "" {
				Expect(recorder.Code).To(Equal(http.StatusNotFound), tc.vault)
				continue
			}
			Expect(recorder.Code).To(Equal(http.StatusOK), tc.vault)
			Expect(recorder.Body.String()).To(ContainSubstring(tc.want), tc.vault)
		}
	})

	It("serves a named attached vault's read on a read-only instance with no writer", func() {
		// MULTI_VAULT=true, LOCAL_WRITE=false: a read must not require a writer.
		// Before the read path was separated from the write resolver, a named read
		// on an attached vault answered 503 vault_write_unavailable — the mode where
		// a named read matters most.
		primary.SetAttachedWriters(nil)
		request := httptest.NewRequest(
			http.MethodGet,
			"/api/v1/tasks/"+url.PathEscape("44444444-4444-4444-4444-444444444444")+
				"?vault="+url.QueryEscape("private-trading"),
			nil,
		)
		request.Header.Set("X-Gateway-Secret", secret)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		Expect(recorder.Code).To(Equal(http.StatusOK), recorder.Body.String())
		Expect(recorder.Body.String()).To(ContainSubstring("Only Trading"))
	})

	It("writes an answers patch into the named vault's own tree", func() {
		// The answers route renders its own bytes; it must hand them to the
		// document's writer, or they land at the attached page's path inside the
		// primary tree.
		recorder := call(
			http.MethodPatch,
			"/api/v1/tasks/"+url.PathEscape("55555555-5555-5555-5555-555555555555")+"/answers",
			"private-trading",
			`{"answers":[{"index":1,"answer":"us-east-1"}]}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK), recorder.Body.String())
		Expect(pageOf(attachedRoot, "Answerable Task")).
			To(ContainSubstring("1. Which database? → **us-east-1**"))
		Expect(primaryWriter.calls).To(BeEmpty())
	})

	It("replaces the body of a task in the named vault's own tree", func() {
		recorder := call(
			http.MethodPut,
			"/api/v1/tasks/"+url.PathEscape("44444444-4444-4444-4444-444444444444")+"/content",
			"private-trading",
			`{"body":"replaced body\n"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK), recorder.Body.String())
		Expect(pageOf(attachedRoot, "Only Trading")).To(ContainSubstring("replaced body"))
		Expect(primaryWriter.calls).To(BeEmpty())
	})

	It("clears a field on a task in the named vault's own tree", func() {
		// Flag first, so the clear has something to remove and the assertion can
		// tell a landed clear from a no-op.
		Expect(patch(
			"44444444-4444-4444-4444-444444444444", "private-trading",
			map[string]any{"flag": true},
		).Code).To(Equal(http.StatusOK))
		Expect(flagOf(attachedRoot, "Only Trading")).To(Equal("true"))

		recorder := call(
			http.MethodDelete,
			"/api/v1/tasks/"+url.PathEscape("44444444-4444-4444-4444-444444444444")+
				"/fields/flag",
			"private-trading",
			"",
		)
		Expect(recorder.Code).To(Equal(http.StatusNoContent), recorder.Body.String())
		Expect(flagOf(attachedRoot, "Only Trading")).To(BeEmpty())
		Expect(primaryWriter.calls).To(BeEmpty())
	})

	It("re-addresses a task in the named vault's own tree", func() {
		recorder := call(
			http.MethodPost,
			"/api/v1/tasks/"+url.PathEscape("44444444-4444-4444-4444-444444444444")+
				"/readdress",
			"private-trading",
			`{"task_identifier":"66666666-6666-6666-6666-666666666666"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK), recorder.Body.String())
		Expect(pageOf(attachedRoot, "Only Trading")).
			To(ContainSubstring("66666666-6666-6666-6666-666666666666"))
		Expect(primaryWriter.calls).To(BeEmpty())
	})

	It("resolves a vault name case-insensitively, like the list queries", func() {
		recorder := patch(
			"44444444-4444-4444-4444-444444444444", "PRIVATE-TRADING",
			map[string]any{"flag": true},
		)
		Expect(recorder.Code).To(Equal(http.StatusOK), recorder.Body.String())
		Expect(flagOf(attachedRoot, "Only Trading")).To(Equal("true"))
		Expect(primaryWriter.calls).To(BeEmpty())
	})

	It("serves a goal write naming a non-primary vault instead of refusing it with 501", func() {
		// Goal and topic writes now resolve inside the named vault, so the old
		// primary-only 501 is gone; an id the named vault does not hold is a 404.
		recorder := call(
			http.MethodPatch,
			"/api/v1/goals/"+url.PathEscape("Some Goal"),
			"private-trading",
			`{"flag":true}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusNotFound), recorder.Body.String())
		Expect(recorder.Body.String()).ToNot(ContainSubstring("vault_write_unsupported"))
		Expect(recorder.Body.String()).To(ContainSubstring("not_found"))
		Expect(primaryWriter.calls).To(BeEmpty())
	})

	It("refuses a create naming a non-primary vault", func() {
		recorder := call(
			http.MethodPost,
			"/api/v1/tasks",
			"private-trading",
			`{"title":"Brand New Task","body":"body\n"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusNotImplemented), recorder.Body.String())
		Expect(recorder.Body.String()).To(ContainSubstring("vault_write_unsupported"))
		Expect(primaryWriter.calls).To(BeEmpty())
	})
})
