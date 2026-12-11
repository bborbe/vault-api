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
	"time"

	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/handler"
)

// The board's per-view fetch depends on three filters that used to be absent or
// single-valued: vault, and multi-value status/phase. These specs pin the wire
// behaviour so a refactor cannot silently widen a query back to the whole vault.
var _ = Describe("Task list filters", func() {
	const secret = "test-secret"

	var (
		ctx    context.Context
		router http.Handler
	)

	newVault := func(name string, tasks map[string]string) (*vaultapi.Index, string) {
		root := GinkgoT().TempDir()
		tasksDir := filepath.Join(root, "25 Tasks")
		Expect(os.MkdirAll(tasksDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(root, "24 Goals"), 0o700)).To(Succeed())
		for title, frontmatter := range tasks {
			Expect(os.WriteFile(
				filepath.Join(tasksDir, title+".md"),
				[]byte("---\n"+frontmatter+"\n---\n\nBody\n"),
				0o600,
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
		return index, root
	}

	call := func(path string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, path, bytes.NewBufferString(""))
		request.Header.Set("X-Gateway-Secret", secret)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}

	type listBody struct {
		Items []struct {
			Title  string `json:"title"`
			Vault  string `json:"vault"`
			Status string `json:"status"`
			Phase  string `json:"phase"`
		} `json:"items"`
		Total int `json:"total"`
	}

	list := func(path string) (listBody, int) {
		recorder := call(path)
		var body listBody
		if recorder.Code == http.StatusOK {
			Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		}
		return body, recorder.Code
	}

	titles := func(body listBody) []string {
		out := make([]string, 0, len(body.Items))
		for _, item := range body.Items {
			out = append(out, item.Title)
		}
		return out
	}

	errorCode := func(recorder *httptest.ResponseRecorder) string {
		var body struct {
			Error string `json:"error"`
		}
		Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
		return body.Error
	}

	BeforeEach(func() {
		ctx = context.Background()
		primary, primaryRoot := newVault("private-personal", map[string]string{
			"Alpha":   "status: in_progress\nphase: execution\nassignee: bborbe\n",
			"Bravo":   "status: completed\nphase: done\nassignee: bborbe\n",
			"Charlie": "status: next\nphase: todo\n",
		})
		attached, _ := newVault("seibert-brogrammers", map[string]string{
			"Delta": "status: in_progress\nphase: execution\n",
		})
		primary.Attach(attached)

		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, 12, 2, 12, 0, 0, 0, time.UTC))
		router = handler.NewHandler(
			ctx, primary, newTestStore(), secret, primaryRoot, "25 Tasks", "private-personal",
			&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
		)
	})

	It("filters by vault", func() {
		body, code := list("/api/v1/tasks?vault=private-personal")
		Expect(code).To(Equal(http.StatusOK))
		Expect(titles(body)).To(ConsistOf("Alpha", "Bravo", "Charlie"))
		for _, item := range body.Items {
			Expect(item.Vault).To(Equal("private-personal"))
		}

		body, code = list("/api/v1/tasks?vault=seibert-brogrammers")
		Expect(code).To(Equal(http.StatusOK))
		Expect(titles(body)).To(ConsistOf("Delta"))

		body, code = list("/api/v1/tasks?vault=no-such-vault")
		Expect(code).To(Equal(http.StatusOK))
		Expect(body.Items).To(BeEmpty())
	})

	It("accepts multiple status values as a union", func() {
		repeated, code := list("/api/v1/tasks?status=in_progress&status=completed")
		Expect(code).To(Equal(http.StatusOK))
		Expect(titles(repeated)).To(ConsistOf("Alpha", "Bravo", "Delta"))

		csv, code := list("/api/v1/tasks?status=in_progress,completed")
		Expect(code).To(Equal(http.StatusOK))
		Expect(titles(csv)).To(ConsistOf("Alpha", "Bravo", "Delta"))

		// The union intersects with the other filters rather than widening them.
		narrowed, code := list(
			"/api/v1/tasks?status=in_progress&status=completed&vault=private-personal",
		)
		Expect(code).To(Equal(http.StatusOK))
		Expect(titles(narrowed)).To(ConsistOf("Alpha", "Bravo"))
	})

	It("accepts multiple phase values as a union", func() {
		body, code := list("/api/v1/tasks?phase=execution&phase=done")
		Expect(code).To(Equal(http.StatusOK))
		Expect(titles(body)).To(ConsistOf("Alpha", "Bravo", "Delta"))
	})

	It("names the excluded pages and scopes the count to the requested vault", func() {
		// A bare warning count is not attributable, and it used to be summed
		// across every attached vault while `items` was filtered by `vault` — so
		// a caller asking for one vault read a count describing a population its
		// own items could not be reconciled against.
		primary, primaryRoot := newVault("private-personal", map[string]string{
			"Alpha":  "status: next\nphase: todo\n",
			"Broken": "foo: [",
		})
		attached, _ := newVault("seibert-brogrammers", map[string]string{
			"AlsoBroken": "foo: [",
		})
		primary.Attach(attached)
		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(2026, 12, 2, 12, 0, 0, 0, time.UTC))
		scoped := handler.NewHandler(
			ctx, primary, newTestStore(), secret, primaryRoot, "25 Tasks", "private-personal",
			&fakeWriter{}, clock, &recordingPublisher{}, &fakeRefClient{}, nil,
		)

		type excludedBody struct {
			Warnings int `json:"warnings"`
			Excluded []struct {
				Vault  string `json:"vault"`
				Name   string `json:"name"`
				Reason string `json:"reason"`
			} `json:"excluded"`
		}
		read := func(path string) excludedBody {
			request := httptest.NewRequest(http.MethodGet, path, bytes.NewBufferString(""))
			request.Header.Set("X-Gateway-Secret", secret)
			recorder := httptest.NewRecorder()
			scoped.ServeHTTP(recorder, request)
			Expect(recorder.Code).To(Equal(http.StatusOK))
			var body excludedBody
			Expect(json.Unmarshal(recorder.Body.Bytes(), &body)).To(Succeed())
			return body
		}

		one := read("/api/v1/tasks?vault=private-personal")
		Expect(one.Excluded).To(HaveLen(1))
		Expect(one.Excluded[0].Vault).To(Equal("private-personal"))
		Expect(one.Excluded[0].Name).To(Equal("Broken"))
		Expect(one.Excluded[0].Reason).To(Equal("unparseable frontmatter"))
		Expect(one.Warnings).To(Equal(len(one.Excluded)),
			"the count must describe the rows the response carries")

		all := read("/api/v1/tasks")
		Expect(all.Excluded).To(HaveLen(2))
		Expect(all.Warnings).To(Equal(2))
	})

	It("refuses an unknown filter", func() {
		recorder := call("/api/v1/tasks?bogus=1")
		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		Expect(errorCode(recorder)).To(Equal("unknown_filter"))
	})

	It("refuses a declared but empty or ambiguous filter", func() {
		for _, path := range []string{
			"/api/v1/tasks?status=",
			"/api/v1/tasks?status=,",
			"/api/v1/tasks?phase=,",
			"/api/v1/tasks?vault=",
			"/api/v1/tasks?vault=,",
			"/api/v1/tasks?vault=a&vault=b",
			"/api/v1/tasks?vault=a,b",
		} {
			recorder := call(path)
			Expect(recorder.Code).To(Equal(http.StatusBadRequest), path)
			Expect(errorCode(recorder)).To(Equal("invalid_filter"), path)
		}
	})
})
