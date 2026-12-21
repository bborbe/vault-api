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

		items, _, _ := extra.index.QueryTasks(vaultapi.TaskFilter{})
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

		items, _, _ := extra.index.QueryTasks(vaultapi.TaskFilter{})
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

		items, _, _ := extra.index.QueryTasks(vaultapi.TaskFilter{})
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
			vaultapi.Fingerprint{},
			false,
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
			vaultapi.Fingerprint{},
			false,
		)
		// The full walk was not due, so the changed-set path ran and left the
		// walk timestamp untouched.
		Expect(cursor.lastWalk).To(BeTemporally("==", savedWalk))
		Expect(index.ScanUnavailable()).To(BeFalse())
		Expect(next).To(HaveKey("T/Two.md"))

		items, _, _ := index.QueryTasks(vaultapi.TaskFilter{})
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
			vaultapi.Fingerprint{},
			false,
		)
		Expect(cursor.lastWalk).To(BeTemporally("==", savedWalk))
		Expect(next).NotTo(HaveKey("T/One.md"))
		items, _, _ = index.QueryTasks(vaultapi.TaskFilter{})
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
			vaultapi.Fingerprint{},
			false,
		)
		Expect(cursor.lastWalk).To(BeTemporally(">", savedWalk))
		Expect(next).To(HaveKey("T/One.md"))
		items, _, _ := index.QueryTasks(vaultapi.TaskFilter{})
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
			vaultapi.Fingerprint{},
			false,
		)
		Expect(cursor.lastWalk).To(BeTemporally(">", savedWalk))
		items, _, _ := index.QueryTasks(vaultapi.TaskFilter{})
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
			vaultapi.Fingerprint{},
			false,
		)
		Expect(cursor.lastHead).To(Equal(head))
		Expect(cursor.lastWalk).To(BeTemporally("==", savedWalk))
		Expect(next).To(HaveKey("T/One.md"))
		Expect(next["T/One.md"]).NotTo(Equal(state["T/One.md"]))
		items, _, _ := index.QueryTasks(vaultapi.TaskFilter{})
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
			vaultapi.Fingerprint{},
			false,
		)
		Expect(next).To(Equal(state))
		items, _, _ := index.QueryTasks(vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(1))
		Expect(items[0].Status).To(Equal("next"))

		cursor.lastWorktreeDiff = time.Now().Add(-2 * attachedWorktreeDiffInterval)
		next = app.attachedTick(
			ctx,
			attachedVault{index: index, store: store, cfg: cfg, state: next},
			next,
			&unavailable,
			&cursor,
			vaultapi.Fingerprint{},
			false,
		)
		Expect(next).To(HaveKey("T/One.md"))
		items, _, _ = index.QueryTasks(vaultapi.TaskFilter{})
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
		// The skip is keyed on the working-tree fingerprint, not on HEAD.
		index.RememberFingerprint(vaultapi.PageFingerprint(ctx, cfg))
		app := &application{}
		extra := attachedVault{index: index, store: store, cfg: cfg}
		cursor := attachedScanCursor{
			lastFull:         time.Now(),
			lastWalk:         time.Now(),
			lastWorktreeDiff: time.Now(),
			lastHead:         "01234567",
		}

		// No git repository exists here: a skipped tick must not shell out to git.
		Expect(skipIdle(ctx, app, extra, "01234567", &cursor)).To(BeTrue())
		Expect(skipIdle(ctx, app, extra, "", &cursor)).To(BeFalse())
		// A HEAD move alone no longer defeats the skip: the fingerprint is what
		// decides, so the same idle tree skips under a new HEAD too.
		Expect(skipIdle(ctx, app, extra, "89abcdef", &cursor)).To(BeTrue())

		cursor.lastWorktreeDiff = time.Time{}
		Expect(skipIdle(ctx, app, extra, "01234567", &cursor)).To(BeFalse())

		cursor.lastWorktreeDiff = time.Now()
		cursor.lastWalk = time.Now().Add(-attachedPageStateBackstopInterval)
		Expect(skipIdle(ctx, app, extra, "01234567", &cursor)).To(BeFalse())

		cursor.lastWalk = time.Now()
		cursor.lastFull = time.Now().Add(-attachedFullRebuildInterval)
		Expect(skipIdle(ctx, app, extra, "01234567", &cursor)).To(BeFalse())
	})

	It("skips without walking the fingerprint when HEAD has not moved, and returns it after a HEAD move", func() {
		ctx := context.Background()
		root := GinkgoT().TempDir()
		for _, dir := range []string{"T", "G", "P"} {
			Expect(os.MkdirAll(filepath.Join(root, dir), 0o750)).To(Succeed())
		}
		Expect(os.WriteFile(filepath.Join(root, "T", "A.md"), []byte("one"), 0o600)).To(Succeed())
		cfg := vaultapi.Config{
			VaultPath: root, VaultName: "v", TasksDir: "T", GoalsDir: "G", TopicsDir: "P",
		}
		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir, storageConfig.GoalsDir, storageConfig.TopicsDir = "T", "G", "P"
		store := storage.NewPageStorage(storageConfig)
		index := vaultapi.NewIndex(cfg, vaultapi.NewNoopMetrics())
		Expect(index.Build(ctx, store)).To(Succeed())
		recorded := vaultapi.PageFingerprint(ctx, cfg)
		index.RememberFingerprint(recorded)
		app := &application{}
		extra := attachedVault{index: index, store: store, cfg: cfg}
		cursor := attachedScanCursor{
			lastFull:         time.Now(),
			lastWalk:         time.Now(),
			lastWorktreeDiff: time.Now(),
			lastHead:         "01234567",
		}

		// HEAD unchanged and every cadence fresh: the tick skips without walking
		// the page directories and returns no fingerprint.
		skip, fp, fpSet := app.skipIdleTick(ctx, extra, "01234567", &cursor)
		Expect(skip).To(BeTrue())
		Expect(fpSet).To(BeFalse())
		Expect(fp).To(Equal(vaultapi.Fingerprint{}))

		// HEAD moved: the fingerprint is walked to tell whether the commit
		// changed anything, and is returned for attachedTick to reuse.
		skip, fp, fpSet = app.skipIdleTick(ctx, extra, "89abcdef", &cursor)
		Expect(skip).To(BeTrue())
		Expect(fpSet).To(BeTrue())
		Expect(fp).To(Equal(recorded))
		// The skip advanced the cursor to the head it verified, so the next tick
		// with the same head skips without walking the page directories again.
		Expect(cursor.lastHead).To(Equal("89abcdef"))
		skip, fp, fpSet = app.skipIdleTick(ctx, extra, "89abcdef", &cursor)
		Expect(skip).To(BeTrue())
		Expect(fpSet).To(BeFalse())
		Expect(fp).To(Equal(vaultapi.Fingerprint{}))

		// Early return before the idle check: no fingerprint, fpSet false.
		skip, fp, fpSet = app.skipIdleTick(ctx, extra, "", &cursor)
		Expect(skip).To(BeFalse())
		Expect(fpSet).To(BeFalse())
		Expect(fp).To(Equal(vaultapi.Fingerprint{}))

		cursor.lastWorktreeDiff = time.Time{}
		skip, _, fpSet = app.skipIdleTick(ctx, extra, "01234567", &cursor)
		Expect(skip).To(BeFalse())
		Expect(fpSet).To(BeFalse())
		cursor.lastWorktreeDiff = time.Now()

		// Not idle after a HEAD move to a new commit: the tick does not skip but
		// still returns the fresh fingerprint for attachedTick to reuse.
		Expect(os.WriteFile(filepath.Join(root, "T", "B.md"), []byte("two"), 0o600)).To(Succeed())
		skip, fp, fpSet = app.skipIdleTick(ctx, extra, "fedcba98", &cursor)
		Expect(skip).To(BeFalse())
		Expect(fpSet).To(BeTrue())
		Expect(fp).To(Equal(vaultapi.PageFingerprint(ctx, cfg)))
		Expect(fp).NotTo(Equal(recorded))

		// The tick that applies that head's tree diff advances the cursor to it
		// (scanTreeDiff); an uncommitted working-tree change with HEAD unchanged
		// then skips without a walk: scanIncremental leaves the state unchanged
		// while HEAD is unchanged and the worktree diff is not due, so the 60 s
		// worktree diff applies it.
		cursor.lastHead = "fedcba98"
		skip, fp, fpSet = app.skipIdleTick(ctx, extra, "fedcba98", &cursor)
		Expect(skip).To(BeTrue())
		Expect(fpSet).To(BeFalse())
		Expect(fp).To(Equal(vaultapi.Fingerprint{}))
	})

	// The attached loop applies a page change incrementally (ApplyPageChange),
	// which never goes through RefreshChanged — that runs only on the 10-minute
	// backstop. Without recording the fingerprint on the incremental path, Idle()
	// would stay false until the backstop and the skip would never fire again.
	It("records the fingerprint after an incremental attached tick so the skip fires again", func() {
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
		_, _, err := index.RefreshChanged(ctx, store)
		Expect(err).NotTo(HaveOccurred())
		Expect(index.Idle(ctx)).To(BeTrue())

		state, err := vaultapi.ScanPageState(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		write("completed")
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
		// No-op incremental tick: HEAD unchanged and the worktree diff is not due,
		// so the uncommitted edit is not read. The tick must not record the
		// pre-scan fingerprint — Idle() must stay false against the unseen edit.
		next := app.attachedTick(ctx, extra, state, &unavail, &cursor, vaultapi.Fingerprint{}, false)
		Expect(next).NotTo(BeNil())
		Expect(index.Idle(ctx)).To(BeFalse())
		items, _, _ := index.QueryTasks(vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(1))
		Expect(items[0].Status).To(Equal("next"))

		// A worktree-due tick reads the working tree, applies the edit, and only
		// then records the fingerprint. It records the fingerprint the caller
		// supplied (skipIdleTick's), not one recomputed from the directory.
		cursor.lastWorktreeDiff = time.Time{}
		sentinel := vaultapi.Fingerprint{Count: 999}
		next = app.attachedTick(ctx, extra, state, &unavail, &cursor, sentinel, true)
		Expect(next).NotTo(BeNil())
		Expect(index.IdleWith(sentinel)).To(BeTrue())
		Expect(index.Idle(ctx)).To(BeFalse())
		items, _, _ = index.QueryTasks(vaultapi.TaskFilter{})
		Expect(items).To(HaveLen(1))
		Expect(items[0].Status).To(Equal("completed"))
		index.RememberFingerprint(vaultapi.PageFingerprint(ctx, cfg))

		git("add", "-A")
		git("commit", "-q", "-m", "page edit")
		cursor.lastWalk = time.Now()
		cursor.lastWorktreeDiff = time.Now()
		cursor.lastFull = time.Now()
		Expect(skipIdle(ctx, app, extra, head, &cursor)).To(BeTrue())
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
		go func() { done <- app.attachedWarmAndRefresh(extra, "", sem)(ctx) }()

		Eventually(index.Built, 5*time.Second).Should(BeTrue())
		Eventually(index.IndexedHead, 5*time.Second).Should(Equal(vaultapi.ResolveHead(root)))
		Eventually(func() int { return len(sem) }, 5*time.Second).Should(Equal(0))
		cancel()
		Eventually(done, 5*time.Second).Should(Receive())
	})
})

var _ = Describe("rebuildOrVerify", func() {
	// The refresh tick runs its fingerprint walk and diff under refreshTickDeadline:
	// a tick that hits the deadline returns without the full-build fallback, so a
	// loaded host's slow filesystem walk cannot block the loop or trigger a rebuild.
	It("returns without a rebuild when the tick deadline is exceeded", func() {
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
		index.RememberFingerprint(vaultapi.PageFingerprint(ctx, cfg))

		previous := refreshTickDeadline
		refreshTickDeadline = time.Nanosecond
		DeferCleanup(func() { refreshTickDeadline = previous })

		lastRebuild := time.Now().Add(-time.Hour)
		lastDiff := time.Time{}
		rebuildOrVerify(ctx, index, store, "01234567", &lastRebuild, &lastDiff, 0)

		Expect(lastDiff).NotTo(BeZero())
		Expect(lastRebuild).To(BeTemporally("~", time.Now().Add(-time.Hour), time.Second))
	})
})

// skipIdle adapts skipIdleTick's three-value result to the bool the specs
// assert on.
func skipIdle(
	ctx context.Context,
	app *application,
	extra attachedVault,
	head string,
	cursor *attachedScanCursor,
) bool {
	skip, _, _ := app.skipIdleTick(ctx, extra, head, cursor)
	return skip
}
