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

var _ = Describe("Goal and topic content endpoints", func() {
	const secret = "test-secret"

	const goalPage = `---
status: in_progress
phase: execution
priority: 2
parent: "[[Parent Goal]]"
---
Tags: [[Goal]] [[tooling]]

---

## Impact

A goal read in full.
`

	// topicPage carries all three shapes the vault writes in a `## Goals`
	// section: a wikilink bullet, a plain-scalar bullet, and nested items under
	// the first bullet. All three declare members.
	const topicPage = `---
status: in_progress
phase: execution
goals: ["[[Linked Goal]]"]
---
Tags: [[Topic]] [[tooling]]

---

## Goals

- [[Google Chat Prototype]] — **first goal**: a wikilink bullet
  - Add Jira Read (seibert-brogrammers) — task declared directly
  - Bring Keys Under the Manifest (seibert-brogrammers) — task declared directly
- Managers Spawn Interactive Workers (private-personal) — **prioritised**: a plain scalar
- ~~[[Retired Member]]~~ — struck through, not a member

## Non-goals

- [[Not A Member]] — outside the section
`

	var (
		ctx       context.Context
		vaultPath string
		router    http.Handler
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-content")
		Expect(err).NotTo(HaveOccurred())

		for _, name := range []string{"24 Goals", "23 Topics", "25 Tasks"} {
			Expect(os.MkdirAll(filepath.Join(vaultPath, name), 0o700)).To(Succeed())
		}
		Expect(os.WriteFile(
			filepath.Join(vaultPath, "24 Goals", "Test Goal.md"), []byte(goalPage), 0o600,
		)).To(Succeed())
		Expect(os.WriteFile(
			filepath.Join(vaultPath, "23 Topics", "Test Topic.md"), []byte(topicPage), 0o600,
		)).To(Succeed())

		links := vaultapi.NewLinkRegistry(vaultapi.NewLinkIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "private-personal",
		}))
		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "private-personal",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
			TopicsDir: "23 Topics",
		}, fakeMetrics{})
		Expect(index.Build(ctx, newTestStore())).To(Succeed())

		router = handler.NewHandler(
			ctx, index, newTestStore(), secret, vaultPath, "25 Tasks", "private-personal",
			&fakeWriter{}, libtime.NewCurrentDateTime(), &recordingPublisher{},
			&fakeRefClient{}, links,
		)
	})

	AfterEach(func() {
		Expect(os.RemoveAll(vaultPath)).To(Succeed())
	})

	call := func(path string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, path, bytes.NewBuffer(nil))
		request.Header.Set("X-Gateway-Secret", secret)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}

	firstID := func(listPath string) string {
		recorder := call(listPath)
		Expect(recorder.Code).To(Equal(http.StatusOK))
		var body struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
		}
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		Expect(body.Items).NotTo(BeEmpty())
		return body.Items[0].ID
	}

	Describe("GET /api/v1/goals/{id}/content", func() {
		It("serves the parsed frontmatter and the body after the fence", func() {
			recorder := call("/api/v1/goals/" + firstID("/api/v1/goals") + "/content")
			Expect(recorder.Code).To(Equal(http.StatusOK))

			var body struct {
				Frontmatter map[string]any `json:"frontmatter"`
				Body        string         `json:"body"`
			}
			Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())

			Expect(body.Frontmatter).To(HaveKeyWithValue("status", "in_progress"))
			Expect(body.Frontmatter).To(HaveKey("phase"))
			Expect(body.Body).NotTo(HavePrefix("---"))
			Expect(body.Body).To(HavePrefix("Tags:"))
			Expect(body.Body).To(ContainSubstring("## Impact"))
		})

		It("serves the frontmatter wikilink targets as a typed field", func() {
			recorder := call("/api/v1/goals/" + firstID("/api/v1/goals") + "/content")
			Expect(recorder.Code).To(Equal(http.StatusOK))

			var body struct {
				WikilinkTargets []string `json:"wikilink_targets"`
			}
			Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
			Expect(body.WikilinkTargets).To(Equal([]string{"Parent Goal"}))
		})

		It("returns 404 for an unknown id", func() {
			recorder := call("/api/v1/goals/does-not-exist/content")
			Expect(recorder.Code).To(Equal(http.StatusNotFound))
		})
	})

	Describe("GET /api/v1/topics/{id}/content", func() {
		It("serves the declared members from all three shapes", func() {
			recorder := call("/api/v1/topics/" + firstID("/api/v1/topics") + "/content")
			Expect(recorder.Code).To(Equal(http.StatusOK))

			var body struct {
				Frontmatter map[string]any `json:"frontmatter"`
				Body        string         `json:"body"`
				Members     []string       `json:"members"`
			}
			Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())

			Expect(body.Frontmatter).To(HaveKeyWithValue("status", "in_progress"))
			Expect(body.Body).NotTo(HavePrefix("---"))
			Expect(body.Members).To(Equal([]string{
				"Google Chat Prototype",
				"Add Jira Read (seibert-brogrammers)",
				"Bring Keys Under the Manifest (seibert-brogrammers)",
				"Managers Spawn Interactive Workers (private-personal)",
			}))
		})

		It("serves the frontmatter wikilink targets as a typed field", func() {
			recorder := call("/api/v1/topics/" + firstID("/api/v1/topics") + "/content")
			Expect(recorder.Code).To(Equal(http.StatusOK))

			var body struct {
				WikilinkTargets []string `json:"wikilink_targets"`
			}
			Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
			Expect(body.WikilinkTargets).To(Equal([]string{"Linked Goal"}))
		})

		It("does not carry members from outside the `## Goals` section", func() {
			recorder := call("/api/v1/topics/" + firstID("/api/v1/topics") + "/content")
			Expect(recorder.Code).To(Equal(http.StatusOK))

			var body struct {
				Members []string `json:"members"`
			}
			Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
			Expect(body.Members).NotTo(ContainElement("Not A Member"))
			Expect(body.Members).NotTo(ContainElement("Retired Member"))
		})
	})
})
