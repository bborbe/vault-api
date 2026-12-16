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
	"github.com/bborbe/vault-api/pkg/stream"
)

// recordingSink captures the row-change events an index publishes, so a spec can
// assert which vault's name a goal/topic write is announced under.
type recordingSink struct {
	events []stream.Event
}

func (s *recordingSink) Publish(ev stream.Event) uint64 {
	s.events = append(s.events, ev)
	return uint64(len(s.events))
}

// A board goal/topic write that names a non-primary vault must resolve the id in
// that vault alone, read that vault's own page, write it through that vault's
// writer and announce the change under that vault's name — the contract task
// writes already had.
var _ = Describe("Multi-vault goal and topic writes", func() {
	const (
		secret       = "test-secret"
		sharedGoalID = "11111111-1111-1111-1111-111111111111"
		onlyPrimary  = "33333333-3333-3333-3333-333333333333"
		onlyAttached = "44444444-4444-4444-4444-444444444444"
		approvableID = "55555555-5555-5555-5555-555555555555"
		sharedTopic  = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
		primaryTopic = "cccccccc-cccc-cccc-cccc-cccccccccccc"
		attachedTop  = "dddddddd-dddd-dddd-dddd-dddddddddddd"
	)

	var (
		ctx           context.Context
		roots         []string
		primary       *vaultapi.Index
		attached      *vaultapi.Index
		primaryRoot   string
		attachedRoot  string
		router        http.Handler
		primaryWriter *fakeWriter
		published     *recordingPublisher
		events        *recordingSink
	)

	goalPage := func(identifier, marker string) string {
		return "---\nstatus: in_progress\nphase: execution\ngoal_identifier: " + identifier +
			"\n---\n\n## Impact\n\n" + marker + "\n"
	}
	topicPage := func(identifier, marker string) string {
		return "---\nstatus: in_progress\nphase: execution\ntopic_identifier: " + identifier +
			"\n---\n\n## Goals\n\n- " + marker + "\n"
	}

	newVault := func(name string, goals, topics map[string]string) (*vaultapi.Index, string) {
		root, err := os.MkdirTemp("", "vault-api-gt-mv-"+name)
		Expect(err).NotTo(HaveOccurred())
		goalsDir := filepath.Join(root, "24 Goals")
		topicsDir := filepath.Join(root, "23 Topics")
		Expect(os.MkdirAll(goalsDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(topicsDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(root, "25 Tasks"), 0o700)).To(Succeed())
		for title, content := range goals {
			Expect(os.WriteFile(
				filepath.Join(goalsDir, title+".md"), []byte(content), 0o600,
			)).To(Succeed())
		}
		for title, content := range topics {
			Expect(os.WriteFile(
				filepath.Join(topicsDir, title+".md"), []byte(content), 0o600,
			)).To(Succeed())
		}
		config := storage.DefaultConfig()
		config.TasksDir = "25 Tasks"
		config.GoalsDir = "24 Goals"
		config.TopicsDir = "23 Topics"
		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: root,
			VaultName: name,
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
			TopicsDir: "23 Topics",
		}, fakeMetrics{})
		Expect(index.Build(ctx, storage.NewPageStorage(config))).To(Succeed())
		roots = append(roots, root)
		return index, root
	}

	call := func(method, path, vault, body string) *httptest.ResponseRecorder {
		if vault != "" {
			path += "?vault=" + url.QueryEscape(vault)
		}
		request := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		request.Header.Set("X-Gateway-Secret", secret)
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}

	pageOf := func(root, dir, title string) string {
		content, err := os.ReadFile(filepath.Join(root, dir, title+".md"))
		Expect(err).To(BeNil())
		return string(content)
	}

	BeforeEach(func() {
		ctx = context.Background()
		roots = nil
		events = &recordingSink{}

		primary, primaryRoot = newVault("private-personal",
			map[string]string{
				"Shared Goal":       goalPage(sharedGoalID, "primary marker"),
				"Only Primary Goal": goalPage(onlyPrimary, "primary only"),
			},
			map[string]string{
				"Shared Topic":       topicPage(sharedTopic, "primary marker"),
				"Only Primary Topic": topicPage(primaryTopic, "primary only"),
			},
		)
		attached, attachedRoot = newVault("seibert-brogrammers",
			map[string]string{
				"Shared Goal":        goalPage(sharedGoalID, "seibert marker"),
				"Only Attached Goal": goalPage(onlyAttached, "attached only"),
				"Approvable Goal": "---\nstatus: next\nphase: todo\ngoal_identifier: " +
					approvableID + "\n---\n\n## Impact\n\nattached only\n",
			},
			map[string]string{
				"Shared Topic":        topicPage(sharedTopic, "seibert marker"),
				"Only Attached Topic": topicPage(attachedTop, "attached only"),
			},
		)
		primary.Attach(attached)
		attached.SetChangeSink(events)
		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, 12, 16, 12, 0, 0, 0, time.UTC))
		// The attached vault gets the production wiring: a writer that really lands
		// bytes in ITS tree, wrapped in the indexing decorator bound to its index.
		primary.SetAttachedWriters(map[string]gitrest.Client{
			"seibert-brogrammers": vaultapi.NewIndexingWriter(
				vaultapi.NewLocalFileWriter(attachedRoot), attached, clock,
			),
		})
		primaryWriter = &fakeWriter{}
		published = &recordingPublisher{}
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

	It("writes a named attached vault's goal into that vault's own tree", func() {
		recorder := call(
			http.MethodPatch, "/api/v1/goals/"+url.PathEscape(sharedGoalID),
			"seibert-brogrammers", `{"flag":true}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK), recorder.Body.String())
		Expect(pageOf(attachedRoot, "24 Goals", "Shared Goal")).To(ContainSubstring("flag: true"))
		Expect(pageOf(primaryRoot, "24 Goals", "Shared Goal")).ToNot(ContainSubstring("flag:"))
		Expect(primaryWriter.calls).To(BeEmpty())
	})

	It("writes a named attached vault's topic into that vault's own tree", func() {
		recorder := call(
			http.MethodPatch, "/api/v1/topics/"+url.PathEscape(sharedTopic),
			"seibert-brogrammers", `{"flag":true}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK), recorder.Body.String())
		Expect(pageOf(attachedRoot, "23 Topics", "Shared Topic")).To(ContainSubstring("flag: true"))
		Expect(pageOf(primaryRoot, "23 Topics", "Shared Topic")).ToNot(ContainSubstring("flag:"))
		Expect(primaryWriter.calls).To(BeEmpty())
	})

	It("never falls back to the primary for an id the named vault does not hold", func() {
		recorder := call(
			http.MethodPatch, "/api/v1/goals/"+url.PathEscape(onlyPrimary),
			"seibert-brogrammers", `{"flag":true}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusNotFound), recorder.Body.String())
		Expect(recorder.Body.String()).To(ContainSubstring("not_found"))
		Expect(primaryWriter.calls).To(BeEmpty())
		Expect(
			pageOf(primaryRoot, "24 Goals", "Only Primary Goal"),
		).ToNot(ContainSubstring("flag:"))

		topicRecorder := call(
			http.MethodPatch, "/api/v1/topics/"+url.PathEscape(primaryTopic),
			"seibert-brogrammers", `{"flag":true}`,
		)
		Expect(topicRecorder.Code).To(Equal(http.StatusNotFound), topicRecorder.Body.String())
		Expect(primaryWriter.calls).To(BeEmpty())
	})

	It("answers 404 unknown_vault for a vault name this instance does not serve", func() {
		recorder := call(
			http.MethodPatch, "/api/v1/goals/"+url.PathEscape(sharedGoalID),
			"no-such-vault", `{"flag":true}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusNotFound), recorder.Body.String())
		Expect(recorder.Body.String()).To(ContainSubstring("unknown_vault"))
		Expect(primaryWriter.calls).To(BeEmpty())
		Expect(pageOf(attachedRoot, "24 Goals", "Shared Goal")).ToNot(ContainSubstring("flag:"))
	})

	It("resolves a vault name case-insensitively", func() {
		recorder := call(
			http.MethodPatch, "/api/v1/goals/"+url.PathEscape(sharedGoalID),
			"SEIBERT-BROGRAMMERS", `{"flag":true}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK), recorder.Body.String())
		Expect(pageOf(attachedRoot, "24 Goals", "Shared Goal")).To(ContainSubstring("flag: true"))
		Expect(primaryWriter.calls).To(BeEmpty())
	})

	It("approves a goal in the named vault's own tree", func() {
		recorder := call(
			http.MethodPost, "/api/v1/goals/"+url.PathEscape(approvableID)+"/approve",
			"seibert-brogrammers", `{"approved_by":"operator"}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK), recorder.Body.String())
		content := pageOf(attachedRoot, "24 Goals", "Approvable Goal")
		Expect(content).To(ContainSubstring("approved_by: operator"))
		Expect(content).To(ContainSubstring("phase: planning"))
		Expect(primaryWriter.calls).To(BeEmpty())
	})

	It("clears a field on a topic in the named vault's own tree", func() {
		Expect(call(
			http.MethodPatch, "/api/v1/topics/"+url.PathEscape(sharedTopic),
			"seibert-brogrammers", `{"flag":true}`,
		).Code).To(Equal(http.StatusOK))
		Expect(pageOf(attachedRoot, "23 Topics", "Shared Topic")).To(ContainSubstring("flag: true"))

		recorder := call(
			http.MethodDelete,
			"/api/v1/topics/"+url.PathEscape(sharedTopic)+"/fields/flag",
			"seibert-brogrammers", "",
		)
		Expect(recorder.Code).To(Equal(http.StatusNoContent), recorder.Body.String())
		Expect(pageOf(attachedRoot, "23 Topics", "Shared Topic")).ToNot(ContainSubstring("flag:"))
		Expect(primaryWriter.calls).To(BeEmpty())
	})

	It("keeps an unnamed goal write on the primary vault", func() {
		recorder := call(
			http.MethodPatch, "/api/v1/goals/"+url.PathEscape(sharedGoalID),
			"", `{"flag":true}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK), recorder.Body.String())
		Expect(primaryWriter.calls).To(HaveLen(1))
		Expect(primaryWriter.calls[0].path).To(Equal("24 Goals/Shared Goal.md"))
		Expect(pageOf(attachedRoot, "24 Goals", "Shared Goal")).ToNot(ContainSubstring("flag:"))
	})

	It("refuses an attached goal write when this instance has no writer for that vault", func() {
		primary.SetAttachedWriters(nil)
		recorder := call(
			http.MethodPatch, "/api/v1/goals/"+url.PathEscape(sharedGoalID),
			"seibert-brogrammers", `{"flag":true}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusServiceUnavailable), recorder.Body.String())
		Expect(recorder.Body.String()).To(ContainSubstring("vault_write_unavailable"))
		Expect(primaryWriter.calls).To(BeEmpty())
		Expect(pageOf(attachedRoot, "24 Goals", "Shared Goal")).ToNot(ContainSubstring("flag:"))
	})

	It("announces the goal change event under the vault that was written", func() {
		recorder := call(
			http.MethodPatch, "/api/v1/goals/"+url.PathEscape(sharedGoalID),
			"seibert-brogrammers", `{"flag":true}`,
		)
		Expect(recorder.Code).To(Equal(http.StatusOK), recorder.Body.String())
		Expect(events.events).To(ContainElement(SatisfyAll(
			HaveField("Kind", "goal"),
			HaveField("Vault", "seibert-brogrammers"),
			HaveField("ID", sharedGoalID),
		)))
	})

	It("serves the named vault's goal read without touching the other vault", func() {
		request := func(id, vault string) *httptest.ResponseRecorder {
			path := "/api/v1/goals/" + url.PathEscape(id)
			if vault != "" {
				path += "?vault=" + url.QueryEscape(vault)
			}
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("X-Gateway-Secret", secret)
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, req)
			return recorder
		}

		attachedRead := request(sharedGoalID, "seibert-brogrammers")
		Expect(attachedRead.Code).To(Equal(http.StatusOK), attachedRead.Body.String())
		Expect(attachedRead.Body.String()).To(ContainSubstring("seibert-brogrammers"))

		primaryRead := request(sharedGoalID, "private-personal")
		Expect(primaryRead.Code).To(Equal(http.StatusOK), primaryRead.Body.String())
		Expect(primaryRead.Body.String()).To(ContainSubstring("private-personal"))

		Expect(request(onlyPrimary, "seibert-brogrammers").Code).
			To(Equal(http.StatusNotFound))
		unknown := request(sharedGoalID, "no-such-vault")
		Expect(unknown.Code).To(Equal(http.StatusNotFound))
		Expect(unknown.Body.String()).To(ContainSubstring("unknown_vault"))

		unnamed := request(sharedGoalID, "")
		Expect(unnamed.Code).To(Equal(http.StatusOK), unnamed.Body.String())
		Expect(unnamed.Body.String()).To(ContainSubstring("private-personal"))
	})

	It("serves the named vault's topic read without touching the other vault", func() {
		request := func(id, vault string) *httptest.ResponseRecorder {
			path := "/api/v1/topics/" + url.PathEscape(id)
			if vault != "" {
				path += "?vault=" + url.QueryEscape(vault)
			}
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("X-Gateway-Secret", secret)
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, req)
			return recorder
		}

		attachedRead := request(sharedTopic, "seibert-brogrammers")
		Expect(attachedRead.Code).To(Equal(http.StatusOK), attachedRead.Body.String())
		var attachedItem vaultapi.TopicItem
		Expect(json.Unmarshal(attachedRead.Body.Bytes(), &attachedItem)).To(Succeed())
		Expect(attachedItem.Vault).To(Equal("seibert-brogrammers"))

		primaryRead := request(sharedTopic, "private-personal")
		Expect(primaryRead.Code).To(Equal(http.StatusOK), primaryRead.Body.String())
		var primaryItem vaultapi.TopicItem
		Expect(json.Unmarshal(primaryRead.Body.Bytes(), &primaryItem)).To(Succeed())
		Expect(primaryItem.Vault).To(Equal("private-personal"))

		Expect(request(primaryTopic, "seibert-brogrammers").Code).
			To(Equal(http.StatusNotFound))
		unknown := request(sharedTopic, "no-such-vault")
		Expect(unknown.Code).To(Equal(http.StatusNotFound))
		Expect(unknown.Body.String()).To(ContainSubstring("unknown_vault"))
	})

	It("returns the named vault's item in the goal read body", func() {
		recorder := call(
			http.MethodGet, "/api/v1/goals/"+url.PathEscape(sharedGoalID),
			"seibert-brogrammers", "",
		)
		Expect(recorder.Code).To(Equal(http.StatusOK), recorder.Body.String())
		var item vaultapi.GoalItem
		Expect(json.Unmarshal(recorder.Body.Bytes(), &item)).To(Succeed())
		Expect(item.Vault).To(Equal("seibert-brogrammers"))
		Expect(item.Title).To(Equal("Shared Goal"))
		Expect(strings.TrimSpace(item.Path)).To(Equal("24 Goals/Shared Goal.md"))
	})
})
