// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gitrest_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/vault-api/pkg/gitrest"
)

var _ = Describe("Client", func() {
	var (
		ctx            context.Context
		server         *httptest.Server
		requestMethod  string
		requestedAt    string
		requestedQuery string
		secretSeen     string
		initiatorSeen  string
		bodySeen       string
		responseBody   string
		status         int
	)

	BeforeEach(func() {
		ctx = context.Background()
		status = http.StatusOK
		responseBody = `{"ok":true}`
		server = httptest.NewServer(http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				requestMethod = r.Method
				requestedAt = r.URL.EscapedPath()
				requestedQuery = r.URL.RawQuery
				secretSeen = r.Header.Get(gitrest.HeaderGatewaySecret)
				initiatorSeen = r.Header.Get(gitrest.HeaderGatewayInitator)
				body, _ := io.ReadAll(r.Body)
				bodySeen = string(body)
				w.WriteHeader(status)
				_, _ = w.Write([]byte(responseBody))
			},
		))
	})

	AfterEach(func() {
		server.Close()
	})

	It("posts the whole file to the escaped path with the gateway secret", func() {
		client := gitrest.NewClient(
			server.URL+"/",
			"shared-secret",
			server.Client(),
			libtime.NewCurrentDateTime(),
		)
		Expect(client.WriteFile(
			ctx, "25 Tasks/Alpha Task.md", []byte("---\nphase: planning\n---\n"),
		)).To(Succeed())

		Expect(requestedAt).To(Equal("/api/v1/files/25%20Tasks/Alpha%20Task.md"))
		Expect(secretSeen).To(Equal("shared-secret"))
		// git-rest answers 500 before it checks the secret when this is absent,
		// so the header is part of the contract, not an optional extra.
		Expect(initiatorSeen).To(Equal(gitrest.Initiator))
		Expect(bodySeen).To(Equal("---\nphase: planning\n---\n"))
	})

	It("sends no secret header when none is configured", func() {
		client := gitrest.NewClient(server.URL, "", server.Client(), libtime.NewCurrentDateTime())
		Expect(client.WriteFile(ctx, "Alpha.md", []byte("x"))).To(Succeed())
		Expect(secretSeen).To(BeEmpty())
	})

	It("reports a non-2xx answer as a StatusError", func() {
		status = http.StatusConflict
		client := gitrest.NewClient(server.URL, "", server.Client(), libtime.NewCurrentDateTime())
		err := client.WriteFile(ctx, "Alpha.md", []byte("x"))

		Expect(err).NotTo(BeNil())
		var statusErr *gitrest.StatusError
		Expect(errors.As(err, &statusErr)).To(BeTrue())
		Expect(statusErr.StatusCode).To(Equal(http.StatusConflict))
	})

	Describe("Archive file routes", func() {
		It("deletes an archived page at the escaped path with the gateway headers", func() {
			client := gitrest.NewClient(
				server.URL+"/",
				"shared-secret",
				server.Client(),
				libtime.NewCurrentDateTime(),
			)
			Expect(client.DeleteFile(
				ctx, "25 Tasks/archive/2026/12/01/Beta.md",
			)).To(Succeed())

			Expect(requestMethod).To(Equal(http.MethodDelete))
			Expect(requestedAt).To(Equal(
				"/api/v1/files/25%20Tasks/archive/2026/12/01/Beta.md",
			))
			Expect(secretSeen).To(Equal("shared-secret"))
			Expect(initiatorSeen).To(Equal(gitrest.Initiator))
		})

		It("reports a non-2xx delete as a StatusError, never a claim conflict", func() {
			status = http.StatusConflict
			client := gitrest.NewClient(
				server.URL,
				"",
				server.Client(),
				libtime.NewCurrentDateTime(),
			)
			err := client.DeleteFile(ctx, "25 Tasks/archive/2026/12/01/Beta.md")

			Expect(err).NotTo(BeNil())
			var statusErr *gitrest.StatusError
			Expect(errors.As(err, &statusErr)).To(BeTrue())
			Expect(statusErr.StatusCode).To(Equal(http.StatusConflict))
			Expect(errors.Is(err, gitrest.ErrClaimConflict)).To(BeFalse())
		})

		It("lists files with the glob query escaped and decodes the array", func() {
			responseBody = `["25 Tasks/archive/2026/12/01/Beta.md"]`
			client := gitrest.NewClient(
				server.URL+"/",
				"shared-secret",
				server.Client(),
				libtime.NewCurrentDateTime(),
			)
			files, err := client.ListFiles(ctx, "25 Tasks/archive/*/*/*/Beta.md")
			Expect(err).NotTo(HaveOccurred())

			Expect(requestMethod).To(Equal(http.MethodGet))
			Expect(requestedAt).To(Equal("/api/v1/files/"))
			Expect(requestedQuery).To(Equal(
				"glob=25+Tasks%2Farchive%2F%2A%2F%2A%2F%2A%2FBeta.md",
			))
			Expect(secretSeen).To(Equal("shared-secret"))
			Expect(initiatorSeen).To(Equal(gitrest.Initiator))
			Expect(files).To(Equal([]string{"25 Tasks/archive/2026/12/01/Beta.md"}))
		})

		It("reports a non-2xx list as a StatusError, never a claim conflict", func() {
			status = http.StatusConflict
			client := gitrest.NewClient(
				server.URL,
				"",
				server.Client(),
				libtime.NewCurrentDateTime(),
			)
			_, err := client.ListFiles(ctx, "25 Tasks/archive/*/*/*/Beta.md")

			Expect(err).NotTo(BeNil())
			var statusErr *gitrest.StatusError
			Expect(errors.As(err, &statusErr)).To(BeTrue())
			Expect(statusErr.StatusCode).To(Equal(http.StatusConflict))
			Expect(errors.Is(err, gitrest.ErrClaimConflict)).To(BeFalse())
		})
	})
})
