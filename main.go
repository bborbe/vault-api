// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	stderrors "errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/bborbe/cqrs/base"
	"github.com/bborbe/errors"
	libhttp "github.com/bborbe/http"
	"github.com/bborbe/run"
	libsentry "github.com/bborbe/sentry"
	"github.com/bborbe/service"
	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault/pkg/config"
	"github.com/bborbe/vault/pkg/storage"
	"github.com/golang/glog"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/gitrest"
	"github.com/bborbe/vault-api/pkg/handler"
	"github.com/bborbe/vault-api/pkg/publisher"
	"github.com/bborbe/vault-api/pkg/stream"
	"github.com/bborbe/vault-api/pkg/version"
)

// publisherRetryInterval spaces attempts to build the change-event producer while
// a broker is unreachable. It is a startup concern only: once a publisher is
// installed the handle never needs rebuilding.
const publisherRetryInterval = 30 * time.Second

// attachedFullRebuildInterval is how often an attached vault's index is rebuilt
// in full as a backstop for the incremental diff. The diff sees every size or
// modification-time move, so the full rebuild only has to catch what it cannot
// (a same-size same-mtime edit, a page that became readable). It is deliberately
// much slower than the poll: a 31k-page rebuild costs tens of seconds and is
// frequently abandoned when git-ai-sync commits mid-read, which is exactly the
// cost the incremental path exists to avoid.
const attachedFullRebuildInterval = 10 * time.Minute

// attachedPageStateBackstopInterval bounds how often an attached vault's page
// state is rebuilt by walking every page directory. Between walks the tick uses
// the git changed set to stat only the pages that moved, which is what removes
// the per-page Lstat cost that dominated the process's CPU when git-ai-sync
// moves HEAD every ~12s and sessions keep the working tree dirty.
const attachedPageStateBackstopInterval = 60 * time.Second

// attachedWorktreeDiffInterval bounds how often an attached vault runs the
// worktree diff and untracked scan (ChangedSet). That pair stats the whole
// working tree through git and measured 0.3–0.6 s CPU per call on the large
// attached vaults when run on every 10 s scan; committed changes are picked up
// by the cheap tree-to-tree diff on each HEAD move instead, so this cadence is
// only the freshness bound for uncommitted and untracked edits.
const attachedWorktreeDiffInterval = 60 * time.Second

// attachedWarmConcurrency bounds how many attached vaults load their snapshot
// and catch up at the same time after the boot gate opens. Loading every
// snapshot at once on a 12-vault instance spikes CPU and memory; the primary
// vault is already served while these run.
const attachedWarmConcurrency = 2

// staleRebuildRetryInterval spaces the attempts to replace rows another build
// wrote. The rows keep serving meanwhile, so a failed attempt is not urgent, and
// each one reads a whole vault.
const staleRebuildRetryInterval = time.Minute

// decisionsDirDefault is the directory decision record pages live in. vault-cli's
// config carries no decisions dir, so an attached vault uses the same convention
// the --decisions-dir flag defaults to.
const decisionsDirDefault = "40 Decisions"

// rebuildInterval is the minimum gap between full index rebuilds in the git-HEAD
// refresh loop. A vault that commits continuously would otherwise re-read the whole
// index on every commit; this bounds the rate at the cost of the tree trailing by at
// most one interval. Same value as the attached backstop, for the same reason.
var rebuildInterval = 10 * time.Minute

// refreshTickDeadline bounds one refresh tick's wall time. A tick's cost is
// filesystem syscalls — the page-state walk or the two git subprocesses over the
// tree — and on a loaded host those stretch from tens of milliseconds to 10–30 s
// (measured 2026-12-19: 15 ticks over 10 s, max 31.687 s at load 18–28). A tick
// that has not finished by the deadline is cancelled and retried on the next
// tick instead of blocking the refresh loop for the whole walk.
var refreshTickDeadline = 8 * time.Second

// shouldRebuild reports whether a HEAD move may rebuild now. It is a pure function
// so the rate-limit decision is testable without running the loop or waiting out
// a real interval: two moves inside one interval must produce one rebuild.
func shouldRebuild(lastRebuild, now time.Time) bool {
	return now.Sub(lastRebuild) >= rebuildInterval
}

func main() {
	if versionRequested() {
		fmt.Fprintf(os.Stdout, "vault-api %s\n", version.Version)
		return
	}
	app := &application{}
	os.Exit(service.Main(context.Background(), app, &app.SentryDSN, &app.SentryProxy))
}

// versionRequested reports whether the process was started with --version or
// -version. It is answered here, before service.Main, because that entry parses
// its arguments with the standard flag package and exits 4 on an undeclared
// flag. -v is deliberately not accepted: glog owns it as the verbosity flag.
func versionRequested() bool {
	for _, arg := range os.Args[1:] {
		switch arg {
		case "--version", "-version":
			return true
		}
	}
	return false
}

type application struct {
	SentryDSN   string `required:"false" arg:"sentry-dsn"   env:"SENTRY_DSN"   usage:"Sentry DSN"   display:"length"`
	SentryProxy string `required:"false" arg:"sentry-proxy" env:"SENTRY_PROXY" usage:"Sentry Proxy"`

	Listen    string `required:"false" arg:"listen"                  env:"LISTEN"                  usage:"HTTP listen address"                                                                                                                                                                                                           default:":9090"`
	VaultPath string `required:"true"  arg:"vault-path"              env:"VAULT_PATH"              usage:"path to the vault git working tree"`
	VaultName string `required:"true"  arg:"vault-name"              env:"VAULT_NAME"              usage:"vault name reported in responses"`
	// EventVaultName is the vault slug stamped on task change events as
	// lib.Task.Vault. It is a routing identity, not a display name: a consumer
	// that shares one topic across vaults owns a task only when this value equals
	// its own, and the agent-task-controller stamps its VAULT_NAME into the same
	// field. Empty falls back to VaultName, which is correct only where the
	// display name and the routing slug coincide.
	EventVaultName string `required:"false" arg:"event-vault-name"        env:"EVENT_VAULT_NAME"        usage:"vault slug stamped on task change events; must equal the controller's VAULT_NAME and the executor's TASK_VAULT. Empty = vault-name."`
	InstanceStage  string `required:"false" arg:"instance-stage"          env:"INSTANCE_STAGE"          usage:"stage of this vault-api instance, reported as the instance_stage metric label (dev, prod). Distinct from the per-task stage label."                                                                                            default:""`
	TasksDir       string `required:"false" arg:"tasks-dir"               env:"TASKS_DIR"               usage:"task directory inside the vault"                                                                                                                                                                                               default:"25 Tasks"`
	GoalsDir       string `required:"false" arg:"goals-dir"               env:"GOALS_DIR"               usage:"goal directory inside the vault"                                                                                                                                                                                               default:"24 Goals"`
	TopicsDir      string `required:"false" arg:"topics-dir"              env:"TOPICS_DIR"              usage:"topic directory inside the vault"                                                                                                                                                                                              default:"23 Topics"`
	ObjectivesDir  string `required:"false" arg:"objectives-dir"          env:"OBJECTIVES_DIR"          usage:"objective directory inside the vault; empty disables GET /api/v1/objectives"                                                                                                                                                   default:"22 Objectives"`
	DecisionsDir   string `required:"false" arg:"decisions-dir"           env:"DECISIONS_DIR"           usage:"decision record directory inside the vault; empty disables GET /api/v1/decisions/{name}"                                                                                                                                       default:"40 Decisions"`
	DailyDir       string `required:"false" arg:"daily-dir"               env:"DAILY_DIR"               usage:"daily-note directory inside the vault; empty disables PUT /api/v1/daily-notes"                                                                                                                                                 default:"60 Periodic Notes/Daily"`
	GatewaySecret  string `required:"false" arg:"gateway-secret"          env:"GATEWAY_SECRET"          usage:"Secret required in X-Gateway-Secret on inbound /api/v1/* requests. Empty = the inbound gate is open. The outbound git-rest credential is GIT_REST_SECRET, which falls back to this value."                                                                                   display:"length"`
	GitRestSecret  string `required:"false" arg:"git-rest-secret"         env:"GIT_REST_SECRET"         usage:"Secret sent to git-rest in X-Gateway-Secret. Empty falls back to GATEWAY_SECRET, so a deployment that sets only the legacy variable is unchanged. Separate from GATEWAY_SECRET so writes can be enabled without gating reads."                                               display:"length"`
	// LocalWrite lands every file write straight in VAULT_PATH instead of posting
	// it to git-rest. It is for a laptop instance, whose vault is a checkout that
	// git-ai-sync commits and pushes on its own: routing those writes through a
	// remote git-rest sends them out and back through GitHub before they reach the
	// local file, and makes every write depend on a remote credential. When set,
	// GIT_REST_URL is not used for file writes.
	LocalWrite      bool             `required:"false" arg:"local-write"             env:"LOCAL_WRITE"             usage:"write files directly into VAULT_PATH instead of through git-rest (laptop mode; git-ai-sync commits them)"                                                                                                                      default:"false"`
	GitRestURL      string           `required:"false" arg:"git-rest-url"            env:"GIT_REST_URL"            usage:"base URL of the vault's git-rest service; the write endpoints post whole files here"                                                                                                                                           default:"http://vault-obsidian-personal:9090"`
	RefreshInterval libtime.Duration `required:"false" arg:"refresh-interval"        env:"REFRESH_INTERVAL"        usage:"how often to check the working tree for a new HEAD"                                                                                                                                                                            default:"30s"`
	// AttachedPollInterval is how often each attached (multi-vault) index is
	// diffed against the page files on disk. A change is applied incrementally and
	// published as a row change, so this is the attached vault's freshness bound,
	// not a full-rebuild cadence: the rebuild runs at attachedFullRebuildInterval.
	// 1s keeps a change well inside the board's 5s target without a filesystem
	// watch, whose per-file descriptors a 31k-page vault cannot afford.
	AttachedPollInterval libtime.Duration `required:"false" arg:"attached-poll-interval"  env:"ATTACHED_POLL_INTERVAL"  usage:"how often an attached vault's pages are diffed and its changed pages applied (incremental); 0 = 1s"                                                                                                                            default:"1s"`
	// AttachedScanInterval bounds how often the page directories are walked. The
	// walk is one ReadDir plus a stat per page — 15.6k stats over a full `25 Tasks`
	// dir — and running it on every poll tick dominated the process's CPU:
	// measured 2026-12-12 at 33% of a core with 15.6k page files against 10% with
	// 20, and the same 33% reproduced in a churn-free vault, so the cost is the
	// walk and not the change rate. Scanning every tenth second instead of every
	// tick leaves the diff-and-apply cadence at AttachedPollInterval and costs at
	// most this much freshness on a page change.
	AttachedScanInterval libtime.Duration `required:"false" arg:"attached-scan-interval"  env:"ATTACHED_SCAN_INTERVAL"  usage:"how often an attached vault's page directories are walked (one stat per page); 0 = every poll tick"                                                                                                                            default:"10s"`
	// LinkRefreshInterval bounds how often the link index is rebuilt across every
	// vault. refreshLinks ticks on RefreshInterval and walks each vault's whole tree
	// on every tick; readTree is stat-only for unchanged files but still costs one
	// os.Lstat per page, so twelve vaults on a 2s tick is roughly six full-tree walks
	// a second over ~15.7k pages. The walk is the cost, not the change rate — measured
	// 2026-12-13 at 27% of a core on an otherwise idle process. A HEAD-based skip does
	// not help here: HEAD moves every ~12s on a git-ai-sync vault, so the skip would
	// almost never fire. Bounding the cadence is what removes the cost.
	LinkRefreshInterval libtime.Duration `required:"false" arg:"link-refresh-interval"   env:"LINK_REFRESH_INTERVAL"   usage:"how often the link index is rebuilt across all vaults (one stat per page per vault); 0 = every refresh tick"                                                                                                                   default:"60s"`
	// ChangedSetMinInterval bounds how often the primary vault's changed-set
	// refresh runs. That refresh spawns two git subprocesses — `git diff
	// --name-only <head> -- <dirs>` and `git ls-files --others` — over the page
	// directories, and on a 15.6k-page vault the pair dominated the process's CPU
	// when run on every 2 s tick: measured 2026-12-12, slowing this loop to 300 s
	// dropped a fixed build from 38.88% to 10.87% on the same corpus. The diff
	// still runs on the working tree rather than gated on HEAD (a writer edits
	// before anything commits it), so this is a freshness bound, not a HEAD gate:
	// a change is picked up within this interval instead of within one tick.
	// 0 = every tick.
	ChangedSetMinInterval libtime.Duration `required:"false" arg:"changedset-min-interval" env:"CHANGEDSET_MIN_INTERVAL" usage:"how often the primary vault's git changed-set refresh runs (two git subprocesses); 0 = every refresh tick"                                                                                                                     default:"10s"`
	// Watch drives the index from a filesystem watch instead of the git-HEAD
	// check. It is the local-mode switch: on a laptop nothing commits on every
	// edit, so a HEAD-gated refresh would lag edits by git-ai-sync's interval. In
	// this mode a file write is indexed within a second, with no commit.
	Watch bool `required:"false" arg:"watch"                   env:"WATCH"                   usage:"drive the index from a filesystem watch instead of a git-HEAD check (local mode)"                                                                                                                                              default:"false"`
	// StaleAfter bounds both freshness signals /readiness reports on: the index's
	// own verification and the working tree's last fetch from its remote. It is
	// ten times the 30s refresh interval, so it tolerates ten missed ticks before
	// the pod stops reporting ready. Zero disables the rule, which is what a local
	// run against a tree nothing fetches wants.
	StaleAfter libtime.Duration `required:"false" arg:"stale-after"             env:"STALE_AFTER"             usage:"how long the index or the tree may go unrefreshed before /readiness answers 503. 0 disables."                                                                                                                                  default:"5m"`
	// KafkaBrokers enables the change-event producer. Empty disables it, which is
	// what a local run wants: without a producer the service still serves reads and
	// writes, it just publishes nothing.
	KafkaBrokers string `required:"false" arg:"kafka-brokers"           env:"KAFKA_BROKERS"           usage:"Comma separated Kafka brokers for change events. Empty = publishing disabled."`
	// TopicPrefix selects the per-cluster topic: the event topic is
	// {prefix}-agent-task-v1-event, derived from lib.TaskV1SchemaID, and an empty
	// prefix yields exactly "agent-task-v1-event" with no leading dash.
	TopicPrefix string `required:"false" arg:"topic-prefix"            env:"TOPIC_PREFIX"            usage:"Kafka topic prefix for change events; empty = no prefix segment (one cluster per stage)"`
	// EventBaselinePath persists the last commit whose changes were published.
	// Empty keeps the baseline process-local, which means a restart adopts the
	// current HEAD and every commit pushed while the process was down is never
	// published — silently, since the instance still serves reads and looks
	// healthy. Set this to a path that survives a pod restart.
	EventBaselinePath string `required:"false" arg:"event-baseline-path"     env:"EVENT_BASELINE_PATH"     usage:"file persisting the last published commit so a restart resumes from it. Empty = process-local baseline, which silently skips changes pushed while the process was down."`
	// IndexSnapshotDir persists each vault's index so a same-build restart loads
	// it and catches up from the git diff instead of re-parsing every page. Empty
	// disables persistence: every start is a full build, as before. A snapshot is
	// keyed by the build identity, so a new version always starts from scratch.
	IndexSnapshotDir string `required:"false" arg:"index-snapshot-dir"      env:"INDEX_SNAPSHOT_DIR"      usage:"directory persisting each vault's index across restarts of the same build; empty = disabled (every start is a full build)"`
	// MultiVault adds every other vault in vault-cli's config to the list
	// queries, the way vault-ui serves every configured vault. It is read-only for
	// those vaults: lookups by id, writes and change events stay with
	// VaultPath/VaultName, the primary. Off by default, so every cluster
	// deployment keeps serving exactly its one vault.
	MultiVault bool `required:"false" arg:"multi-vault"             env:"MULTI_VAULT"             usage:"also serve every other vault in vault-cli's config on the list endpoints (read-only); off = single-vault, the cluster mode"                                                                                                    default:"false"`
	// LockEnabled registers the task-file lock routes and enables lock-field
	// projection. Off by default so the surface ships dark until git-rest and the
	// callers enable it together.
	LockEnabled bool             `required:"false" arg:"lock-enabled"            env:"LOCK_ENABLED"            usage:"serve the task-file lock routes (POST/GET/DELETE /api/v1/tasks/{id}/lock) and project lock fields on task rows; off by default"                                                                                                default:"false"`
	LockTimeout libtime.Duration `required:"false" arg:"lock-timeout"            env:"LOCK_TIMEOUT"            usage:"HTTP client timeout for lock take and release (git-rest may run up to 5 fetch-and-push attempts); must be longer than 0"                                                                                                       default:"60s"`
	// VaultCLIConfig points at a vault-cli config.yaml other than the default.
	// It exists so a test or a probe can name a broken vault without touching the
	// live config, which vault-cli, vault-ui and both wrappers also read.
	VaultCLIConfig string `required:"false" arg:"vault-cli-config"        env:"VAULT_CLI_CONFIG"        usage:"path to vault-cli's config.yaml for -multi-vault; empty = vault-cli's default (~/.config/vault-cli/config.yaml)"`
	// writeHealth is the git-rest round-trip tracker the clients feed and
	// /readiness reports. It is built at boot so both clients and the index share
	// one signal; nil until then.
	writeHealth *gitrest.Health
}

// attachedVault is one secondary vault served in multi-vault mode: its own index
// and its own store, because each vault keeps its pages in its own directories.
type attachedVault struct {
	index *vaultapi.Index
	store storage.PageStorage
	cfg   vaultapi.Config
	// state is the per-file page state taken just before the startup build, so an
	// edit landing during that build is seen on the first incremental tick.
	state vaultapi.PageState
	// snapshots persists this vault's index across restarts of the same build.
	snapshots vaultapi.IndexSnapshotStore
}

// configuredVaults projects vault-cli's config into the vault list
// GET /api/v1/vaults serves. It reads the config file in Go — never a
// vault-cli subprocess — because taking that subprocess off the daemon's path
// is the point of the endpoint. Every configured vault is included, task-bearing
// or not: a consumer resolving a session's working directory needs the vault it
// is about to open, and that is not always one with a tasks_dir.
func (a *application) configuredVaults(ctx context.Context) ([]vaultapi.VaultInfo, error) {
	vaults, err := config.NewLoader(a.VaultCLIConfig).GetAllVaults(ctx)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "load vault-cli config %q", a.VaultCLIConfig)
	}
	out := make([]vaultapi.VaultInfo, 0, len(vaults))
	for _, vault := range vaults {
		out = append(out, vaultapi.VaultInfo{
			Name:              vault.Name,
			Path:              vault.Path,
			TasksDir:          vault.GetTasksDir(),
			GoalsDir:          vault.GetGoalsDir(),
			ClaudeScript:      vault.ClaudeScript,
			WorkerLauncher:    vault.GetWorkerLauncher(),
			ManagerLauncher:   vault.GetManagerLauncher(),
			SessionProjectDir: vault.SessionProjectDir,
		})
	}
	return out, nil
}

// attachedVaults constructs one read-only index per vault in vault-cli's config,
// skipping the primary vault, which the main index already serves. The indexes
// are warmed in the background (attachedWarmAndRefresh) so the boot gate opens
// as soon as the primary vault is ready instead of waiting for every attached
// vault's snapshot load and catch-up.
//
// A vault whose index fails to build is still attached: it is logged with the
// fixed unavailable token, reported by /readiness, and retried by its refresh
// loop. Dropping it instead would make its rows vanish with nothing saying so.
func (a *application) attachedVaults(
	ctx context.Context,
) ([]attachedVault, error) {
	if !a.MultiVault {
		return nil, nil
	}
	vaults, err := config.NewLoader(a.VaultCLIConfig).GetAllVaults(ctx)
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "load vault-cli config %q", a.VaultCLIConfig)
	}
	attached := make([]attachedVault, 0, len(vaults))
	for _, vault := range vaults {
		// Construction is cheap, but a cancelled boot must not start attaching
		// vaults it is about to abandon.
		select {
		case <-ctx.Done():
			return nil, errors.Wrap(ctx, ctx.Err(), "attach vaults cancelled")
		default:
		}
		if vault.Name == a.VaultName || vault.Path == "" {
			continue
		}
		// Only task-bearing vaults: one that declares no tasks_dir is a knowledge
		// vault, and GetTasksDir's "Tasks" default names a directory it does not
		// have, so attaching it would report a permanent unavailable that means
		// nothing. This is the same population `vault-cli config list` consumers
		// select on (tasks_dir present).
		if vault.TasksDir == "" {
			continue
		}
		cfg := vaultapi.Config{
			VaultPath:     vault.Path,
			VaultName:     vault.Name,
			TasksDir:      vault.GetTasksDir(),
			GoalsDir:      vault.GetGoalsDir(),
			TopicsDir:     vault.GetTopicsDir(),
			ObjectivesDir: vault.GetObjectivesDir(),
			DecisionsDir:  decisionsDirDefault,
			LockEnabled:   a.LockEnabled,
		}
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = cfg.TasksDir
		storageConfig.GoalsDir = cfg.GoalsDir
		storageConfig.TopicsDir = cfg.TopicsDir
		extra := attachedVault{
			index:     vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics()),
			store:     storage.NewPageStorage(storageConfig),
			cfg:       cfg,
			snapshots: vaultapi.NewFileIndexSnapshotStore(a.IndexSnapshotDir, cfg.VaultName),
		}
		attached = append(attached, extra)
	}
	glog.V(1).Infof("multi-vault: attached %d vault(s) beside %s", len(attached), a.VaultName)
	return attached, nil
}

// attachedWarmAndRefresh warms one attached vault in the background and then
// keeps it current. It runs after the boot gate opens, so an attached vault's
// snapshot load and catch-up never delay the primary vault's readiness.
func (a *application) attachedWarmAndRefresh(
	extra attachedVault,
	build string,
	warmSem chan struct{},
	warmed chan<- struct{},
) run.Func {
	return func(ctx context.Context) error {
		state, stateErr := vaultapi.ScanPageState(ctx, extra.cfg)
		if stateErr != nil {
			// A failed initial scan leaves the state nil; the first successful tick
			// rebuilds in full instead of diffing against nothing and emitting a row
			// per page.
			glog.Warningf(
				"attached watch: initial scan of %q failed: %v",
				extra.cfg.VaultName,
				stateErr,
			)
		}
		extra.state = state
		select {
		case warmSem <- struct{}{}:
		case <-ctx.Done():
			return nil
		}
		warmErr := vaultapi.WarmOrBuild(ctx, extra.index, extra.store, extra.snapshots, build)
		<-warmSem
		warmed <- struct{}{}
		if warmErr != nil {
			glog.Warningf("%s: %v", vaultapi.UnavailableLine(extra.cfg.VaultName), warmErr)
		}
		return a.attachedRefresh(extra)(ctx)
	}
}

// rebuildStaleIndexes replaces the rows of every index that warmed from another
// build's snapshot, one vault at a time. It waits until every attached vault has
// warmed: a rebuild reads a whole vault, and competing with the snapshot loads
// would delay the moment the other vaults are served at all.
//
// It returns only when ctx ends, because the first runner to finish stops the
// process.
func rebuildStaleIndexes(
	index *vaultapi.Index,
	store storage.PageStorage,
	attached []attachedVault,
	warmed <-chan struct{},
	retryInterval time.Duration,
) run.Func {
	return func(ctx context.Context) error {
		for range attached {
			select {
			case <-ctx.Done():
				return nil
			case <-warmed:
			}
		}
		for {
			pending := rebuildStale(ctx, index, store)
			for _, extra := range attached {
				pending = rebuildStale(ctx, extra.index, extra.store) || pending
			}
			if !pending {
				<-ctx.Done()
				return nil
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(retryInterval):
			}
		}
	}
}

// rebuildStale rebuilds one index if it serves another build's rows, and reports
// whether it still does afterwards. A failure leaves the served rows in place, so
// it is logged and retried rather than reported as an outage.
func rebuildStale(ctx context.Context, index *vaultapi.Index, store storage.PageStorage) bool {
	if ctx.Err() != nil || index.StaleBuild() == "" {
		return false
	}
	if err := index.RebuildStale(ctx, store); err != nil {
		glog.Warningf(
			"index rebuild failed for %s, still serving the saved index: %v",
			index.VaultName(),
			err,
		)
	}
	return index.StaleBuild() != ""
}

// refreshLinks keeps every vault's page/link index current. The first tick
// builds each index in full; every later tick is a stat-only walk that re-reads
// only the files whose size or modification time moved. It runs off the request
// path, so a page read never waits for a walk it did not need — a read that
// arrives before the first build finishes builds its own vault through
// LinkIndex.Ensure instead of failing.
func (a *application) refreshLinks(links *vaultapi.LinkRegistry) run.Func {
	return func(ctx context.Context) error {
		refresh := a.RefreshInterval.Duration()
		if refresh <= 0 {
			refresh = 30 * time.Second
		}
		// The walk gets its own ticker rather than an elapsed-time comparison
		// against the refresh tick. Comparing `time.Since(lastWalk)` to the
		// interval fires one tick late whenever the tick's phase lands a hair
		// short — a 60s interval on a 30s tick measured 90s — because the check
		// only runs at multiples of the refresh interval. A ticker has no such
		// phase: it fires on its own schedule.
		ticker := time.NewTicker(linkRefreshCadence(a.LinkRefreshInterval.Duration(), refresh))
		defer ticker.Stop()
		a.refreshLinkIndexes(ctx, links)
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				a.refreshLinkIndexes(ctx, links)
			}
		}
	}
}

// refreshLinkIndexes rebuilds every vault's link index. The walk is stat-only for
// unchanged files, but "stat-only" is still one os.Lstat per page — twelve vaults
// over ~15.7k pages is tens of thousands of stats — which is why its cadence is
// bounded rather than run on every refresh tick.
func (a *application) refreshLinkIndexes(ctx context.Context, links *vaultapi.LinkRegistry) {
	for _, index := range links.Indexes() {
		if err := index.Refresh(ctx); err != nil {
			glog.Warningf("link index refresh failed: %v", err)
		}
	}
}

// linkRefreshCadence returns the link index rebuild period. A non-positive
// configured value means "every refresh tick", which is the refresh interval
// itself; a zero would otherwise hand time.NewTicker a panic.
func linkRefreshCadence(configured, refresh time.Duration) time.Duration {
	if configured > 0 {
		return configured
	}
	if refresh > 0 {
		return refresh
	}
	return time.Second
}

// attachedScanCursor is the loop-local change-detection state of one attached
// vault: when each backstop and the worktree diff last ran, and the commit whose
// tree changes are already folded into the page state (the base for the next
// tree-to-tree diff).
type attachedScanCursor struct {
	lastFull         time.Time
	lastWalk         time.Time
	lastWorktreeDiff time.Time
	lastHead         string
}

// attachedRefresh keeps one attached vault's index current, and publishes a row
// change for every page it re-reads so the board's change stream carries the
// attached vault too.
//
// ⚠️ It never uses the filesystem watch, even in -watch mode. On macOS the watch
// holds one descriptor per watched file, so watching every configured vault
// exhausted the process's descriptor limit and the HTTP server stopped
// accepting connections ("accept: too many open files") — taking the primary
// vault's API down with it. Measured 2026-11-23 on a 13-vault probe.
//
// It is a polling incremental watcher instead of a per-change full rebuild: each
// tick reads only the size and modification time of every page (ReadDir + stat,
// no file reads — ~110ms over 31k pages), diffs that against the previous tick,
// and re-reads only the pages that changed. A full rebuild over a 31k-page vault
// costs tens of seconds and is frequently abandoned when git-ai-sync commits
// mid-read, which is what made an attached vault's change take up to two minutes
// to reach the board. The incremental path makes it one page read.
//
// A periodic full rebuild stays as a backstop for anything the diff cannot see
// (a page that became readable, a missed stat), spaced at a much longer
// backstop interval than the poll.
//
// The unavailable line is logged when the vault goes unavailable, not on every
// failed tick: a vault that stays broken would otherwise log every refresh
// interval forever. /readiness keeps naming it for as long as it stays down, and
// recovery is logged once so the outage has a visible end.
func (a *application) attachedRefresh(extra attachedVault) run.Func {
	return func(ctx context.Context) error {
		interval := a.AttachedPollInterval.Duration()
		if interval <= 0 {
			interval = time.Second
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		// Seeded from the startup build, which already logged a failure itself.
		unavailable := !extra.index.Built()
		state := extra.state
		lastScan := time.Now()
		cursor := attachedScanCursor{lastFull: time.Now(), lastWalk: time.Now()}
		// A tick is skipped outright when HEAD has not moved since the page state
		// was last brought current and neither the worktree-diff cadence nor a
		// backstop is due: the cheap per-tick check is ResolveHead (a read of
		// .git/HEAD), not a git subprocess. When HEAD has moved, a tree-to-tree
		// diff picks up committed changes without touching the working tree.
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				// The poll tick is cheap; the page walk is not — one stat per page,
				// and a full `25 Tasks` dir is 15.6k of them. Walking on every tick
				// was the process's dominant CPU cost, so the walk keeps its own,
				// longer cadence while the diff-and-apply stays on the poll interval.
				// A skipped tick leaves `state` untouched, so the next diff sees only
				// what the next walk observed.
				if scan := a.AttachedScanInterval.Duration(); scan > 0 &&
					time.Since(lastScan) < scan {
					continue
				}
				head := vaultapi.ResolveHead(extra.cfg.VaultPath)
				if a.skipIdleTick(extra, head, &cursor) {
					lastScan = time.Now()
					continue
				}
				lastScan = time.Now()
				state = a.attachedTick(ctx, extra, state, &unavailable, &cursor)
			}
		}
	}
}

// skipIdleTick reports whether this tick can skip the scan, and records the
// tick's liveness verification when it can.
//
// A quiet vault still has to prove it is alive: without the verification its
// freshness signal ages past StaleAfter and /readiness flips to 503 on a vault
// that is simply idle. A vault whose startup build never published, a page that
// failed to apply, or a backstop that is due must still reach attachedTick.
// Skipping costs no git child: ResolveHead reads .git/HEAD directly, unlike the
// git-status TreeIdle check this replaces.
//
// ⚠️ A HEAD move is never skipped on a page-directory fingerprint: walking every
// page's metadata to guess whether a commit changed anything cost more than the
// tree-to-tree diff that answers it exactly, and an in-place edit that leaves the
// directory mtime unchanged moves no directory-level signal. The tick proceeds to
// attachedTick, whose incremental path runs the cheap tree diff; an unchanged
// commit lands with no changes and advances cursor.lastHead there.
func (a *application) skipIdleTick(
	extra attachedVault,
	head string,
	cursor *attachedScanCursor,
) bool {
	if head == "" {
		return false
	}
	if time.Since(cursor.lastWalk) >= attachedPageStateBackstopInterval {
		return false
	}
	if cursor.lastWorktreeDiff.IsZero() ||
		time.Since(cursor.lastWorktreeDiff) >= attachedWorktreeDiffInterval {
		return false
	}
	if extra.index.PendingRefresh() || time.Since(cursor.lastFull) >= attachedFullRebuildInterval {
		return false
	}
	if !extra.index.Built() {
		return false
	}
	// HEAD has not moved since the last scan, and the worktree-diff cadence and
	// the backstop are not due (checked above): nothing can have changed that
	// this tick would apply, so skip without walking the page directories. An
	// uncommitted working-tree edit is only applied by the worktree diff anyway
	// (scanIncremental returns the state unchanged while HEAD is unchanged and
	// the worktree diff is not due).
	if head == cursor.lastHead {
		logIdleSkip(head, extra.index.IndexedHead())
		extra.index.MarkHeadCurrent(head)
		extra.index.Verify()
		return true
	}
	return false
}

// logIdleSkip records a refresh tick that skipped its diff because HEAD had not
// moved since the last scan and neither the worktree diff nor the backstop was
// due. It is per-tick internal-state detail, so it is gated at V(1) — a V0 line
// on every idle tick would be always-on noise in production (glog V0 is for
// operator-visible state changes, not the loop's per-tick decisions). The two
// heads make the skip's independence from HEAD observable: on a git-ai-sync
// vault a commit that lands between refreshes leaves head != indexed_head on
// the skip line.
func logIdleSkip(head, indexedHead string) {
	glog.V(1).Infof("skip: idle head=%s indexed_head=%s", head, indexedHead)
}

// scanAttachedPages returns the page state for one tick. When a previous state
// exists and the full-walk backstop is not due, it updates only the pages git
// reports changed, stat-ing just those instead of walking every page directory:
// the worktree diff (ChangedSet) when its cadence is due, otherwise the cheap
// tree-to-tree diff between the state's last head and the current HEAD when
// HEAD moved. A tick with neither due returns the state unchanged. It falls
// back to the full ScanPageState walk when there is no previous state, the
// backstop is due, or the diff cannot be computed (non-git vault, no indexed
// head, git error). It reports whether the full walk ran.
func (a *application) scanAttachedPages(
	ctx context.Context,
	extra attachedVault,
	state vaultapi.PageState,
	cursor *attachedScanCursor,
) (vaultapi.PageState, bool, error) {
	head := vaultapi.ResolveHead(extra.cfg.VaultPath)
	if !fullWalkDue(state, cursor) {
		if next, handled := scanIncremental(ctx, extra, state, head, cursor); handled {
			return next, false, nil
		}
	}
	next, err := vaultapi.ScanPageStateHint(ctx, extra.cfg, len(state))
	if err != nil {
		return nil, false, err
	}
	if head != "" {
		cursor.lastHead = head
	}
	// The full walk already read every page, so it supersedes a due worktree
	// diff; the next one is owed a full cadence from here.
	cursor.lastWorktreeDiff = time.Now()
	return next, true, nil
}

// fullWalkDue reports whether the next scanAttachedPages call runs the full
// page-state walk instead of the incremental changed-set path: there is no
// previous state yet, or the backstop interval is due.
func fullWalkDue(state vaultapi.PageState, cursor *attachedScanCursor) bool {
	return state == nil || time.Since(cursor.lastWalk) >= attachedPageStateBackstopInterval
}

// scanIncremental handles a tick from the cheap changed-set paths and reports
// whether it did. It reports false when the full walk must run instead: a due
// worktree diff whose git command failed or has no base, a moved HEAD whose
// tree diff failed, or a vault with no resolvable HEAD. When neither diff is
// due and HEAD is unchanged it returns state itself with handled true.
func scanIncremental(
	ctx context.Context,
	extra attachedVault,
	state vaultapi.PageState,
	head string,
	cursor *attachedScanCursor,
) (vaultapi.PageState, bool) {
	worktreeDue := cursor.lastWorktreeDiff.IsZero() ||
		time.Since(cursor.lastWorktreeDiff) >= attachedWorktreeDiffInterval
	if worktreeDue {
		return scanWorktreeDiff(ctx, extra, state, head, cursor)
	}
	if head == "" || cursor.lastHead == "" {
		return nil, false
	}
	if head == cursor.lastHead {
		return state, true
	}
	return scanTreeDiff(ctx, extra, state, head, cursor)
}

// scanWorktreeDiff runs the worktree diff and untracked scan (ChangedSet) and
// updates the state for its pages. It reports false when the full walk must
// run instead.
func scanWorktreeDiff(
	ctx context.Context,
	extra attachedVault,
	state vaultapi.PageState,
	head string,
	cursor *attachedScanCursor,
) (vaultapi.PageState, bool) {
	base := extra.index.IndexedHead()
	if base == "" {
		return nil, false
	}
	next, err := vaultapi.ScanPageStateChanged(ctx, extra.cfg, base, state)
	if err != nil {
		glog.V(2).Infof(
			"attached watch: changed-set scan of %q failed, walking: %v",
			extra.cfg.VaultName,
			err,
		)
		return nil, false
	}
	cursor.lastWorktreeDiff = time.Now()
	if head != "" {
		cursor.lastHead = head
	}
	return next, true
}

// scanTreeDiff runs the tree-to-tree diff between the state's last head and
// head and updates the state for its pages. It reports false when the full
// walk must run instead.
func scanTreeDiff(
	ctx context.Context,
	extra attachedVault,
	state vaultapi.PageState,
	head string,
	cursor *attachedScanCursor,
) (vaultapi.PageState, bool) {
	tickCtx, cancel := context.WithTimeout(ctx, refreshTickDeadline)
	defer cancel()
	next, err := vaultapi.ScanPageStateChangedBetween(
		tickCtx,
		extra.cfg,
		cursor.lastHead,
		head,
		state,
	)
	if err != nil {
		// The git subprocess is killed by CommandContext when the deadline fires, so
		// its error is an exec.ExitError rather than the context error: check
		// tickCtx.Err() too so a deadline-killed tree diff is retried next tick
		// instead of falling back to a full walk under the load that caused it.
		if tickDeadlineExceeded(err) || tickCtx.Err() != nil {
			// A tree diff cut off at the deadline is transient: keep the state and
			// cursor.lastHead so the next tick retries the same diff instead of
			// escalating to a full walk under the load that caused the deadline.
			glog.V(2).Infof(
				"attached watch: tree diff of %q exceeded deadline, retrying: %v",
				extra.cfg.VaultName,
				err,
			)
			return state, true
		}
		glog.V(2).Infof(
			"attached watch: tree diff of %q failed, walking: %v",
			extra.cfg.VaultName,
			err,
		)
		return nil, false
	}
	cursor.lastHead = head
	return next, true
}

// attachedTick applies one poll's page diff to the attached index and returns
// the state to diff against next tick. It falls back to a full rebuild when a
// change could not be applied incrementally or the backstop interval is due.
func (a *application) attachedTick(
	ctx context.Context,
	extra attachedVault,
	state vaultapi.PageState,
	unavailable *bool,
	cursor *attachedScanCursor,
) vaultapi.PageState {
	next, walked, err := a.scanAttachedPages(ctx, extra, state, cursor)
	if err != nil {
		// A permission denial is not a transient read failure: the tree stays
		// unreachable for as long as the grant is missing, so the index will never
		// refresh. Mark the vault unavailable so /readiness names it and the board
		// shows its banner, instead of logging "keeping the index" and serving a
		// frozen index that reads exactly like a current one.
		if stderrors.Is(err, os.ErrPermission) {
			if extra.index.SetScanUnavailable(true) {
				glog.Warningf("%s: %v", vaultapi.UnavailableLine(extra.cfg.VaultName), err)
			}
			return state
		}
		// Any other read failure is treated as transient: keep the current index and
		// try again next tick rather than diffing it as "every page vanished".
		glog.Warningf(
			"attached watch: scanning %q failed, keeping the index: %v",
			extra.cfg.VaultName,
			err,
		)
		return state
	}
	if walked {
		cursor.lastWalk = time.Now()
	}
	if extra.index.SetScanUnavailable(false) {
		glog.V(1).Infof("vault=%s rows_source=available", extra.cfg.VaultName)
	}
	if state == nil {
		// First successful scan after a failed startup scan: rebuild rather than
		// diff against nothing and publish a row per page.
		a.rebuildAttached(ctx, extra, unavailable)
		cursor.lastFull = time.Now()
		return next
	}
	if !extra.index.Built() {
		// A failed or abandoned startup build leaves the index empty or partial;
		// the incremental path would only ever add to it. Rebuild until a build
		// succeeds, exactly as the HEAD-gated loop did, rather than serving a
		// partial vault for up to the backstop interval.
		a.rebuildAttached(ctx, extra, unavailable)
		cursor.lastFull = time.Now()
		return next
	}
	changes := vaultapi.DiffPageState(state, next)
	applied := vaultapi.ApplyPageChanges(ctx, extra.index, extra.store, changes)
	if !applied || time.Since(cursor.lastFull) >= attachedFullRebuildInterval {
		a.backstopAttached(ctx, extra, unavailable, cursor)
		return next
	}
	// The changes the scan found are applied, and the page state is current with
	// cursor.lastHead: record that head for readiness without moving the diff base.
	// Without this, a vault whose HEAD moves faster than the scan interval never
	// reaches the head==lastHead skip branch and /readiness reports index_lagging
	// continuously. It runs only after every change applied — a failed apply went
	// through the backstop above (markRefreshed), and the rebuild paths above own
	// the head themselves.
	if cursor.lastHead != "" {
		extra.index.MarkHeadCurrent(cursor.lastHead)
	}
	extra.index.Verify()
	return next
}

// backstopAttached runs the backstop changed-set refresh for one tick and
// advances cursor.lastFull unless the tick was cut off at its deadline.
//
// The backstop refreshes the CHANGED SET since the commit the index corresponds
// to instead of rebuilding the whole vault: the diff already lists everything the
// stat scan could not see, so a page that became readable or a missed stat is
// still picked up, at one diff's cost.
func (a *application) backstopAttached(
	ctx context.Context,
	extra attachedVault,
	unavailable *bool,
	cursor *attachedScanCursor,
) {
	tickCtx, cancel := context.WithTimeout(ctx, refreshTickDeadline)
	_, _, err := extra.index.RefreshChangedNoFingerprint(tickCtx, extra.store)
	cancel()
	if tickDeadlineExceeded(err) {
		// A tick cancelled at its deadline is transient: leave lastFull
		// untouched so the next tick retries the backstop instead of waiting
		// out the 10-minute interval.
		return
	}
	if err != nil && !stderrors.Is(err, vaultapi.ErrPartialRefresh) {
		a.rebuildAttached(ctx, extra, unavailable)
	}
	cursor.lastFull = time.Now()
}

// rebuildAttached rebuilds an attached vault's index in full and logs the
// unavailable transition once, so a vault that stays broken does not log every
// backstop tick.
func (a *application) rebuildAttached(ctx context.Context, extra attachedVault, unavailable *bool) {
	err := extra.index.Build(ctx, extra.store)
	switch {
	case err != nil && !*unavailable:
		glog.Warningf("%s: %v", vaultapi.UnavailableLine(extra.cfg.VaultName), err)
		*unavailable = true
	case err == nil && *unavailable:
		glog.V(1).Infof("vault=%s rows_source=available", extra.cfg.VaultName)
		*unavailable = false
	}
}

// attachedWriters returns one writer per attached vault, so a board write that
// names an attached vault lands in that vault's own tree.
//
// Only local mode can supply one. A git-rest instance knows exactly one
// repository URL, so it has no route to another vault's repository; leaving the
// map empty is what makes the handler refuse such a write with
// vault_write_unavailable instead of committing the page into the primary's
// repository. The per-vault writer is wrapped in the same indexing decorator the
// primary uses, bound to that vault's own index — the primary's index must never
// gain a row for a page that lives elsewhere.
func (a *application) attachedWriters(attached []attachedVault) map[string]gitrest.Client {
	if !a.LocalWrite {
		return nil
	}
	writers := make(map[string]gitrest.Client, len(attached))
	for _, extra := range attached {
		writers[extra.cfg.VaultName] = vaultapi.NewIndexingWriter(
			vaultapi.NewLocalFileWriter(extra.cfg.VaultPath),
			extra.index,
			libtime.NewCurrentDateTime(),
		)
	}
	return writers
}

// attachSecondaryIndexes makes every attached vault's rows reach the change
// stream, and attaches its index to the primary's list queries. An attached
// index publishes its own rows so the board applies its change instead of
// waiting for a full resync.
func attachSecondaryIndexes(index *vaultapi.Index, hub *stream.Hub, attached []attachedVault) {
	for _, extra := range attached {
		extra.index.SetChangeSink(hub)
		index.Attach(extra.index)
	}
}

// eventVaultName is the vault identity this instance stamps on published task
// change events. It is deliberately separate from VaultName: VaultName is what
// the read API reports and what an operator sees, while this is the routing slug
// every consumer compares against. Where they differ, the event must carry the
// slug or the task is dropped as foreign by the executor that owns it.
func (a *application) eventVaultName() string {
	if a.EventVaultName != "" {
		return a.EventVaultName
	}
	return a.VaultName
}

// gitRestSecret resolves the credential this instance sends to git-rest.
// GIT_REST_SECRET wins; an empty value falls back to GATEWAY_SECRET so a
// deployment that sets only the legacy single variable keeps today's behaviour.
// The two are deliberately separate: one variable could not enable writes
// (git-rest requires its secret) and leave headerless reads open at the same
// time, so every attempt to fix one half broke the other.
func (a *application) gitRestSecret() string {
	if a.GitRestSecret != "" {
		return a.GitRestSecret
	}
	return a.GatewaySecret
}

// gitRestTimeout bounds one git-rest round-trip. It sits below the executor's
// 30-second claim timeout on purpose: a claim handled here can make two
// git-rest calls (a claim-ref listing, then a claim-ref push), so a 10-second
// per-call cap keeps the whole handler inside the executor's budget and turns a
// saturated git-rest into a clean error instead of a hanging request. The
// timeout also feeds the write-stall signal: a call that hits it is recorded as
// a timeout and turns /readiness not-ready. The claim-ref client does not use
// it: a claim write pushes and is bounded by claimRefTimeout instead.
const gitRestTimeout = 10 * time.Second

// gitRestHTTPClient is the HTTP client every git-rest call uses. It is a
// dedicated client because http.DefaultClient carries no timeout.
func gitRestHTTPClient() *http.Client {
	return &http.Client{Timeout: gitRestTimeout}
}

// claimRefTimeout bounds one claim-ref git-rest round-trip. A claim write is a
// git push to the origin, and the measured push on nukedev takes 10.6–12.7 s —
// longer than gitRestTimeout — so the generic 10-second cap cut a write that had
// already landed: the ref existed at the origin, vault-api answered 500, and the
// lease stayed held with no Job behind it (nukedev 2026-12-25). 25 s covers the
// measured push (and the 21.7 s p90 push seen on prod) while staying inside the
// executor's 30-second claim timeout; the claim write handlers bound the whole
// handler to the same 25 s so the listing before the push and the push share
// that budget.
const claimRefTimeout = handler.ClaimWriteTimeout

// claimRefHTTPClient is the HTTP client the claim-ref client uses. It is
// separate from gitRestHTTPClient because a claim-ref write is a synchronous
// git push to the origin (10.6–12.7 s measured on nukedev), longer than the
// generic 10 s cap.
func claimRefHTTPClient() *http.Client {
	return &http.Client{Timeout: claimRefTimeout}
}

// fileWriter returns the writer every file write lands through: the vault's
// working tree itself in local-write mode, git-rest otherwise.
func (a *application) fileWriter() vaultapi.FileClient {
	if a.LocalWrite {
		// Say it once, at boot: a set GIT_REST_URL reads as "this instance writes
		// through git-rest", and it is exactly what a half-finished switch to local
		// mode leaves behind. Silence here would make the two modes indistinguishable
		// from the configuration alone.
		if a.GitRestURL != "" {
			glog.Warningf(
				"local-write is on: GIT_REST_URL=%q is ignored for file writes, which land in %q",
				a.GitRestURL,
				a.VaultPath,
			)
		}
		return vaultapi.NewLocalFileWriter(a.VaultPath)
	}
	return gitrest.NewClient(
		a.GitRestURL,
		a.gitRestSecret(),
		gitRestHTTPClient(),
		libtime.NewCurrentDateTime(),
		a.gitRestOptions()...,
	)
}

// gitRestOptions returns the client options every git-rest client carries: the
// shared write-stall tracker when one is installed.
func (a *application) gitRestOptions() []gitrest.Option {
	if a.writeHealth == nil {
		return nil
	}
	return []gitrest.Option{gitrest.WithHealth(a.writeHealth)}
}

// refClient returns the claim-ref client, sharing the write-stall tracker with
// the file writer. It uses claimRefTimeout, not gitRestTimeout, because a claim
// write is a push. The shared tracker's 8 s threshold is deliberate: a claim
// push that takes 10.6–12.7 s records as stalled and the gauge reports it, but
// /readiness keeps answering 200 with write_stall set — a slow write is a
// signal, not a readiness failure.
func (a *application) refClient() gitrest.RefClient {
	return gitrest.NewRefClient(
		a.GitRestURL,
		a.gitRestSecret(),
		claimRefHTTPClient(),
		libtime.NewCurrentDateTime(),
		a.gitRestOptions()...,
	)
}

// validateLockConfig refuses a non-positive lock timeout at startup: a zero or
// negative client timeout would either fail every take immediately or disable
// the bound entirely.
func (a *application) validateLockConfig(ctx context.Context) error {
	if a.LockTimeout.Duration() <= 0 {
		return errors.Wrapf(
			ctx,
			errors.Errorf(ctx, "lock timeout must be > 0, got %s", a.LockTimeout.Duration()),
			"validate lock config",
		)
	}
	return nil
}

// lockClient returns the git-rest lock client. It is deliberately built without
// the write-stall tracker options: a take or release may legitimately last up
// to the lock timeout, so it must never count as a stalled round-trip or flip
// /readiness's write_stall.
func (a *application) lockClient() gitrest.LockClient {
	return gitrest.NewLockClient(
		a.GitRestURL,
		a.gitRestSecret(),
		gitRestHTTPClient(),
		a.LockTimeout.Duration(),
	)
}

// newIndex builds the primary vault index from the application's config.
func (a *application) newIndex(metrics vaultapi.Metrics) *vaultapi.Index {
	return vaultapi.NewIndex(vaultapi.Config{
		VaultPath:     a.VaultPath,
		VaultName:     a.VaultName,
		TasksDir:      a.TasksDir,
		GoalsDir:      a.GoalsDir,
		TopicsDir:     a.TopicsDir,
		ObjectivesDir: a.ObjectivesDir,
		DecisionsDir:  a.DecisionsDir,
		DailyDir:      a.DailyDir,
		StaleAfter:    a.StaleAfter.Duration(),
		LockEnabled:   a.LockEnabled,
	}, metrics)
}

// installWriteHealth builds the shared git-rest round-trip tracker and installs
// it on the index, so both clients and /readiness report one signal: a claim or
// write that hangs or times out on a saturated git-rest turns the readiness
// probe not-ready while the tree and index still look fresh.
func (a *application) installWriteHealth(index *vaultapi.Index) {
	a.writeHealth = gitrest.NewHealth()
	index.SetWriteHealth(a.writeHealth)
}

// inboundSecret is the secret the inbound gate requires. It is GATEWAY_SECRET
// alone: GIT_REST_SECRET is the outbound credential and must never widen or
// narrow the gate, so each role reads its own field at its own call site.
func (a *application) inboundSecret() string {
	return a.GatewaySecret
}

// Run opens the listener before anything else: the first index build takes
// minutes on a large vault, and a port that refuses connections for that long
// reads as "down" to every caller. Until the build finishes the boot gate
// answers /healthz 200 and everything else 503 {"status":"starting"}.
func (a *application) Run(ctx context.Context, _ libsentry.Client) error {
	gate := handler.NewBootGate()
	// Wait for both halves: when the HTTP server exits first it cancels boot, and
	// returning immediately would cut off boot's shutdown snapshot save mid-write.
	return run.CancelOnFirstFinishWait(ctx,
		libhttp.NewServer(a.Listen, gate),
		func(ctx context.Context) error { return a.boot(ctx, gate) },
	)
}

// boot builds the indexes, opens the gate onto the real handler, and runs the
// background loops until ctx ends.
func (a *application) boot(ctx context.Context, gate *handler.BootGate) error {
	if err := a.validateLockConfig(ctx); err != nil {
		return err
	}
	metrics := vaultapi.NewMetrics(a.InstanceStage, a.VaultName)

	storageConfig := storage.DefaultConfig()
	storageConfig.TasksDir = a.TasksDir
	storageConfig.GoalsDir = a.GoalsDir
	storageConfig.TopicsDir = a.TopicsDir
	store := vaultapi.NewCountingPageStorage(storage.NewPageStorage(storageConfig), metrics)

	index := a.newIndex(metrics)
	changes := newChangeHub(index)
	build, snapshots := a.warmIndex(ctx, index, store)
	// The vault list GET /api/v1/vaults serves. It is read here, in Go, from the
	// same config loader multi-vault mode uses — never by shelling `vault-cli
	// config list`, which is the call this endpoint exists to retire. A load
	// failure leaves the list unset so the endpoint answers 503 rather than an
	// empty list that would read as "no vault configured".
	if configured, err := a.configuredVaults(ctx); err != nil {
		glog.Warningf("vault list unavailable: %v", err)
	} else {
		index.SetConfiguredVaults(configured)
	}

	attached, err := a.attachedVaults(ctx)
	if err != nil {
		return errors.Wrap(ctx, err, "attach vaults")
	}
	attachSecondaryIndexes(index, changes, attached)

	// The page and backlink surface reads its own index, because the task index
	// above holds only the three domain directories and no link targets. It is
	// one index per vault so a caller can name the vault it wants, and it is
	// built lazily: the refresh loop warms every vault on its first tick and a
	// page read that arrives sooner builds its own vault on demand.
	links := vaultapi.NewLinkRegistry(vaultapi.NewLinkIndex(vaultapi.Config{
		VaultPath: a.VaultPath,
		VaultName: a.VaultName,
	}))
	for _, extra := range attached {
		links.Attach(vaultapi.NewLinkIndex(extra.cfg))
	}

	// One producer for both paths: the write handlers publish through this handle and
	// the pull feed builds its emitter over the same one, so a change reaches the
	// topic once, published by whichever path saw it first.
	//
	// A Deferred rather than a built publisher: NewSyncProducer blocks while a broker
	// is unreachable, so constructing it here would make the read API's availability
	// depend on Kafka. publishTaskEvents installs the real one in the background, and
	// both paths report ErrNotReady until it does.
	taskPublisher := publisher.NewDeferred()

	factory := a.emitterFactory(taskPublisher)
	// A persisted baseline is what lets a restart resume where the previous
	// process stopped. Without one the feed adopts the current HEAD, and every
	// commit pushed while the process was down is skipped and never published.
	baselineStore := vaultapi.NoopBaselineStore()
	if a.EventBaselinePath != "" {
		baselineStore = vaultapi.NewFileBaselineStore(a.EventBaselinePath)
	}
	initialBaseline := a.loadBaseline(ctx, baselineStore)

	// Always a Feed, even with a nil factory: the no-broker case then still owns a
	// baseline and simply publishes nothing, so the loop needs no nil checks.
	feed := vaultapi.NewFeedWithBaseline(factory, publisher.IsPermanent, initialBaseline)
	defer feed.Close()

	// One write-stall tracker shared by both git-rest clients and /readiness.
	a.installWriteHealth(index)

	// Wrapped so every file this service lands is applied to the index in the same
	// call. The alternative — an upsert added to each write handler — is what left
	// every path but create and reopen serving stale rows for up to one rebuild
	// interval, because a forgotten call site looks exactly like a path that never
	// needed one.
	writer := vaultapi.NewIndexingWriter(a.fileWriter(), index, libtime.NewCurrentDateTime())
	// The ref client talks to the same git-rest instance on a different route.
	// It is separate from the writer because a claim write has a third outcome —
	// it lost the compare-and-swap — that a file write cannot report.
	refs := a.refClient()
	lockClient := a.lockClient()

	// The per-vault writers live on the index, beside the attached vaults they
	// belong to: it is the same registry that resolves an attached id, so a write
	// that resolves there finds its writer there too.
	index.SetAttachedWriters(a.attachedWriters(attached))

	gate.Open(handler.NewHandlerWithLocks(
		ctx, index, store, a.inboundSecret(), a.VaultPath, a.TasksDir, a.eventVaultName(),
		writer, libtime.NewCurrentDateTime(), taskPublisher, refs, links,
		handler.LockDeps{
			Client:  lockClient,
			Enabled: a.LockEnabled,
			Timeout: a.LockTimeout,
		}, changes,
	))
	glog.V(1).Infof("boot gate opened: first index published")

	warmSem := make(chan struct{}, attachedWarmConcurrency)
	// Buffered for every attached vault, so reporting a warm vault never blocks.
	warmed := make(chan struct{}, len(attached))
	runners := []run.Func{
		a.refresh(index, store, feed, baselineStore),
		a.publishTaskEvents(taskPublisher),
		a.refreshLinks(links),
		rebuildStaleIndexes(index, store, attached, warmed, staleRebuildRetryInterval),
	}
	for _, extra := range attached {
		runners = append(runners, a.attachedWarmAndRefresh(extra, build, warmSem, warmed))
	}
	if a.IndexSnapshotDir != "" && build != "" {
		runners = append(runners, a.persistIndexSnapshots(index, snapshots, attached, build))
	}
	// CancelOnFirstFinish returns on the FIRST runner to finish, so the process
	// would exit underneath a shutdown save that is still writing. Waiting for every
	// runner to return is what makes the final save land before the process ends.
	return run.CancelOnFirstFinishWait(ctx, runners...)
}

// warmIndex publishes the primary index from its snapshot when one validates and
// catches up, or with a full build. It returns the build identity and the store
// the background saver reuses, so a rejected snapshot and the save path agree.
func (a *application) warmIndex(
	ctx context.Context,
	index *vaultapi.Index,
	store storage.PageStorage,
) (string, vaultapi.IndexSnapshotStore) {
	build := a.snapshotBuild()
	snapshots := vaultapi.NewFileIndexSnapshotStore(a.IndexSnapshotDir, a.VaultName)
	if err := vaultapi.WarmOrBuild(ctx, index, store, snapshots, build); err != nil {
		glog.Warningf("initial index build failed: %v", err)
	}
	return build, snapshots
}

// snapshotBuild returns the build identity that keys the persisted index, and
// says once why persistence is off when a directory is configured but this
// binary cannot name the code it was built from.
func (a *application) snapshotBuild() string {
	if a.IndexSnapshotDir == "" {
		return ""
	}
	build := vaultapi.BuildIdentity()
	if build == "" {
		glog.Warningf(
			"index snapshots disabled: this binary has no clean VCS stamp, so a snapshot " +
				"could not be tied to the code that wrote it; every start is a full build",
		)
	}
	return build
}

// indexSnapshotInterval bounds how stale a persisted index may be when the
// process dies without a clean shutdown. A clean shutdown saves once more, so a
// planned restart always finds the last published state.
const indexSnapshotInterval = time.Minute

// persistIndexSnapshots saves every vault's index whenever its published state
// moved, and once more on shutdown so the next start of the same build is warm.
func (a *application) persistIndexSnapshots(
	index *vaultapi.Index,
	snapshots vaultapi.IndexSnapshotStore,
	attached []attachedVault,
	build string,
) run.Func {
	return func(ctx context.Context) error {
		last := make([]vaultapi.IndexSnapshotKey, 1+len(attached))
		saveAll := func(ctx context.Context) {
			last[0] = vaultapi.SaveSnapshotIfChanged(ctx, index, snapshots, build, last[0])
			for n, extra := range attached {
				last[n+1] = vaultapi.SaveSnapshotIfChanged(
					ctx, extra.index, extra.snapshots, build, last[n+1],
				)
			}
		}
		saveAll(ctx)
		ticker := time.NewTicker(indexSnapshotInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				// ctx is already cancelled; the final save must still run to completion,
				// bounded so a hung disk cannot hold the shutdown open.
				final, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
				saveAll(final)
				cancel()
				return nil
			case <-ticker.C:
				saveAll(ctx)
			}
		}
	}
}

// newChangeHub installs the local change stream on the primary index. The stream
// is the broker-free counterpart of the Kafka publisher: one row per frame, with a
// sequence number a browser resumes from.
func newChangeHub(index *vaultapi.Index) *stream.Hub {
	hub := stream.NewHub(4096)
	index.SetChangeSink(hub)
	return hub
}

// publishTaskEvents builds the change-event producer off the startup path and
// installs it on the deferred handle. It never fails the process: a broker that is
// unreachable at startup degrades to "no events yet" and retries, rather than
// taking the read API down with it.
func (a *application) publishTaskEvents(deferred *publisher.Deferred) run.Func {
	return func(ctx context.Context) error {
		if a.KafkaBrokers == "" {
			// Install a discard rather than leaving the handle unset: disabled is not the
			// same state as not-yet-built, and a write against an unset handle would log
			// an error on every success — noise that reads as a fault.
			deferred.Set(publisher.NewDiscard())
			// A warning, not Info: publishing nothing is correct for a local run and a
			// misconfiguration in a deployed instance, and the two are indistinguishable
			// from here. It is stated once, at startup.
			glog.Warningf("no kafka brokers configured — task change events disabled")
			<-ctx.Done()
			return nil
		}
		// The prefix may legitimately be empty (one cluster per stage), so this loop
		// only has to survive a broker outage.
		for {
			taskPublisher, closer, err := publisher.NewKafkaTaskPublisher(
				ctx,
				a.KafkaBrokers,
				base.TopicPrefix(a.TopicPrefix),
				libtime.NewCurrentDateTime(),
			)
			if err == nil {
				defer func() { _ = closer() }()
				deferred.Set(taskPublisher)
				glog.V(1).Infof("task change events enabled on prefix %s", a.TopicPrefix)
				break
			}
			glog.Errorf(
				"create task publisher failed, retrying in %s: %v",
				publisherRetryInterval,
				err,
			)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(publisherRetryInterval):
			}
		}
		<-ctx.Done()
		return nil
	}
}

// emitterFactory returns a constructor for the change-event emitter, or nil when
// no broker is configured.
//
// It does not build the producer: the deferred handle owns that, because
// NewSyncProducer blocks on an unreachable broker. The factory only assembles an
// emitter over whatever publisher the handle holds, so the pull path and the write
// path share one producer rather than each building its own.
func (a *application) emitterFactory(
	taskPublisher publisher.TaskPublisher,
) func(ctx context.Context) (vaultapi.Emitter, func() error, error) {
	if a.KafkaBrokers == "" {
		return nil
	}
	// An empty prefix is a legitimate configuration, not a mistake: cqrs's
	// base.TopicPrefix renders "" as no prefix segment and no leading dash, so the
	// topic is exactly "agent-task-v1-event". A cluster that serves a single stage
	// needs precisely that — the octopus agent lane runs one Strimzi cluster per
	// stage and its executor consumes "agent-task-v1-event" with TOPIC_PREFIX empty.
	// Requiring a prefix here would publish to "<prefix>-agent-task-v1-event", a
	// topic nothing consumes, which reads as wired and delivers nothing.
	return func(ctx context.Context) (vaultapi.Emitter, func() error, error) {
		return vaultapi.NewEmitter(
			vaultapi.Config{
				VaultPath: a.VaultPath,
				// The emitter stamps Vault on every task event, so it takes the
				// routing slug rather than the reported display name. The index
				// above keeps a.VaultName for its responses.
				VaultName:     a.eventVaultName(),
				TasksDir:      a.TasksDir,
				GoalsDir:      a.GoalsDir,
				TopicsDir:     a.TopicsDir,
				ObjectivesDir: a.ObjectivesDir,
			},
			vaultapi.NewGitDiffer(a.VaultPath),
			taskPublisher,
		), nil, nil
	}
}

// refresh rebuilds the index when the working tree's HEAD changes, or while the
// first successful build has not happened yet. A steady HEAD means no file is
// read, so the file-read counter stays flat between pulls; the tick still
// records a verification, which is what lets /readiness tell a running loop from
// a stopped one.
//
// After rebuilding it hands the new HEAD to the feed, which publishes one change
// event per task file that differs from the last published commit. That is what
// makes externally pushed changes visible without the controller's git scan.
func (a *application) refresh(
	index *vaultapi.Index,
	store storage.PageStorage,
	feed vaultapi.Feed,
	baselineStore vaultapi.BaselineStore,
) run.Func {
	if a.Watch {
		return a.watchRefresh(index, store, feed, baselineStore)
	}
	return func(ctx context.Context) error {
		ticker := time.NewTicker(a.RefreshInterval.Duration())
		defer ticker.Stop()
		// Persist only when the baseline actually moves, so a steady HEAD costs no
		// write. Seeded empty on purpose: one redundant save at startup is cheaper
		// than threading the loaded value through and getting the comparison wrong.
		savedBaseline := ""
		// Seeded to now so a freshly started process does not immediately rebuild on
		// top of its own startup build; the first HEAD move after the interval is what
		// triggers the next one.
		lastRebuild := time.Now()
		// Seeded to now for the same reason: the startup build already indexed the
		// tree, so the first changed-set diff can wait out one interval instead of
		// spawning git on the very first tick.
		lastDiff := time.Now()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				current := vaultapi.ResolveHead(a.VaultPath)
				rebuildOrVerify(
					ctx,
					index,
					store,
					&lastRebuild,
					&lastDiff,
					a.ChangedSetMinInterval.Duration(),
				)
				// Publish after the rebuild, never before it. Building the producer
				// blocks on an unreachable broker (sarama dials and retries), so
				// publishing first would stall the index the read path serves for the
				// whole dial timeout — the coupling this change exists to remove.
				//
				// The returned baseline is persisted only after a batch published, which
				// is what makes a restart resume from the last published commit instead
				// of adopting HEAD and skipping everything pushed while the process was
				// down. It deliberately lags when a range was abandoned: persisting the
				// skip would make it permanent, so the persisted value stays before the
				// abandoned range and a restart re-attempts it.
				next := feed.Advance(ctx, current)
				persistBaseline(ctx, baselineStore, next, &savedBaseline)
			}
		}
	}
}

// rebuildOrVerify applies one refresh tick.
//
// Built(), not Readiness().Ready, gates the first branch: Ready also fails on a
// stale tree, and a pod that has not published yet must build.
//
// The diff reads the working tree, not only a HEAD move. A writer edits the working
// tree long before anything commits it, so a HEAD gate leaves the index one commit
// behind — and it is the same gate the watch path deliberately does not have. The
// diff is a `git diff` plus a `git ls-files --others`, which on a 15k-page vault
// costs far more than the "tens of milliseconds" this comment used to claim: run on
// every tick it was the process's dominant cost (measured 2026-12-12), so it now
// runs at most once per ChangedSetMinInterval. That is a freshness bound, not a HEAD
// gate — the working tree is still what is read, just not on every tick. A run also
// drains the failed-page set without a separate pending signal, because the next
// run re-reads whatever failed.
//
// A never-built or failed startup build retries every tick rather than waiting out
// the rate limit, because until it succeeds the index serves nothing. A diff
// failure falls back to a rate-limited full build; a skipped rebuild still verifies
// the index, because otherwise verifiedAt stops advancing and /readiness flips to
// 503 once StaleAfter (5m by default) passes inside the interval — a self-inflicted
// outage.
func rebuildOrVerify(
	ctx context.Context,
	index *vaultapi.Index,
	store storage.PageStorage,
	lastRebuild *time.Time,
	lastDiff *time.Time,
	minDiffInterval time.Duration,
) {
	if !index.Built() {
		// A pod that has not published yet must build: the rate limit guards the
		// steady state, not the first build.
		if err := index.Build(ctx, store); err != nil {
			glog.Warningf("index rebuild failed: %v", err)
		}
		*lastRebuild = time.Now()
		return
	}
	// Within the changed-set bound, keep the liveness signal moving without
	// spawning git. Verify() is what a diff tick would have done to verifiedAt
	// anyway, so /readiness cannot age past StaleAfter just because this tick was
	// skipped — the outage the verify exists to prevent.
	if minDiffInterval > 0 && time.Since(*lastDiff) < minDiffInterval {
		index.Verify()
		return
	}
	// The tick's work runs under refreshTickDeadline so a loaded host's slow
	// git diffs cannot hold the loop for 10–30 s.
	tickCtx, cancel := context.WithTimeout(ctx, refreshTickDeadline)
	defer cancel()
	*lastDiff = time.Now()
	// Apply only the pages that differ from the commit the index content
	// corresponds to. This is the deployed path — the pods run without --watch —
	// so a full archive export here was the whole cost this change removes.
	// It runs even when HEAD has not moved, because the working tree can change
	// before anything commits it. The diff is the change signal itself: a
	// page-directory fingerprint walked to guess whether the diff would find
	// anything cost a stat of every page (bulkScanFingerprintDir) and could not
	// see an in-place edit that left the directory mtime unchanged, so the tick
	// runs the diff directly and never walks the fingerprint.
	_, _, refreshErr := index.RefreshChangedNoFingerprint(tickCtx, store)
	if refreshErr == nil || stderrors.Is(refreshErr, vaultapi.ErrPartialRefresh) {
		// A partial refresh is not a reason to rebuild: the base advanced and the
		// failed pages are re-read as ghosts on the next tick.
		return
	}
	// A tick that ran past its deadline was cancelled on purpose: the next tick
	// retries the same diff, so this is transient, not a reason to rebuild the
	// whole vault (the fallback below would read the vault for tens of seconds
	// under exactly the load that caused the deadline).
	if tickDeadlineExceeded(refreshErr) {
		glog.Warningf("refresh tick exceeded deadline: %v", refreshErr)
		index.Verify()
		return
	}
	// No base has published yet, or the diff itself failed: a full build is the only
	// way forward, and it stays rate-limited because it reads the whole vault.
	if shouldRebuild(*lastRebuild, time.Now()) {
		if err := index.Build(ctx, store); err != nil {
			glog.Warningf("index rebuild failed: %v", err)
		}
		*lastRebuild = time.Now()
		return
	}
	// The rate limit deferred the rebuild. Record the failure and keep the loop's
	// liveness signal moving: leaving verifiedAt untouched would let it age past
	// StaleAfter and flip /readiness to 503 over a transient git error, while the
	// index is still serving.
	glog.Warningf("changed-set refresh failed: %v", refreshErr)
	index.Verify()
}

// tickDeadlineExceeded reports whether a refresh error is the tick's own
// deadline (or the parent context ending) rather than a diff failure.
func tickDeadlineExceeded(err error) bool {
	return stderrors.Is(err, context.DeadlineExceeded) || stderrors.Is(err, context.Canceled)
}

// watchRefresh is the local-mode refresh: the filesystem watch drives rebuilds,
// with no git-HEAD gate, so an edit is visible without a commit. The change-event
// feed still advances on each rebuild, which keeps a local instance's baseline
// moving even though nothing pushes to it.
func (a *application) watchRefresh(
	index *vaultapi.Index,
	store storage.PageStorage,
	feed vaultapi.Feed,
	baselineStore vaultapi.BaselineStore,
) run.Func {
	return func(ctx context.Context) error {
		savedBaseline := ""
		onHead := func(head string) {
			next := feed.Advance(ctx, head)
			persistBaseline(ctx, baselineStore, next, &savedBaseline)
		}
		return vaultapi.WatchRefresh(
			ctx,
			index,
			store,
			vaultapi.WatchTargets(vaultapi.Config{
				VaultPath:     a.VaultPath,
				VaultName:     a.VaultName,
				TasksDir:      a.TasksDir,
				GoalsDir:      a.GoalsDir,
				TopicsDir:     a.TopicsDir,
				ObjectivesDir: a.ObjectivesDir,
			}),
			a.RefreshInterval.Duration(),
			onHead,
		)
	}
}

// persistBaseline records the baseline the feed will resume from, and only when it
// moved: a steady HEAD then costs no write. A save failure is logged rather than
// returned, because losing persistence degrades to the process-local baseline
// rather than breaking publishing.
func persistBaseline(
	ctx context.Context,
	store vaultapi.BaselineStore,
	next string,
	saved *string,
) {
	if next == "" || next == *saved {
		return
	}
	if err := store.Save(ctx, next); err != nil {
		// saved is left alone deliberately: recording a failed write as saved would
		// suppress the retry on every later tick, and on a quiescent vault the file
		// would stay at the previous commit until the baseline moved again.
		glog.Warningf("persist event baseline failed: %v", err)
		return
	}
	*saved = next
}

// loadBaseline reads the persisted event baseline, drops one this repository
// can no longer diff, and logs what the feed resumes from. A read failure is
// not fatal: it falls back to adopting the current HEAD.
func (a *application) loadBaseline(
	ctx context.Context,
	baselineStore vaultapi.BaselineStore,
) string {
	initialBaseline, err := baselineStore.Load(ctx)
	if err != nil {
		// A baseline that cannot be read is not fatal: falling back to the
		// process-local behaviour is what the instance did before this seam
		// existed, and failing startup would take the read API down over it.
		glog.Warningf("load event baseline failed, adopting current HEAD: %v", err)
		initialBaseline = ""
	}

	// A baseline naming a commit this repository no longer holds cannot be diffed,
	// and that failure is not a broker error, so the feed would retry it forever.
	// Dropping it here — where adopting HEAD is still the safe fallback — is what
	// keeps a stale file from wedging publishing.
	initialBaseline = vaultapi.ResolveBaseline(
		ctx,
		vaultapi.NewGitDiffer(a.VaultPath),
		initialBaseline,
	)

	// Logged on success as well as on failure: the baseline a restart resumes from
	// is the only observable that separates a persisted baseline from a
	// process-local one, and a pod's log is readable where its filesystem is not.
	// "none" is a literal sentinel rather than an empty string so a reader can
	// never mistake an absent baseline for a commit.
	loadedBaseline := "none"
	if initialBaseline != "" {
		loadedBaseline = initialBaseline
	}
	glog.V(1).Infof("event baseline loaded: %s", loadedBaseline)
	return initialBaseline
}
