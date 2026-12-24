// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package version

import (
	"os"

	"github.com/prometheus/client_golang/prometheus"
)

// Resolve returns the build version: linkTime when it is neither empty nor
// "dev", otherwise envVersion when it is not empty, otherwise "dev".
func Resolve(linkTime string, envVersion string) string {
	if linkTime != "" && linkTime != "dev" {
		return linkTime
	}
	if envVersion != "" {
		return envVersion
	}
	return "dev"
}

// NewBuildInfoCollector returns a gauge named vault_api_build_info whose single
// label version holds resolvedVersion and whose value is always 1.
func NewBuildInfoCollector(resolvedVersion string) prometheus.Collector {
	gauge := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "vault_api_build_info",
		Help: "Build information of the running vault-api; the value is always 1.",
		ConstLabels: prometheus.Labels{
			"version": resolvedVersion,
		},
	})
	gauge.Set(1)
	return gauge
}

func init() {
	prometheus.MustRegister(NewBuildInfoCollector(Resolve(Version, os.Getenv("BUILD_GIT_VERSION"))))
}
