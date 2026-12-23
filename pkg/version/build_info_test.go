// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package version_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/bborbe/vault-api/pkg/version"
)

var _ = Describe("BuildInfo", func() {
	DescribeTable(
		"resolves the build version",
		func(linkTime string, envVersion string, expected string) {
			Expect(version.Resolve(linkTime, envVersion)).To(Equal(expected))
		},
		Entry("link-time version wins", "v1.2.3", "v4.5.6", "v1.2.3"),
		Entry("dev link-time falls back to env", "dev", "v4.5.6", "v4.5.6"),
		Entry("empty link-time falls back to env", "", "v4.5.6", "v4.5.6"),
		Entry("dev link-time with empty env is dev", "dev", "", "dev"),
		Entry("empty link-time and env is dev", "", "", "dev"),
	)

	It("registers build info with the default registry", func() {
		families, err := prometheus.DefaultGatherer.Gather()
		Expect(err).To(BeNil())

		matches := 0
		metricsCount := 0
		var value float64
		labelCount := 0
		labelName := ""
		labelValue := ""
		for _, family := range families {
			if family.GetName() != "vault_api_build_info" {
				continue
			}
			matches++
			metricsCount = len(family.GetMetric())
			for _, metric := range family.GetMetric() {
				value = metric.GetGauge().GetValue()
				labelCount = len(metric.GetLabel())
				if labelCount == 1 {
					labelName = metric.GetLabel()[0].GetName()
					labelValue = metric.GetLabel()[0].GetValue()
				}
			}
		}
		Expect(matches).To(Equal(1))
		Expect(metricsCount).To(Equal(1))
		Expect(value).To(Equal(1.0))
		Expect(labelCount).To(Equal(1))
		Expect(labelName).To(Equal("version"))

		expected := os.Getenv("EXPECTED_BUILD_VERSION")
		if expected == "" {
			expected = version.Resolve(version.Version, os.Getenv("BUILD_GIT_VERSION"))
		}
		Expect(labelValue).To(Equal(expected))
	})

	It("exposes build info as text", func() {
		reg := prometheus.NewRegistry()
		reg.MustRegister(version.NewBuildInfoCollector("v1.2.3"))

		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		promhttp.HandlerFor(reg, promhttp.HandlerOpts{}).ServeHTTP(recorder, request)

		Expect(recorder.Code).To(Equal(http.StatusOK))
		expected := strings.Join([]string{
			`# HELP vault_api_build_info Build information of the running vault-api; the value is always 1.`,
			`# TYPE vault_api_build_info gauge`,
			`vault_api_build_info{version="v1.2.3"} 1`,
		}, "\n")
		Expect(strings.TrimSpace(recorder.Body.String())).To(Equal(expected))
	})

	It("panics when the same collector is registered twice", func() {
		reg := prometheus.NewRegistry()
		reg.MustRegister(version.NewBuildInfoCollector("v1.2.3"))

		Expect(func() {
			reg.MustRegister(version.NewBuildInfoCollector("v1.2.3"))
		}).To(Panic())
	})
})
