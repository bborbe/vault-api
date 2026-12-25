// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"time"

	libtime "github.com/bborbe/time"
	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
	"github.com/bborbe/vault-api/pkg/publisher"
	"github.com/bborbe/vault-api/pkg/stream"
)

// emitterFactory used to reject brokers-without-prefix on the belief that the
// topic would render as "-agent-task-v1-event". cqrs's base.TopicPrefix does the
// opposite — an empty prefix renders as no segment and no leading dash — so the
// octopus agent lane, which runs one cluster per stage and consumes
// "agent-task-v1-event", could not start at all: the process exited with
// "topic-prefix is required when kafka-brokers is set" on every boot.
var _ = Describe("emitterFactory", func() {
	It("builds an emitter when brokers are set and the prefix is empty", func() {
		app := &application{KafkaBrokers: "tls://broker:9093", TopicPrefix: ""}

		Expect(app.emitterFactory(publisher.NewDiscard())).NotTo(BeNil())
	})

	It("builds an emitter when brokers and a prefix are both set", func() {
		app := &application{KafkaBrokers: "tls://broker:9093", TopicPrefix: "develop"}

		Expect(app.emitterFactory(publisher.NewDiscard())).NotTo(BeNil())
	})

	It("returns no emitter when brokers are unset", func() {
		app := &application{KafkaBrokers: "", TopicPrefix: ""}

		Expect(app.emitterFactory(publisher.NewDiscard())).To(BeNil())
	})
})

var _ = Describe("gitRestSecret", func() {
	// The inbound gate and the outbound git-rest credential were one variable,
	// so enabling writes (git-rest requires a secret) gated every headerless
	// reader at the same time. These three cases pin the split: the dedicated
	// outbound secret wins, the legacy single variable still feeds the outbound
	// client, and an empty pair sends no secret.
	It("prefers the dedicated outbound secret over the inbound gate secret", func() {
		app := &application{GatewaySecret: "inbound", GitRestSecret: "outbound"}

		Expect(app.gitRestSecret()).To(Equal("outbound"))
	})

	It("falls back to the legacy gateway secret when no outbound secret is set", func() {
		app := &application{GatewaySecret: "legacy"}

		Expect(app.gitRestSecret()).To(Equal("legacy"))
	})

	It("sends no secret when neither is set", func() {
		app := &application{}

		Expect(app.gitRestSecret()).To(Equal(""))
	})
})

var _ = Describe("claimRefTimeout", func() {
	// A claim write is a git push to the origin (measured 10.6–12.7 s on nukedev
	// on 2026-12-25), so the generic 10 s round-trip cap cut writes that had
	// already landed and left orphan leases. The claim-ref client must be bounded
	// above the push duration and still below the executor's 30 s claim timeout.
	It(
		"bounds the claim-ref client above the measured push and below the executor's claim timeout",
		func() {
			Expect(claimRefTimeout).To(BeNumerically(">", 12*time.Second))
			Expect(claimRefTimeout).To(BeNumerically("<", 30*time.Second))
			Expect(claimRefHTTPClient().Timeout).To(Equal(claimRefTimeout))
		},
	)

	It("keeps the generic git-rest client at gitRestTimeout", func() {
		Expect(gitRestHTTPClient().Timeout).To(Equal(gitRestTimeout))
	})

	// refClient() must be built on claimRefHTTPClient(), not on the generic
	// 10 s client: a claim-ref call that answers after 11 s is cut by the generic
	// client and waited out by the claim-ref client, so the answer proves which
	// one refClient() carries.
	It("wires refClient to the claim-ref client timeout", func() {
		server := httptest.NewServer(http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(11 * time.Second)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`[]`))
			},
		))
		defer server.Close()
		app := &application{GitRestURL: server.URL}

		refs, err := app.refClient().ListClaimRefs(context.Background(), "claims/task/")
		Expect(err).To(BeNil())
		Expect(refs).To(BeEmpty())
	})
})

var _ = Describe("fileWriter", func() {
	// A stub git-rest that counts every request it receives. Local-write mode must
	// never reach it, even with GIT_REST_URL pointing at it: the laptop instance's
	// writes land in the working tree and nowhere else.
	var (
		requests  atomic.Int64
		stub      *httptest.Server
		vaultPath string
	)

	BeforeEach(func() {
		requests.Store(0)
		stub = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		vaultPath = GinkgoT().TempDir()
	})

	AfterEach(func() {
		stub.Close()
	})

	It("writes into the vault and never calls git-rest in local-write mode", func() {
		app := &application{LocalWrite: true, VaultPath: vaultPath, GitRestURL: stub.URL}

		Expect(app.fileWriter().WriteFile(context.Background(), "25 Tasks/A.md", []byte("x"))).
			To(Succeed())

		Expect(requests.Load()).To(BeZero())
		Expect(os.ReadFile(filepath.Join(vaultPath, "25 Tasks", "A.md"))).To(Equal([]byte("x")))
	})

	It("posts to git-rest and leaves the vault untouched by default", func() {
		app := &application{VaultPath: vaultPath, GitRestURL: stub.URL}

		Expect(app.fileWriter().WriteFile(context.Background(), "25 Tasks/A.md", []byte("x"))).
			To(Succeed())

		Expect(requests.Load()).To(Equal(int64(1)))
		_, err := os.Stat(filepath.Join(vaultPath, "25 Tasks", "A.md"))
		Expect(os.IsNotExist(err)).To(BeTrue())
	})
})

var _ = Describe("inboundSecret", func() {
	// The gate must stay on GATEWAY_SECRET alone. If the inbound call site were
	// ever pointed at gitRestSecret, setting only the outbound credential would
	// silently open the gate; this pins the inbound resolver to its own field.
	It("keeps the gate on GATEWAY_SECRET when a different outbound secret is set", func() {
		app := &application{GatewaySecret: "inbound", GitRestSecret: "outbound"}

		Expect(app.inboundSecret()).To(Equal("inbound"))
	})

	It("is open when only the outbound secret is set", func() {
		app := &application{GitRestSecret: "outbound"}

		Expect(app.inboundSecret()).To(Equal(""))
	})
})

var _ = Describe("eventVaultName", func() {
	It("prefers the routing slug when one is configured", func() {
		app := &application{VaultName: "private-personal", EventVaultName: "personal"}

		Expect(app.eventVaultName()).To(Equal("personal"))
	})

	It("falls back to the reported vault name when no slug is configured", func() {
		app := &application{VaultName: "private-personal"}

		Expect(app.eventVaultName()).To(Equal("private-personal"))
	})

	It("treats an explicitly empty slug as unset rather than stamping an empty vault", func() {
		app := &application{VaultName: "personal", EventVaultName: ""}

		Expect(app.eventVaultName()).To(Equal("personal"))
	})
})

// recordingStore records what was written and can be made to fail, so the save
// path and its retry can both be observed without a file.
type recordingStore struct {
	saves []string
	err   error
}

func (s *recordingStore) Load(context.Context) (string, error) { return "", nil }

func (s *recordingStore) Save(_ context.Context, baseline string) error {
	if s.err != nil {
		return s.err
	}
	s.saves = append(s.saves, baseline)
	return nil
}

var _ = Describe("persistBaseline", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	It("writes a baseline that moved", func() {
		store := &recordingStore{}
		saved := ""

		persistBaseline(ctx, store, "bbbbbbb2", &saved)

		Expect(store.saves).To(Equal([]string{"bbbbbbb2"}))
		Expect(saved).To(Equal("bbbbbbb2"))
	})

	It("writes nothing for an unchanged baseline", func() {
		store := &recordingStore{}
		saved := "bbbbbbb2"

		persistBaseline(ctx, store, "bbbbbbb2", &saved)

		Expect(store.saves).To(BeEmpty())
	})

	It("writes nothing for an empty baseline", func() {
		store := &recordingStore{}
		saved := ""

		persistBaseline(ctx, store, "", &saved)

		Expect(store.saves).To(BeEmpty())
	})

	It("retries a baseline whose save failed", func() {
		// Recording a failed write as saved would suppress every later attempt, and
		// on a quiescent vault the file would stay at the previous commit until the
		// baseline moved again — the failure this guards.
		store := &recordingStore{err: errors.New("volume is read-only")}
		saved := ""

		persistBaseline(ctx, store, "bbbbbbb2", &saved)
		Expect(saved).To(BeEmpty())

		store.err = nil
		persistBaseline(ctx, store, "bbbbbbb2", &saved)

		Expect(store.saves).To(Equal([]string{"bbbbbbb2"}))
		Expect(saved).To(Equal("bbbbbbb2"))
	})
})

var _ = Describe("attachedRefresh", func() {
	var (
		ctx    context.Context
		cancel context.CancelFunc
		root   string
		extra  attachedVault
		app    *application
		hub    *stream.Hub
	)

	BeforeEach(func() {
		ctx, cancel = context.WithCancel(context.Background())
		var err error
		root, err = os.MkdirTemp("", "vault-api-attached")
		Expect(err).NotTo(HaveOccurred())
		for _, dir := range []string{"T", "G", "P"} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o750)).To(Succeed())
		}
		cfg := vaultapi.Config{
			VaultPath: root, VaultName: "v", TasksDir: "T", GoalsDir: "G", TopicsDir: "P",
		}
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir, storageConfig.GoalsDir, storageConfig.TopicsDir = "T", "G", "P"
		hub = stream.NewHub(16)
		index := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		index.SetChangeSink(hub)
		state, err := vaultapi.ScanPageState(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		extra = attachedVault{
			index: index,
			store: storage.NewPageStorage(storageConfig),
			cfg:   cfg,
			state: state,
		}
		Expect(index.Build(ctx, extra.store)).To(Succeed())
		app = &application{
			AttachedPollInterval: libtime.Duration(20 * time.Millisecond),
			RefreshInterval:      libtime.Duration(time.Hour),
		}
	})

	AfterEach(func() {
		cancel()
		_ = os.RemoveAll(root)
	})

	It("applies a new page incrementally and publishes its row", func() {
		_, ch, unsubscribe, truncated := hub.Subscribe(hub.CurrentSeq())
		defer unsubscribe()
		Expect(truncated).To(BeFalse())

		go func() { _ = app.attachedRefresh(extra)(ctx) }()

		Expect(os.WriteFile(
			filepath.Join(root, "T", "new.md"),
			[]byte("---\ntitle: New\nstatus: next\nphase: todo\n---\n\nBody\n"),
			0o600,
		)).To(Succeed())

		var ev stream.Event
		Eventually(ch, 2*time.Second).Should(Receive(&ev))
		Expect(ev.Vault).To(Equal("v"))
		Expect(ev.Kind).To(Equal("task"))
		Expect(ev.Deleted).To(BeFalse())

		items, _, _ := extra.index.QueryTasks(ctx, vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(1))
	})

	It("removes a deleted page and publishes the delete", func() {
		path := filepath.Join(root, "T", "gone.md")
		Expect(os.WriteFile(
			path,
			[]byte("---\ntitle: Gone\nstatus: next\nphase: todo\n---\n\nBody\n"),
			0o600,
		)).To(Succeed())

		_, ch, unsubscribe, _ := hub.Subscribe(hub.CurrentSeq())
		defer unsubscribe()
		go func() { _ = app.attachedRefresh(extra)(ctx) }()

		// First tick upserts the page.
		var created stream.Event
		Eventually(ch, 2*time.Second).Should(Receive(&created))
		Expect(created.Deleted).To(BeFalse())

		Expect(os.Remove(path)).To(Succeed())

		var deleted stream.Event
		Eventually(ch, 2*time.Second).Should(Receive(&deleted))
		Expect(deleted.Deleted).To(BeTrue())

		items, _, _ := extra.index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(items).To(BeEmpty())
	})

	// The page walk is one stat per page — 15.6k of them on a full `25 Tasks`
	// dir — so it runs on its own, longer cadence while the diff-and-apply stays
	// on the poll interval. A page written inside the scan interval is therefore
	// not applied until it elapses; that freshness bound is the trade for the CPU.
	It("does not walk the pages on every tick when a scan interval is set", func() {
		app.AttachedScanInterval = libtime.Duration(time.Hour)

		_, ch, unsubscribe, _ := hub.Subscribe(hub.CurrentSeq())
		defer unsubscribe()
		go func() { _ = app.attachedRefresh(extra)(ctx) }()

		Expect(os.WriteFile(
			filepath.Join(root, "T", "late.md"),
			[]byte("---\ntitle: Late\nstatus: next\nphase: todo\n---\n\nBody\n"),
			0o600,
		)).To(Succeed())

		Consistently(ch, 300*time.Millisecond).ShouldNot(Receive())

		items, _, _ := extra.index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(items).To(BeEmpty())
	})
})

var _ = Describe("attachedTick", func() {
	var (
		root  string
		cfg   vaultapi.Config
		index *vaultapi.Index
		store storage.PageStorage
		state vaultapi.PageState
	)

	BeforeEach(func() {
		var err error
		root, err = os.MkdirTemp("", "vault-api-scan")
		Expect(err).NotTo(HaveOccurred())
		for _, dir := range []string{"T", "G", "P"} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o750)).To(Succeed())
		}
		cfg = vaultapi.Config{
			VaultPath: root,
			VaultName: "denied",
			TasksDir:  "T",
			GoalsDir:  "G",
			TopicsDir: "P",
		}
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir, storageConfig.GoalsDir, storageConfig.TopicsDir = "T", "G", "P"
		store = storage.NewPageStorage(storageConfig)
		index = vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		state, err = vaultapi.ScanPageState(context.Background(), cfg)
		Expect(err).NotTo(HaveOccurred())
		// Build first so Built() is true: without it the vault reads unavailable for
		// a reason unrelated to the permission flag, and the test would pass on the
		// pre-fix code.
		Expect(index.Build(context.Background(), store)).To(Succeed())
	})

	AfterEach(func() {
		_ = os.Chmod(root, 0o750)
		_ = os.RemoveAll(root)
	})

	It("marks the vault unavailable when the scan is denied permission", func() {
		if os.Geteuid() == 0 {
			Skip("root ignores directory permission bits")
		}
		primary := vaultapi.NewIndex(
			vaultapi.Config{VaultPath: GinkgoT().TempDir(), VaultName: "primary"},
			vaultapi.NewNoopMetrics(),
		)
		primary.Attach(index)
		Expect(index.Built()).To(BeTrue())
		Expect(primary.Readiness().UnavailableVaults).To(BeEmpty())

		Expect(os.Chmod(root, 0o000)).To(Succeed())

		app := &application{}
		unavailable := false
		cursor := attachedScanCursor{lastFull: time.Now(), lastWalk: time.Now()}
		app.attachedTick(
			context.Background(),
			attachedVault{index: index, store: store, cfg: cfg, state: state},
			state,
			&unavailable,
			&cursor,
		)

		Expect(primary.Readiness().UnavailableVaults).To(ConsistOf("denied"))
	})

	It("clears the unavailable state when the scan succeeds again", func() {
		primary := vaultapi.NewIndex(
			vaultapi.Config{VaultPath: GinkgoT().TempDir(), VaultName: "primary"},
			vaultapi.NewNoopMetrics(),
		)
		primary.Attach(index)
		Expect(index.Built()).To(BeTrue())

		Expect(index.SetScanUnavailable(true)).To(BeTrue())
		Expect(primary.Readiness().UnavailableVaults).To(ConsistOf("denied"))

		Expect(index.SetScanUnavailable(false)).To(BeTrue())
		Expect(primary.Readiness().UnavailableVaults).To(BeEmpty())
	})
})

var _ = Describe("attachedTick incremental scan", func() {
	var (
		ctx   context.Context
		root  string
		cfg   vaultapi.Config
		index *vaultapi.Index
		store storage.PageStorage
		state vaultapi.PageState
		app   *application
	)

	writeTask := func(name, status string) {
		Expect(os.WriteFile(
			filepath.Join(root, "T", name+".md"),
			[]byte("---\ntitle: "+name+"\nstatus: "+status+"\nphase: todo\n---\n\nBody\n"),
			0o600,
		)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		root, err = os.MkdirTemp("", "vault-api-attached-incremental")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = os.RemoveAll(root) })
		for _, dir := range []string{"T", "G", "P"} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o750)).To(Succeed())
		}
		writeTask("One", "next")
		git := func(args ...string) {
			cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
			cmd.Env = append(os.Environ(),
				"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
				"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid",
			)
			out, err := cmd.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(out))
		}
		git("init", "-q")
		git("add", "-A")
		git("commit", "-qm", "base")

		cfg = vaultapi.Config{
			VaultPath: root, VaultName: "v",
			TasksDir: "T", GoalsDir: "G", TopicsDir: "P",
		}
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir, storageConfig.GoalsDir, storageConfig.TopicsDir = "T", "G", "P"
		store = storage.NewPageStorage(storageConfig)
		index = vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		state, err = vaultapi.ScanPageState(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(index.Build(ctx, store)).To(Succeed())
		Expect(index.IndexedHead()).NotTo(BeEmpty())
		app = &application{}
	})

	It("applies working-tree edits, new pages and deletes without a full walk", func() {
		writeTask("One", "completed")
		writeTask("Two", "next")
		Expect(index.SetScanUnavailable(true)).To(BeTrue())
		unavailable := false
		cursor := attachedScanCursor{lastFull: time.Now(), lastWalk: time.Now()}
		savedWalk := cursor.lastWalk

		next := app.attachedTick(
			ctx,
			attachedVault{index: index, store: store, cfg: cfg, state: state},
			state,
			&unavailable,
			&cursor,
		)
		// The full walk was not due, so the changed-set path ran and left the
		// walk timestamp untouched.
		Expect(cursor.lastWalk).To(BeTemporally("==", savedWalk))
		Expect(index.ScanUnavailable()).To(BeFalse())
		Expect(next).To(HaveKey("T/Two.md"))

		items, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(2))
		for _, item := range items {
			if item.Title == "One" {
				Expect(item.Status).To(Equal("completed"))
			}
		}

		Expect(os.Remove(filepath.Join(root, "T", "One.md"))).To(Succeed())
		// The worktree diff runs on its own cadence, so make it due for this tick.
		cursor.lastWorktreeDiff = time.Time{}
		next = app.attachedTick(
			ctx,
			attachedVault{index: index, store: store, cfg: cfg, state: next},
			next,
			&unavailable,
			&cursor,
		)
		Expect(cursor.lastWalk).To(BeTemporally("==", savedWalk))
		Expect(next).NotTo(HaveKey("T/One.md"))
		items, _, _ = index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(1))
		Expect(items[0].Title).To(Equal("Two"))
	})

	It("walks the page dirs when the backstop interval is due", func() {
		writeTask("One", "completed")
		unavailable := false
		cursor := attachedScanCursor{
			lastFull: time.Now(),
			lastWalk: time.Now().Add(-2 * attachedPageStateBackstopInterval),
		}
		savedWalk := cursor.lastWalk

		next := app.attachedTick(
			ctx,
			attachedVault{index: index, store: store, cfg: cfg, state: state},
			state,
			&unavailable,
			&cursor,
		)
		Expect(cursor.lastWalk).To(BeTemporally(">", savedWalk))
		Expect(next).To(HaveKey("T/One.md"))
		items, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(1))
		Expect(items[0].Status).To(Equal("completed"))
	})

	It("falls back to the full walk when git fails", func() {
		Expect(os.Rename(
			filepath.Join(root, ".git"),
			filepath.Join(root, ".git-off"),
		)).To(Succeed())
		writeTask("One", "completed")
		unavailable := false
		cursor := attachedScanCursor{lastFull: time.Now(), lastWalk: time.Now()}
		savedWalk := cursor.lastWalk

		app.attachedTick(
			ctx,
			attachedVault{index: index, store: store, cfg: cfg, state: state},
			state,
			&unavailable,
			&cursor,
		)
		Expect(cursor.lastWalk).To(BeTemporally(">", savedWalk))
		items, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(1))
		Expect(items[0].Status).To(Equal("completed"))
	})

	It("uses a tree-to-tree diff when HEAD moved and the worktree diff is not due", func() {
		git := func(args ...string) {
			cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
			cmd.Env = append(os.Environ(),
				"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
				"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid",
			)
			out, err := cmd.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(out))
		}
		base := vaultapi.ResolveHead(root)
		Expect(base).NotTo(BeEmpty())
		writeTask("One", "completed")
		git("add", "-A")
		git("commit", "-qm", "complete one")
		head := vaultapi.ResolveHead(root)
		Expect(head).NotTo(Equal(base))

		unavailable := false
		cursor := attachedScanCursor{
			lastFull:         time.Now(),
			lastWalk:         time.Now(),
			lastWorktreeDiff: time.Now(),
			lastHead:         base,
		}
		savedWalk := cursor.lastWalk

		next := app.attachedTick(
			ctx,
			attachedVault{index: index, store: store, cfg: cfg, state: state},
			state,
			&unavailable,
			&cursor,
		)
		Expect(cursor.lastHead).To(Equal(head))
		Expect(cursor.lastWalk).To(BeTemporally("==", savedWalk))
		Expect(next).To(HaveKey("T/One.md"))
		Expect(next["T/One.md"]).NotTo(Equal(state["T/One.md"]))
		items, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(1))
		Expect(items[0].Status).To(Equal("completed"))
	})

	It("defers an uncommitted edit until the worktree-diff cadence is due", func() {
		head := vaultapi.ResolveHead(root)
		Expect(head).NotTo(BeEmpty())
		writeTask("One", "completed")

		unavailable := false
		cursor := attachedScanCursor{
			lastFull:         time.Now(),
			lastWalk:         time.Now(),
			lastWorktreeDiff: time.Now(),
			lastHead:         head,
		}

		next := app.attachedTick(
			ctx,
			attachedVault{index: index, store: store, cfg: cfg, state: state},
			state,
			&unavailable,
			&cursor,
		)
		Expect(next).To(Equal(state))
		items, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(1))
		Expect(items[0].Status).To(Equal("next"))

		cursor.lastWorktreeDiff = time.Now().Add(-2 * attachedWorktreeDiffInterval)
		next = app.attachedTick(
			ctx,
			attachedVault{index: index, store: store, cfg: cfg, state: next},
			next,
			&unavailable,
			&cursor,
		)
		Expect(next).To(HaveKey("T/One.md"))
		items, _, _ = index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(1))
		Expect(items[0].Status).To(Equal("completed"))
	})
})

var _ = Describe("skipIdleTick", func() {
	It("skips only when the working tree is idle and every cadence is fresh", func() {
		ctx := context.Background()
		root := GinkgoT().TempDir()
		for _, dir := range []string{"T", "G", "P"} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o750)).To(Succeed())
		}
		cfg := vaultapi.Config{
			VaultPath: root, VaultName: "v", TasksDir: "T", GoalsDir: "G", TopicsDir: "P",
		}
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir, storageConfig.GoalsDir, storageConfig.TopicsDir = "T", "G", "P"
		store := storage.NewPageStorage(storageConfig)
		index := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(index.Build(ctx, store)).To(Succeed())
		app := &application{}
		extra := attachedVault{index: index, store: store, cfg: cfg}
		cursor := attachedScanCursor{
			lastFull:         time.Now(),
			lastWalk:         time.Now(),
			lastWorktreeDiff: time.Now(),
			lastHead:         "01234567",
		}

		// No git repository exists here: a skipped tick must not shell out to git.
		Expect(skipIdle(app, extra, "01234567", &cursor)).To(BeTrue())
		Expect(skipIdle(app, extra, "", &cursor)).To(BeFalse())
		// A HEAD move is never skipped on a fingerprint: the tick proceeds to the
		// tree-to-tree diff that decides what the commit changed.
		Expect(skipIdle(app, extra, "89abcdef", &cursor)).To(BeFalse())

		cursor.lastWorktreeDiff = time.Time{}
		Expect(skipIdle(app, extra, "01234567", &cursor)).To(BeFalse())

		cursor.lastWorktreeDiff = time.Now()
		cursor.lastWalk = time.Now().Add(-attachedPageStateBackstopInterval)
		Expect(skipIdle(app, extra, "01234567", &cursor)).To(BeFalse())

		cursor.lastWalk = time.Now()
		cursor.lastFull = time.Now().Add(-attachedFullRebuildInterval)
		Expect(skipIdle(app, extra, "01234567", &cursor)).To(BeFalse())
	})

	It(
		"skips without walking the fingerprint when HEAD has not moved, and returns it after a HEAD move",
		func() {
			ctx := context.Background()
			root := GinkgoT().TempDir()
			for _, dir := range []string{"T", "G", "P"} {
				Expect(os.MkdirAll(filepath.Join(root, dir), 0o750)).To(Succeed())
			}
			Expect(
				os.WriteFile(filepath.Join(root, "T", "A.md"), []byte("one"), 0o600),
			).To(Succeed())
			cfg := vaultapi.Config{
				VaultPath: root, VaultName: "v", TasksDir: "T", GoalsDir: "G", TopicsDir: "P",
			}
			storageConfig := storage.DefaultConfig()
			storageConfig.TasksDir, storageConfig.GoalsDir, storageConfig.TopicsDir = "T", "G", "P"
			store := storage.NewPageStorage(storageConfig)
			index := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
			Expect(index.Build(ctx, store)).To(Succeed())
			app := &application{}
			extra := attachedVault{index: index, store: store, cfg: cfg}
			cursor := attachedScanCursor{
				lastFull:         time.Now(),
				lastWalk:         time.Now(),
				lastWorktreeDiff: time.Now(),
				lastHead:         "01234567",
			}

			// HEAD unchanged and every cadence fresh: the tick skips without walking
			// the page directories.
			Expect(app.skipIdleTick(extra, "01234567", &cursor)).To(BeTrue())

			// A HEAD move never skips on a fingerprint: the tick proceeds to the
			// tree-to-tree diff that decides what the commit changed.
			Expect(app.skipIdleTick(extra, "89abcdef", &cursor)).To(BeFalse())
			Expect(cursor.lastHead).To(Equal("01234567"))

			Expect(app.skipIdleTick(extra, "", &cursor)).To(BeFalse())

			cursor.lastWorktreeDiff = time.Time{}
			Expect(app.skipIdleTick(extra, "01234567", &cursor)).To(BeFalse())
			cursor.lastWorktreeDiff = time.Now()

			// The tick that applies the tree diff advances the cursor to the new head
			// (scanTreeDiff); the next tick with that head then skips.
			cursor.lastHead = "89abcdef"
			Expect(app.skipIdleTick(extra, "89abcdef", &cursor)).To(BeTrue())
		},
	)

	It("applies an in-place edit that leaves the page directory mtime unchanged", func() {
		ctx := context.Background()
		root := GinkgoT().TempDir()
		for _, dir := range []string{"T", "G", "P"} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o750)).To(Succeed())
		}
		git := func(args ...string) {
			cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
			cmd.Env = append(os.Environ(),
				"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
				"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
			)
			out, err := cmd.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(out))
		}
		git("init", "-q")
		write := func(status string) {
			Expect(os.WriteFile(
				filepath.Join(root, "T", "A.md"),
				[]byte("---\ntitle: A\nstatus: "+status+"\nphase: execution\n---\n"),
				0o600,
			)).To(Succeed())
		}
		write("next")
		git("add", "-A")
		git("commit", "-q", "-m", "base")
		cfg := vaultapi.Config{
			VaultPath: root, VaultName: "v", TasksDir: "T", GoalsDir: "G", TopicsDir: "P",
		}
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir, storageConfig.GoalsDir, storageConfig.TopicsDir = "T", "G", "P"
		store := storage.NewPageStorage(storageConfig)
		index := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(index.Build(ctx, store)).To(Succeed())
		_, _, err := index.RefreshChangedNoFingerprint(ctx, store)
		Expect(err).NotTo(HaveOccurred())

		state, err := vaultapi.ScanPageState(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		dirBefore, err := os.Stat(filepath.Join(root, "T"))
		Expect(err).NotTo(HaveOccurred())
		write("completed")
		dirAfter, err := os.Stat(filepath.Join(root, "T"))
		Expect(err).NotTo(HaveOccurred())
		// The edit is in place: the page directory's mtime did not move, so a
		// directory-mtime skip would never see it.
		Expect(dirAfter.ModTime()).To(Equal(dirBefore.ModTime()))

		app := &application{}
		extra := attachedVault{index: index, store: store, cfg: cfg}
		unavail := false
		head := vaultapi.ResolveHead(root)
		cursor := attachedScanCursor{
			lastFull:         time.Now(),
			lastWalk:         time.Now(),
			lastWorktreeDiff: time.Now(),
			lastHead:         head,
		}
		// HEAD unchanged and the worktree diff not due: the edit is deferred to the
		// worktree-diff cadence, exactly as before the fingerprint walk was removed.
		next := app.attachedTick(ctx, extra, state, &unavail, &cursor)
		Expect(next).NotTo(BeNil())
		items, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(1))
		Expect(items[0].Status).To(Equal("next"))

		cursor.lastWorktreeDiff = time.Time{}
		next = app.attachedTick(ctx, extra, state, &unavail, &cursor)
		Expect(next).NotTo(BeNil())
		items, _, _ = index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(1))
		Expect(items[0].Status).To(Equal("completed"))
	})

	It("applies a committed in-place edit on the next HEAD-move tick", func() {
		ctx := context.Background()
		root := GinkgoT().TempDir()
		for _, dir := range []string{"T", "G", "P"} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o750)).To(Succeed())
		}
		git := func(args ...string) {
			cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
			cmd.Env = append(os.Environ(),
				"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
				"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
			)
			out, err := cmd.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(out))
		}
		git("init", "-q")
		write := func(status string) {
			Expect(os.WriteFile(
				filepath.Join(root, "T", "A.md"),
				[]byte("---\ntitle: A\nstatus: "+status+"\nphase: execution\n---\n"),
				0o600,
			)).To(Succeed())
		}
		write("next")
		git("add", "-A")
		git("commit", "-q", "-m", "base")
		cfg := vaultapi.Config{
			VaultPath: root, VaultName: "v", TasksDir: "T", GoalsDir: "G", TopicsDir: "P",
		}
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir, storageConfig.GoalsDir, storageConfig.TopicsDir = "T", "G", "P"
		store := storage.NewPageStorage(storageConfig)
		index := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(index.Build(ctx, store)).To(Succeed())
		_, _, err := index.RefreshChangedNoFingerprint(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		base := vaultapi.ResolveHead(root)

		state, err := vaultapi.ScanPageState(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		dirBefore, err := os.Stat(filepath.Join(root, "T"))
		Expect(err).NotTo(HaveOccurred())
		write("completed")
		dirAfter, err := os.Stat(filepath.Join(root, "T"))
		Expect(err).NotTo(HaveOccurred())
		Expect(dirAfter.ModTime()).To(Equal(dirBefore.ModTime()))
		git("add", "-A")
		git("commit", "-q", "-m", "in-place edit")
		head := vaultapi.ResolveHead(root)
		Expect(head).NotTo(Equal(base))

		app := &application{}
		extra := attachedVault{index: index, store: store, cfg: cfg}
		unavail := false
		cursor := attachedScanCursor{
			lastFull:         time.Now(),
			lastWalk:         time.Now(),
			lastWorktreeDiff: time.Now(),
			lastHead:         base,
		}
		// HEAD moved: the tick is not skipped and the tree-to-tree diff applies the
		// committed in-place edit without a fingerprint walk.
		Expect(app.skipIdleTick(extra, head, &cursor)).To(BeFalse())
		next := app.attachedTick(ctx, extra, state, &unavail, &cursor)
		Expect(next).NotTo(BeNil())
		Expect(cursor.lastHead).To(Equal(head))
		// Readiness follows the head the tree diff applied: on a vault whose HEAD
		// moves every few seconds the tick never reaches the head==lastHead skip,
		// so the tree-diff path itself must advance it or /readiness stays lagging.
		Expect(index.Readiness().Head).To(Equal(head))
		Expect(index.Readiness().IndexLagging).To(BeFalse())
		items, _, _ := index.QueryTasks(context.Background(), vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(1))
		Expect(items[0].Status).To(Equal("completed"))
		Expect(app.skipIdleTick(extra, head, &cursor)).To(BeTrue())
	})

	It("retries the tree diff next tick when the deadline cuts it off", func() {
		ctx := context.Background()
		root := GinkgoT().TempDir()
		for _, dir := range []string{"T", "G", "P"} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o750)).To(Succeed())
		}
		git := func(args ...string) {
			cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
			cmd.Env = append(os.Environ(),
				"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
				"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
			)
			out, err := cmd.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(out))
		}
		git("init", "-q")
		write := func(status string) {
			Expect(os.WriteFile(
				filepath.Join(root, "T", "A.md"),
				[]byte("---\ntitle: A\nstatus: "+status+"\nphase: execution\n---\n"),
				0o600,
			)).To(Succeed())
		}
		write("next")
		git("add", "-A")
		git("commit", "-q", "-m", "base")
		cfg := vaultapi.Config{
			VaultPath: root, VaultName: "v", TasksDir: "T", GoalsDir: "G", TopicsDir: "P",
		}
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir, storageConfig.GoalsDir, storageConfig.TopicsDir = "T", "G", "P"
		store := storage.NewPageStorage(storageConfig)
		index := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(index.Build(ctx, store)).To(Succeed())
		_, _, err := index.RefreshChangedNoFingerprint(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		base := vaultapi.ResolveHead(root)
		state, err := vaultapi.ScanPageState(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		write("completed")
		git("add", "-A")
		git("commit", "-q", "-m", "edit")
		head := vaultapi.ResolveHead(root)
		Expect(head).NotTo(Equal(base))

		previous := refreshTickDeadline
		refreshTickDeadline = time.Nanosecond
		DeferCleanup(func() { refreshTickDeadline = previous })

		app := &application{}
		extra := attachedVault{index: index, store: store, cfg: cfg}
		unavail := false
		cursor := attachedScanCursor{
			lastFull:         time.Now(),
			lastWalk:         time.Now(),
			lastWorktreeDiff: time.Now(),
			lastHead:         base,
		}
		savedWalk := cursor.lastWalk
		next := app.attachedTick(ctx, extra, state, &unavail, &cursor)
		// The tree diff was cut off at the deadline: the tick keeps its state and
		// cursor.lastHead so the next tick retries the same diff, instead of
		// advancing the head or falling back to a full walk.
		Expect(next).To(Equal(state))
		Expect(cursor.lastHead).To(Equal(base))
		Expect(cursor.lastWalk).To(BeTemporally("==", savedWalk))
	})
})

var _ = Describe("attachedWarmAndRefresh", func() {
	It("warms the attached index before entering the refresh loop", func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		root := GinkgoT().TempDir()
		for _, dir := range []string{"T", "G", "P"} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o750)).To(Succeed())
		}
		Expect(os.WriteFile(
			filepath.Join(root, "T", "One.md"),
			[]byte("---\ntitle: One\nstatus: next\nphase: todo\n---\n\nBody\n"),
			0o600,
		)).To(Succeed())
		git := func(args ...string) {
			out, err := exec.Command("git", append([]string{"-C", root}, args...)...).
				CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(out))
		}
		git("init", "-q")
		git("config", "user.email", "test@local")
		git("config", "user.name", "test")
		git("add", "-A")
		git("commit", "-qm", "seed")

		cfg := vaultapi.Config{
			VaultPath: root, VaultName: "v", TasksDir: "T", GoalsDir: "G", TopicsDir: "P",
		}
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir, storageConfig.GoalsDir, storageConfig.TopicsDir = "T", "G", "P"
		index := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		extra := attachedVault{
			index:     index,
			store:     storage.NewPageStorage(storageConfig),
			cfg:       cfg,
			snapshots: vaultapi.NewFileIndexSnapshotStore(GinkgoT().TempDir(), "v"),
		}
		app := &application{
			AttachedPollInterval: libtime.Duration(20 * time.Millisecond),
			RefreshInterval:      libtime.Duration(time.Hour),
		}
		sem := make(chan struct{}, 1)
		done := make(chan error, 1)
		go func() { done <- app.attachedWarmAndRefresh(extra, "", sem, make(chan struct{}, 1))(ctx) }()

		Eventually(index.Built, 5*time.Second).Should(BeTrue())
		Eventually(index.IndexedHead, 5*time.Second).Should(Equal(vaultapi.ResolveHead(root)))
		Eventually(func() int { return len(sem) }, 5*time.Second).Should(Equal(0))
		cancel()
		Eventually(done, 5*time.Second).Should(Receive())
	})
})

var _ = Describe("rebuildOrVerify", func() {
	// The refresh tick runs its changed-set diff under refreshTickDeadline: a tick
	// that hits the deadline returns without the full-build fallback, so a loaded
	// host's slow git diff cannot block the loop or trigger a rebuild.
	It("returns without a rebuild when the tick deadline is exceeded", func() {
		ctx := context.Background()
		root := GinkgoT().TempDir()
		for _, dir := range []string{"T", "G", "P"} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o750)).To(Succeed())
		}
		Expect(os.WriteFile(
			filepath.Join(root, "T", "A.md"),
			[]byte("---\ntitle: A\nstatus: next\nphase: todo\n---\n"),
			0o600,
		)).To(Succeed())
		git := func(args ...string) {
			cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
			cmd.Env = append(os.Environ(),
				"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
				"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid",
			)
			out, err := cmd.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(out))
		}
		git("init", "-q")
		git("add", "-A")
		git("commit", "-q", "-m", "base")
		cfg := vaultapi.Config{
			VaultPath: root, VaultName: "v", TasksDir: "T", GoalsDir: "G", TopicsDir: "P",
		}
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir, storageConfig.GoalsDir, storageConfig.TopicsDir = "T", "G", "P"
		store := storage.NewPageStorage(storageConfig)
		index := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(index.Build(ctx, store)).To(Succeed())
		_, _, err := index.RefreshChangedNoFingerprint(ctx, store)
		Expect(err).NotTo(HaveOccurred())

		previous := refreshTickDeadline
		refreshTickDeadline = time.Nanosecond
		DeferCleanup(func() { refreshTickDeadline = previous })

		lastRebuild := time.Now().Add(-time.Hour)
		lastDiff := time.Time{}
		rebuildOrVerify(ctx, index, store, &lastRebuild, &lastDiff, 0)

		Expect(lastDiff).NotTo(BeZero())
		Expect(lastRebuild).To(BeTemporally("~", time.Now().Add(-time.Hour), time.Second))
	})
})

var _ = Describe("refreshLinks", func() {
	It("shows a changed, added and deleted page within the refresh window", func() {
		ctx, cancel := context.WithCancel(context.Background())
		root := GinkgoT().TempDir()
		write := func(rel, body string) {
			full := filepath.Join(root, filepath.FromSlash(rel))
			Expect(os.MkdirAll(filepath.Dir(full), 0o700)).To(Succeed())
			Expect(os.WriteFile(full, []byte(body), 0o600)).To(Succeed())
		}
		git := func(args ...string) {
			cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
			cmd.Env = append(os.Environ(),
				"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.invalid",
				"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.invalid",
			)
			out, err := cmd.CombinedOutput()
			ExpectWithOffset(1, err).NotTo(HaveOccurred(), string(out))
		}
		write("24 Goals/Target Goal.md", "---\npage_type: goal\n---\n\nGoal body.\n")
		write("25 Tasks/Linker.md", "---\npage_type: task\n---\n\nSee [[Target Goal]].\n")
		git("init", "-q")
		git("add", "-A")
		git("commit", "-q", "-m", "base")

		index := vaultapi.NewLinkIndex(vaultapi.Config{
			VaultPath: root, VaultName: "fixture",
		})
		links := vaultapi.NewLinkRegistry(index)
		app := &application{
			RefreshInterval:     libtime.Duration(50 * time.Millisecond),
			LinkRefreshInterval: libtime.Duration(0),
		}
		done := make(chan error, 1)
		go func() { done <- app.refreshLinks(links)(ctx) }()
		DeferCleanup(func() {
			cancel()
			Eventually(done, 5*time.Second).Should(Receive())
		})

		backlinks := func() []string {
			refs, err := index.Backlinks(ctx, "24 Goals/Target Goal.md")
			if err != nil {
				return nil
			}
			out := make([]string, 0, len(refs))
			for _, ref := range refs {
				out = append(out, ref.Path)
			}
			return out
		}

		// The loop itself builds the index on its first pass.
		Eventually(backlinks, 30*time.Second, 20*time.Millisecond).
			Should(ConsistOf("25 Tasks/Linker.md"))

		// Changed page: its link is dropped within the refresh window.
		write("25 Tasks/Linker.md", "---\npage_type: task\n---\n\nNo links.\n")
		Eventually(backlinks, 30*time.Second, 20*time.Millisecond).Should(BeEmpty())

		// Added page: its backlink appears within the refresh window.
		write("25 Tasks/Added.md", "---\npage_type: task\n---\n\nSee [[Target Goal]].\n")
		Eventually(backlinks, 30*time.Second, 20*time.Millisecond).
			Should(ConsistOf("25 Tasks/Added.md"))

		// Deleted page: its backlink disappears within the refresh window.
		Expect(os.Remove(filepath.Join(root, "25 Tasks", "Added.md"))).To(Succeed())
		Eventually(backlinks, 30*time.Second, 20*time.Millisecond).Should(BeEmpty())
	})
})

// skipIdle calls skipIdleTick for the specs.
func skipIdle(
	app *application,
	extra attachedVault,
	head string,
	cursor *attachedScanCursor,
) bool {
	return app.skipIdleTick(extra, head, cursor)
}
