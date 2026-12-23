---
status: completed
spec: [001-build-info-metric]
summary: Added the vault_api_build_info gauge in pkg/version with version resolution, Ginkgo/Gomega tests, README documentation, and a CHANGELOG entry under Unreleased; make precommit passed.
execution_id: 14c0d271-c7ff-55e9-aaae-541729036361-exec-001-spec-001-build-info-metric
dark-factory-version: dev
created: "2026-12-23T21:29:23Z"
queued: "2026-12-23T21:41:52Z"
started: "2026-12-23T21:41:53Z"
completed: "2026-12-23T22:00:33Z"
branch: dark-factory/build-info-metric
task: 14c0d271-c7ff-55e9-aaae-541729036361
---

<summary>
- Every running vault-api instance now reports which release it is through a new build-info metric on the existing metrics endpoint.
- The metric always reads 1 and carries the resolved version as its single label.
- Release archives report their link-time version; container images report the version from the image's build environment; local builds report a placeholder version.
- The version resolution order and the metric registration are covered by a new test suite in the version package.
- The exact text rendering of the metric is pinned by a test, so dashboards and scrape configs can rely on the metric name, help text, type and label.
- The README documents the new metric, and the changelog records the change under Unreleased.
- Nothing else about the metrics endpoint, the version flag, the build tooling or the existing metrics changes.
</summary>

<objective>
Add a `vault_api_build_info` gauge to the default Prometheus registry from the `pkg/version` package, with a `version` label resolved in the order link-time `version.Version`, `BUILD_GIT_VERSION`, `dev`, plus Ginkgo/Gomega tests, a README mention and a CHANGELOG entry.
</objective>

<context>
Read CLAUDE.md if present, then these files before making changes:
- `pkg/version/version.go` and `pkg/version/doc.go` — the package currently exposes only `var Version = "dev"`.
- `pkg/metrics.go` — existing metric naming, help text, `prometheus.MustRegister` pattern and ConstLabels usage.
- `pkg/metrics_gauge_test.go` — existing pattern for gathering from `prometheus.DefaultGatherer`.
- `pkg/gitrest/gitrest_suite_test.go` and `pkg/vaultapi_suite_test.go` — suite entry-point pattern for external test packages.
- `main.go` — `--version` reads `version.Version`; the version package is already imported there, so package `init()` runs in the binary without new wiring.
- `Dockerfile` — `BUILD_GIT_VERSION` is already set in the image (do not edit it).
- `README.md` (Endpoints section) and `CHANGELOG.md` (top of file) — where docs and the changelog entry go.
- `docs/dod.md` — project Definition of Done.

Guides to follow (read them):
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-prometheus-metrics-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/changelog-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/documentation-guide.md`
</context>

<requirements>
1. Create `pkg/version/build_info.go` in package `version` (keep the copyright header used by the other files in the repo: `// Copyright (c) 2026 Benjamin Borbe All rights reserved.` plus the BSD-style license lines). Leave `var Version = "dev"` in `pkg/version/version.go` unchanged.

2. In `pkg/version/build_info.go` add the exported resolution function, with a doc comment:
   ```go
   // Resolve returns the build version: linkTime when it is neither empty nor
   // "dev", otherwise envVersion when it is not empty, otherwise "dev".
   func Resolve(linkTime string, envVersion string) string
   ```
   Exact behavior:
   - `Resolve("v1.2.3", "v4.5.6")` returns `"v1.2.3"`
   - `Resolve("dev", "v4.5.6")` returns `"v4.5.6"`
   - `Resolve("", "v4.5.6")` returns `"v4.5.6"`
   - `Resolve("dev", "")` returns `"dev"`
   - `Resolve("", "")` returns `"dev"`

3. In `pkg/version/build_info.go` add the exported collector constructor, with a doc comment:
   ```go
   // NewBuildInfoCollector returns a gauge named vault_api_build_info whose single
   // label version holds resolvedVersion and whose value is always 1.
   func NewBuildInfoCollector(resolvedVersion string) prometheus.Collector
   ```
   Build it with `prometheus.NewGauge(prometheus.GaugeOpts{...})` using exactly:
   - `Name: "vault_api_build_info"`
   - `Help: "Build information of the running vault-api; the value is always 1."`
   - `ConstLabels: prometheus.Labels{"version": resolvedVersion}`
   Call `Set(1)` on the gauge before returning it, and return the gauge as `prometheus.Collector`.

4. In `pkg/version/build_info.go` register the metric with the default registry in a package `init()` so no caller has to wire it:
   ```go
   func init() {
       prometheus.MustRegister(NewBuildInfoCollector(Resolve(Version, os.Getenv("BUILD_GIT_VERSION"))))
   }
   ```
   Use `prometheus.MustRegister` so a second registration in the same registry panics at start, matching the other vault-api metrics. Do not add a new flag, route or environment variable.

5. Create `pkg/version/version_suite_test.go` in `package version_test` with the standard suite entry point (see `pkg/gitrest/gitrest_suite_test.go`):
   ```go
   func TestVersion(t *testing.T) {
       RegisterFailHandler(Fail)
       RunSpecs(t, "Version Suite")
   }
   ```

6. Create `pkg/version/build_info_test.go` in `package version_test` using Ginkgo v2 and Gomega. Do NOT import `github.com/prometheus/client_golang/prometheus/testutil` (it pulls in another module and changes `go.mod`/`go.sum`). Cover these specs:

   a. A `DescribeTable("resolves the build version", ...)` with entries for at least these cases, calling `version.Resolve`:
      - link-time `"v1.2.3"` with environment `"v4.5.6"` gives `"v1.2.3"`
      - link-time `"dev"` with environment `"v4.5.6"` gives `"v4.5.6"`
      - link-time `""` with environment `"v4.5.6"` gives `"v4.5.6"`
      - link-time `"dev"` with environment `""` gives `"dev"`
      - link-time `""` with environment `""` gives `"dev"`

   b. `It("registers build info with the default registry", ...)`: call `prometheus.DefaultGatherer.Gather()` and expect it to succeed. Filter families whose `GetName()` is `"vault_api_build_info"`; expect exactly one such family, and across it exactly one metric (one series). Expect the gauge value to be `1.0`. Expect the metric to carry exactly one label, named `version`. Compute the expected label value as:
      ```go
      expected := os.Getenv("EXPECTED_BUILD_VERSION")
      if expected == "" {
          expected = version.Resolve(version.Version, os.Getenv("BUILD_GIT_VERSION"))
      }
      ```
      and expect the label value to equal `expected`. Never hardcode `"dev"` as the expectation.

   c. `It("exposes build info as text", ...)`: create a fresh `prometheus.NewRegistry()`, register `version.NewBuildInfoCollector("v1.2.3")` with `MustRegister`, serve it through `promhttp.HandlerFor(reg, promhttp.HandlerOpts{})` with `httptest.NewRecorder()` and `httptest.NewRequest(http.MethodGet, "/metrics", nil)`. Expect HTTP 200. Expect the body (trailing whitespace trimmed) to equal exactly these three lines joined by newlines:
      ```
      # HELP vault_api_build_info Build information of the running vault-api; the value is always 1.
      # TYPE vault_api_build_info gauge
      vault_api_build_info{version="v1.2.3"} 1
      ```

   d. `It("panics when the same collector is registered twice", ...)`: create a fresh `prometheus.NewRegistry()`, register one collector built with `version.NewBuildInfoCollector("v1.2.3")`, then expect a second `reg.MustRegister(version.NewBuildInfoCollector("v1.2.3"))` to panic.

   Follow the repo's error-assertion style: wrap error-returning calls in Gomega matchers (`Expect(err).To(BeNil())`) rather than discarding them.

7. Update `README.md`: add one sentence in the `## Endpoints` section stating that `GET /metrics` exposes `vault_api_build_info{version="<resolved>"} 1`, where the version is the link-time version, otherwise `BUILD_GIT_VERSION`, otherwise `dev`. The literal string `vault_api_build_info` must appear in `README.md`.

8. Update `CHANGELOG.md`: insert a `## Unreleased` section immediately after the `All notable changes to this project will be documented in this file.` line and directly above the `## v0.94.5` heading (do not move or edit the existing preamble). Add one flat bullet under `## Unreleased` starting with the conventional prefix `- feat:`, describing the new `vault_api_build_info` metric, the `pkg/version` tests, the README mention and the CHANGELOG entry, in the style of the existing entries (bold summary sentence, Change set list). The string `vault_api_build_info` must appear in `CHANGELOG.md` only inside this `## Unreleased` section.

9. Do not modify `go.mod`, `go.sum`, `Dockerfile`, `Makefile`, `.goreleaser.yaml`, `main.go`, `pkg/version/version.go`'s `Version` declaration, or any other Go file outside `pkg/version`. Do not set a link-time version in the Dockerfile.
</requirements>

<constraints>
- `version.Version` stays an exported string variable with the default `dev`. The release build overrides it at link time, and that value is set before any package initialisation runs.
- The metric name is `vault_api_build_info` and its only label is `version`.
- Existing metric names, labels and values stay the same.
- Tests use Ginkgo v2 and Gomega in an external test package (`package version_test`). `pkg/version` has no test suite yet, so it needs one.
- `go.mod` and `go.sum` do not change. Do not import `github.com/prometheus/client_golang/prometheus/testutil`; read the text exposition through `promhttp.HandlerFor` and `net/http/httptest`.
- No commit hash, build date or Go version label. No new HTTP route, flag or environment variable.
- Do not change `version.Version`, `--version`, the Dockerfile, the Makefile or the release configuration.
- Do NOT commit — dark-factory handles git.
- Existing tests must still pass.
- `make precommit` runs `make format`, which rewraps long lines in about 13 Go files outside `pkg/version` that this change does not touch. Leave the formatter's output as it is and make no other edit to those files.
- `make precommit` needs network access and the `trivy` binary for its scanners. If it stops only because a scanner is missing or cannot reach its database, or because of a vulnerability in a dependency this change does not touch, do not change dependencies, the Makefile or scanner settings: report the exact failing command and its output, and run `make test` and `make lint`, which must exit 0.
</constraints>

<verification>
Run these commands in the agent's checkout. All must exit 0 except the fourth, which must exit non-zero:

```
go test -mod=mod -count=1 -v ./pkg/version/... -args -ginkgo.v
EXPECTED_BUILD_VERSION=v9.9.9 go test -mod=mod -count=1 -ldflags "-X github.com/bborbe/vault-api/pkg/version.Version=v9.9.9" ./pkg/version/...
EXPECTED_BUILD_VERSION=v8.8.8 BUILD_GIT_VERSION=v8.8.8 go test -mod=mod -count=1 ./pkg/version/...
EXPECTED_BUILD_VERSION=v0.0.0 go test -mod=mod -count=1 ./pkg/version/...
grep -c vault_api_build_info README.md
awk '/^## /{s=$0} /vault_api_build_info/{print s}' CHANGELOG.md
make precommit
```

- The first command's verbose output must contain the spec names `resolves the build version`, `registers build info with the default registry` and `exposes build info as text`.
- The fourth command must exit non-zero (it proves the default-registry spec reads `EXPECTED_BUILD_VERSION`).
- `grep -c vault_api_build_info README.md` must print at least 1.
- Every line printed by the `awk` command must be `## Unreleased`, and at least one line must be printed.
- If `make precommit` stops only because of a missing scanner, an unreachable scanner database, or a vulnerability in an untouched dependency, report the exact failing command and output and run `make test` and `make lint` instead; both must exit 0.
- The remaining acceptance criterion (go.mod/go.sum unchanged and Go files outside `pkg/version` changed only by `make format`) is checked by the reviewer on the pull request.
</verification>
