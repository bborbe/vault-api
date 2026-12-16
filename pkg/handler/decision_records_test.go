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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/handler"
)

var _ = Describe("Decision Record endpoint", func() {
	const secret = "test-secret"

	var (
		ctx         context.Context
		vaultPath   string
		writer      *fakeWriter
		router      http.Handler
		decisionsAt string
	)

	post := func(body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(
			http.MethodPost,
			"/api/v1/decision-records",
			bytes.NewBufferString(body),
		)
		request.Header.Set("X-Gateway-Secret", secret)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}

	decode := func(recorder *httptest.ResponseRecorder) map[string]any {
		var decoded map[string]any
		Expect(json.Unmarshal(recorder.Body.Bytes(), &decoded)).To(Succeed())
		return decoded
	}

	seedDecision := func(name, content string) {
		Expect(os.MkdirAll(decisionsAt, 0o700)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(decisionsAt, name), []byte(content), 0o600)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-decision-records")
		Expect(err).To(BeNil())
		decisionsAt = filepath.Join(vaultPath, "50 Knowledge Base")
		Expect(os.MkdirAll(filepath.Join(vaultPath, "25 Tasks"), 0o700)).To(Succeed())
		Expect(os.MkdirAll(filepath.Join(vaultPath, "24 Goals"), 0o700)).To(Succeed())

		index := vaultapi.NewIndex(vaultapi.Config{
			VaultPath: vaultPath,
			VaultName: "test",
			TasksDir:  "25 Tasks",
			GoalsDir:  "24 Goals",
		}, fakeMetrics{})
		writer = &fakeWriter{}
		clock := libtime.NewCurrentDateTime()
		clock.SetNow(libtime.NewDateTime(
			approvalYear, approvalMonth, approvalDay, approvalHour, 0, 0, 0, time.UTC,
		))
		router = handler.NewHandler(
			ctx,
			index,
			newTestStore(),
			secret,
			vaultPath,
			"25 Tasks",
			"test",
			writer,
			clock,
			&recordingPublisher{},
			&fakeRefClient{}, nil,
		)
	})

	AfterEach(func() {
		Expect(os.RemoveAll(vaultPath)).To(Succeed())
	})

	It("writes one new page on a fresh dedup key", func() {
		recorder := post(
			`{"title":"Migrate the probe VM","dedup_key":"probe-vm","content":"---\ndedup_key: probe-vm\n---\n\n# Question\n"}`,
		)

		Expect(recorder.Code).To(Equal(http.StatusCreated))
		decoded := decode(recorder)
		Expect(decoded["path"]).To(Equal("50 Knowledge Base/2026-10-23 - Migrate the probe VM.md"))
		Expect(decoded["created"]).To(BeTrue())
		Expect(writer.calls).To(HaveLen(1))
		Expect(
			writer.calls[0].path,
		).To(Equal("50 Knowledge Base/2026-10-23 - Migrate the probe VM.md"))
		Expect(writer.calls[0].content).To(ContainSubstring("# Question"))
	})

	It("reuses the existing page on a duplicate dedup key and writes no second file", func() {
		seedDecision(
			"2026-10-01 - Existing.md",
			"---\ndedup_key: probe-vm\n---\n\n# Question\n",
		)

		recorder := post(
			`{"title":"Migrate the probe VM","dedup_key":"probe-vm","content":"---\ndedup_key: probe-vm\n---\n\n# Question\n"}`,
		)

		Expect(recorder.Code).To(Equal(http.StatusOK))
		decoded := decode(recorder)
		Expect(decoded["path"]).To(Equal("50 Knowledge Base/2026-10-01 - Existing.md"))
		Expect(decoded["created"]).To(BeFalse())
		Expect(writer.calls).To(BeEmpty())
	})

	It("does not reuse a page whose dedup key merely shares a prefix", func() {
		seedDecision(
			"2026-10-01 - Other.md",
			"---\ndedup_key: probe-vm-extra\n---\n\n# Question\n",
		)

		recorder := post(
			`{"title":"Migrate the probe VM","dedup_key":"probe-vm","content":"---\ndedup_key: probe-vm\n---\n"}`,
		)

		Expect(recorder.Code).To(Equal(http.StatusCreated))
		Expect(writer.calls).To(HaveLen(1))
	})

	It("quotes an unsafe dedup key and still reuses its page", func() {
		seedDecision(
			"2026-10-01 - Quoted.md",
			"---\ndedup_key: \"a b: c\"\n---\n\n# Question\n",
		)

		recorder := post(
			`{"title":"Quoted","dedup_key":"a b: c","content":"---\ndedup_key: \"a b: c\"\n---\n"}`,
		)

		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(decode(recorder)["created"]).To(BeFalse())
		Expect(writer.calls).To(BeEmpty())
	})

	It("suffixes the filename when the chosen path is already taken", func() {
		seedDecision("2026-10-23 - Migrate the probe VM.md", "---\nstatus: proposed\n---\n\nbody\n")

		recorder := post(
			`{"title":"Migrate the probe VM","dedup_key":"fresh","content":"---\ndedup_key: fresh\n---\n"}`,
		)

		Expect(recorder.Code).To(Equal(http.StatusCreated))
		Expect(
			decode(recorder)["path"],
		).To(Equal("50 Knowledge Base/2026-10-23 - Migrate the probe VM (2).md"))
	})

	It("refuses an empty title", func() {
		recorder := post(`{"title":"  ","dedup_key":"k","content":"x"}`)

		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		Expect(writer.calls).To(BeEmpty())
	})

	It("refuses an empty content", func() {
		recorder := post(`{"title":"T","dedup_key":"k","content":"  "}`)

		Expect(recorder.Code).To(Equal(http.StatusBadRequest))
		Expect(writer.calls).To(BeEmpty())
	})
})
