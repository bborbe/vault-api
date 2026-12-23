---
status: completed
approved: "2026-12-23T13:11:11Z"
generating: "2026-12-23T21:27:42Z"
prompted: "2026-12-23T21:34:33Z"
verifying: "2026-12-23T22:00:33Z"
completed: "2026-12-23T22:00:38Z"
branch: dark-factory/build-info-metric
task: 14c0d271-c7ff-55e9-aaae-541729036361
---

## Summary

- A running vault-api reports which release it is through its existing metrics endpoint.
- One new metric carries the version as a label and always has the value 1.
- Container images report the version they were built from; builds without any version report `dev`.
- Nothing else about the metrics endpoint changes.

## Problem

The build version is only printed by `--version`. Nobody can ask a running instance which release it serves, so checking a rollout means reading the image tag from the cluster, and a dashboard cannot show the version next to the other vault-api metrics.

Two build paths set the version differently. Release archives (`.goreleaser.yaml`) set `version.Version` at link time. The container image does not: its binary is linked without a version, and the image carries the release in the environment variable `BUILD_GIT_VERSION`. A metric that reads only `version.Version` would report `dev` on every pod.

## Goal

`GET /metrics` on every vault-api instance contains exactly one `vault_api_build_info` series with the value 1. Its `version` label is the link-time version when one was set, otherwise the value of `BUILD_GIT_VERSION`, otherwise `dev`.

## Non-goals

- No commit hash, build date or Go version label. `go_info` already reports the Go version.
- No new HTTP route, flag or environment variable. `BUILD_GIT_VERSION` already exists in the image.
- `vault-api --version` inside a container image keeps printing `dev` while the metric reports the image's version. That difference is intended here.
- No change to `version.Version`, `--version`, the Dockerfile, the Makefile or the release configuration. Do not set the link-time version in the image build: `BuildIdentity()` in `pkg/build_identity.go` keys the persisted index by it and would treat a `-dirty` image version as a stable release.
- No dashboard or alert.

## Acceptance Criteria

- [ ] The version is resolved in the order link-time, `BUILD_GIT_VERSION`, `dev`. Evidence: a spec named `resolves the build version` has table entries for: link-time `v1.2.3` with environment `v4.5.6` gives `v1.2.3`; link-time `dev` with environment `v4.5.6` gives `v4.5.6`; link-time `dev` with an empty environment gives `dev`; an empty link-time version with an empty environment gives `dev`. `go test -mod=mod -count=1 -v ./pkg/version/... -args -ginkgo.v` exits 0 and its output contains `resolves the build version`.
- [ ] The default Prometheus registry holds exactly one `vault_api_build_info` series, with value 1 and the single label `version` equal to the resolved version. Evidence: the same command's output contains the spec name `registers build info with the default registry`.
- [ ] The registered version follows the build and is not hardcoded. The default-registry spec takes its expected version from the optional environment variable `EXPECTED_BUILD_VERSION` when that is set. Evidence: both commands exit 0:
  `EXPECTED_BUILD_VERSION=v9.9.9 go test -mod=mod -count=1 -ldflags "-X github.com/bborbe/vault-api/pkg/version.Version=v9.9.9" ./pkg/version/...`
  `EXPECTED_BUILD_VERSION=v8.8.8 BUILD_GIT_VERSION=v8.8.8 go test -mod=mod -count=1 ./pkg/version/...`
  This control exits non-zero, which proves the spec reads the variable:
  `EXPECTED_BUILD_VERSION=v0.0.0 go test -mod=mod -count=1 ./pkg/version/...`
  When `EXPECTED_BUILD_VERSION` is unset, the spec expects the version resolved from `version.Version` and the current `BUILD_GIT_VERSION`, not the literal `dev`.
- [ ] The text exposition is exact. Evidence: a spec named `exposes build info as text` registers the metric with a fresh registry for `v1.2.3` and compares these three lines; its name is in the verbose output of the first command:
  `# HELP vault_api_build_info Build information of the running vault-api; the value is always 1.`
  `# TYPE vault_api_build_info gauge`
  `vault_api_build_info{version="v1.2.3"} 1`
- [ ] The README names the metric. Evidence: `grep -c vault_api_build_info README.md` prints at least 1.
- [ ] The changelog carries the change. Evidence, before the release renames the section: every line printed by `awk '/^## /{s=$0} /vault_api_build_info/{print s}' CHANGELOG.md` is `## Unreleased`, and at least one line is printed.
- [ ] `go.mod` and `go.sum` stay the same, and Go files outside `pkg/version` change only by what `make format` does to them. Evidence, checked by the reviewer on the pull request with `origin/master` fetched: `git diff --name-only origin/master...HEAD -- go.mod go.sum` exits 0 and prints nothing; every file listed by `git diff --name-only origin/master...HEAD -- '*.go' ':!pkg/version'` is identical to the same file after `make format` in a clean checkout of the merge base.

## Verification

In the agent's checkout; the fourth command must exit non-zero, all others 0:

```
go test -mod=mod -count=1 -v ./pkg/version/... -args -ginkgo.v
EXPECTED_BUILD_VERSION=v9.9.9 go test -mod=mod -count=1 -ldflags "-X github.com/bborbe/vault-api/pkg/version.Version=v9.9.9" ./pkg/version/...
EXPECTED_BUILD_VERSION=v8.8.8 BUILD_GIT_VERSION=v8.8.8 go test -mod=mod -count=1 ./pkg/version/...
EXPECTED_BUILD_VERSION=v0.0.0 go test -mod=mod -count=1 ./pkg/version/...
grep -c vault_api_build_info README.md
awk '/^## /{s=$0} /vault_api_build_info/{print s}' CHANGELOG.md
make precommit
```

The last acceptance criterion is checked by the reviewer on the pull request, not here.

`make precommit` runs `make format`, which rewraps long lines in about 13 Go files outside `pkg/version` that this change does not touch. That is expected. Leave the formatter's output as it is and make no other edit to those files.

`make precommit` needs network access and the `trivy` binary for its scanners. If it stops only because a scanner is missing or cannot reach its database, or because of a vulnerability in a dependency this change does not touch, do not change dependencies, the Makefile or scanner settings: report the exact failing command and its output, and run `make test` and `make lint`, which must exit 0. The pull request is merged only after `make precommit` exits 0 on its head.

## Desired Behavior

1. When the binary starts, the metric is registered with the default Prometheus registry that the metrics endpoint already serves, so no caller has to wire it.
2. The `version` label holds the link-time version if it is neither empty nor `dev`, otherwise `BUILD_GIT_VERSION` if it is not empty, otherwise `dev`.
3. The value is the constant 1.

## Constraints

- `version.Version` stays an exported string variable with the default `dev`. The release build overrides it at link time, and that value is set before any package initialisation runs.
- The metric name is `vault_api_build_info` and its only label is `version`.
- Existing metric names, labels and values stay the same.
- Tests use Ginkgo v2 and Gomega in an external test package, like the other packages in this repository. `pkg/version` has no test suite yet, so it needs one.
- `go.mod` and `go.sum` do not change. Do not import `github.com/prometheus/client_golang/prometheus/testutil`: it pulls in another module. Read the text exposition through `promhttp.HandlerFor` and `net/http/httptest`.

## Failure Modes

| Trigger | Expected behavior | Recovery |
|---|---|---|
| Image build: no link-time version, `BUILD_GIT_VERSION` set | The label holds `BUILD_GIT_VERSION` | None needed |
| Image built from an untagged or modified checkout | The label holds the `git describe` value, for example `v0.94.4-3-gabc1234-dirty` | None needed; it still names the build |
| Neither is set (local build) | `version="dev"` | None needed |
| Metric registered twice in one registry | Registration panics at start, like every other vault-api metric | Remove the second registration |
| Metrics endpoint scraped before the index is ready | The series is present, because it does not depend on the index | None needed |

## Security / Abuse

The metrics endpoint already exists and is not changed. The version of this service is not secret; release tags carry it.

## Suggested Decomposition

One prompt: the metric, its tests, the README line and the changelog bullet belong together.

| # | Prompt focus | Covers DBs | Covers ACs | Depends on |
|---|---|---|---|---|
| 1 | Build-info metric with tests and docs | 1-3 | 1-7 | none |

## Do-Nothing Option

Operators keep reading image tags to learn which release answers. That works, but costs a cluster lookup for every check and cannot be graphed.
