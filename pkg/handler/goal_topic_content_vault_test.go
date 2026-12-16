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

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/handler"
)

// The /content routes are vault-addressed: a colliding id must serve the vault
// the caller named, or be refused when the caller named none, never silently
// resolved to whichever vault the index reached first.
var _ = Describe("Vault-addressed goal and topic content endpoints", func() {
	const secret = "test-secret"

	topicPage := func(members ...string) string {
		page := "---\nstatus: in_progress\nphase: execution\n---\nTags: [[Topic]] [[tooling]]\n\n---\n\n## Goals\n\n"
		for _, member := range members {
			page += "- [[" + member + "]] — member\n"
		}
		return page
	}

	goalPage := func(marker string) string {
		return "---\nstatus: in_progress\nphase: execution\n---\nTags: [[Goal]] [[tooling]]\n\n---\n\n## Impact\n\n" +
			marker + "\n"
	}

	var (
		ctx     context.Context
		roots   []string
		router  http.Handler
		primary *vaultapi.Index
	)

	newVault := func(name string, topics, goals map[string]string) (*vaultapi.Index, string) {
		root, err := os.MkdirTemp("", "vault-api-content-vault-"+name)
		Expect(err).NotTo(HaveOccurred())
		for _, dir := range []string{"24 Goals", "23 Topics", "25 Tasks"} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o700)).To(Succeed())
		}
		for title, content := range topics {
			Expect(os.WriteFile(
				filepath.Join(root, "23 Topics", title+".md"), []byte(content), 0o600,
			)).To(Succeed())
		}
		for title, content := range goals {
			Expect(os.WriteFile(
				filepath.Join(root, "24 Goals", title+".md"), []byte(content), 0o600,
			)).To(Succeed())
		}
		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: root,
			VaultName: name,
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
			TopicsDir: "23 Topics",
		}, fakeMetrics{})
		Expect(index.Build(ctx, newTestStore())).To(Succeed())
		return index, root
	}

	call := func(path string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, path, bytes.NewBuffer(nil))
		request.Header.Set("X-Gateway-Secret", secret)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}

	topicMembers := func(path string) (int, []string) {
		recorder := call(path)
		if recorder.Code != http.StatusOK {
			return recorder.Code, nil
		}
		var body struct {
			Members []string `json:"members"`
		}
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		return recorder.Code, body.Members
	}

	goalBody := func(path string) (int, string) {
		recorder := call(path)
		if recorder.Code != http.StatusOK {
			return recorder.Code, ""
		}
		var body struct {
			Body string `json:"body"`
		}
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		return recorder.Code, body.Body
	}

	BeforeEach(func() {
		ctx = context.Background()
		roots = nil
		var primaryRoot, attachedRoot string
		primary, primaryRoot = newVault(
			"private-personal",
			map[string]string{
				"Collaborative AI Workspace": topicPage("Alpha", "Beta"),
				"Unique Topic":               topicPage("Solo"),
			},
			map[string]string{
				"Colliding Goal": goalPage("private marker"),
				"Unique Goal":    goalPage("unique marker"),
			},
		)
		var attached *vaultapi.Index
		attached, attachedRoot = newVault(
			"seibert-personal",
			map[string]string{
				"Collaborative AI Workspace": topicPage("Gamma", "Delta", "Epsilon"),
			},
			map[string]string{
				"Colliding Goal": goalPage("seibert marker"),
			},
		)
		roots = []string{primaryRoot, attachedRoot}
		primary.Attach(attached)

		router = handler.NewHandler(
			ctx, primary, newTestStore(), secret, primaryRoot, "25 Tasks", "private-personal",
			&fakeWriter{}, libtime.NewCurrentDateTime(), &recordingPublisher{},
			&fakeRefClient{}, nil,
		)
	})

	AfterEach(func() {
		for _, root := range roots {
			Expect(os.RemoveAll(root)).To(Succeed())
		}
	})

	Describe("GET /api/v1/topics/{id}/content", func() {
		It("serves each vault's own page when the vault is named", func() {
			code, members := topicMembers(
				"/api/v1/topics/collaborative-ai-workspace/content?vault=private-personal",
			)
			Expect(code).To(Equal(http.StatusOK))
			Expect(members).To(Equal([]string{"Alpha", "Beta"}))

			code, members = topicMembers(
				"/api/v1/topics/collaborative-ai-workspace/content?vault=seibert-personal",
			)
			Expect(code).To(Equal(http.StatusOK))
			Expect(members).To(Equal([]string{"Gamma", "Delta", "Epsilon"}))
		})

		It("refuses an unqualified colliding id with 409 naming the candidates", func() {
			recorder := call("/api/v1/topics/collaborative-ai-workspace/content")
			Expect(recorder.Code).To(Equal(http.StatusConflict))
			var body struct {
				Error  string   `json:"error"`
				Vaults []string `json:"vaults"`
			}
			Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
			Expect(body.Error).To(Equal("ambiguous_name"))
			Expect(body.Vaults).To(Equal([]string{"private-personal", "seibert-personal"}))
		})

		It("still serves an unqualified id held by exactly one vault", func() {
			code, members := topicMembers("/api/v1/topics/unique-topic/content")
			Expect(code).To(Equal(http.StatusOK))
			Expect(members).To(Equal([]string{"Solo"}))
		})

		It("returns 404 unknown_vault for a vault this instance does not serve", func() {
			recorder := call("/api/v1/topics/collaborative-ai-workspace/content?vault=nowhere")
			Expect(recorder.Code).To(Equal(http.StatusNotFound))
			var body struct {
				Error string `json:"error"`
			}
			Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
			Expect(body.Error).To(Equal("unknown_vault"))
		})
	})

	Describe("GET /api/v1/goals/{id}/content", func() {
		It("serves each vault's own page when the vault is named", func() {
			code, body := goalBody(
				"/api/v1/goals/colliding-goal/content?vault=private-personal",
			)
			Expect(code).To(Equal(http.StatusOK))
			Expect(body).To(ContainSubstring("private marker"))
			Expect(body).NotTo(ContainSubstring("seibert marker"))

			code, body = goalBody(
				"/api/v1/goals/colliding-goal/content?vault=seibert-personal",
			)
			Expect(code).To(Equal(http.StatusOK))
			Expect(body).To(ContainSubstring("seibert marker"))
			Expect(body).NotTo(ContainSubstring("private marker"))
		})

		It("refuses an unqualified colliding id with 409 naming the candidates", func() {
			recorder := call("/api/v1/goals/colliding-goal/content")
			Expect(recorder.Code).To(Equal(http.StatusConflict))
			var body struct {
				Error  string   `json:"error"`
				Vaults []string `json:"vaults"`
			}
			Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
			Expect(body.Error).To(Equal("ambiguous_name"))
			Expect(body.Vaults).To(Equal([]string{"private-personal", "seibert-personal"}))
		})

		It("still serves an unqualified id held by exactly one vault", func() {
			code, body := goalBody("/api/v1/goals/unique-goal/content")
			Expect(code).To(Equal(http.StatusOK))
			Expect(body).To(ContainSubstring("unique marker"))
		})

		It("returns 404 unknown_vault for a vault this instance does not serve", func() {
			recorder := call("/api/v1/goals/colliding-goal/content?vault=nowhere")
			Expect(recorder.Code).To(Equal(http.StatusNotFound))
			var body struct {
				Error string `json:"error"`
			}
			Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
			Expect(body.Error).To(Equal("unknown_vault"))
		})
	})
})
