// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi_test

import (
	"context"
	"os"
	"path/filepath"

	"github.com/bborbe/vault-cli/pkg/storage"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

// runningPresenceIndex builds an index over one goals dir and one topics dir, so
// the presence bit can be asserted on both projections. The shared Index suite's
// config carries no TopicsDir, which disables topic projection entirely.
func runningPresenceIndex(vaultPath string) *vaultapi.Index {
	metrics := &testMetrics{reads: map[string]int64{}}
	return vaultapi.NewIndex(vaultapi.Config{
		VaultPath: vaultPath,
		VaultName: "test",
		TasksDir:  "25 Tasks",
		GoalsDir:  "24 Goals",
		TopicsDir: "23 Topics",
	}, metrics)
}

var _ = Describe("running presence bit", func() {
	var (
		ctx       context.Context
		vaultPath string
		goalsDir  string
		topicsDir string
		store     storage.PageStorage
		index     *vaultapi.Index
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		vaultPath, err = os.MkdirTemp("", "vault-api-running-presence")
		Expect(err).To(BeNil())
		goalsDir = filepath.Join(vaultPath, "24 Goals")
		topicsDir = filepath.Join(vaultPath, "23 Topics")
		// Build walks every configured dir, so the tasks dir must exist even
		// though this suite writes no task page.
		Expect(os.MkdirAll(filepath.Join(vaultPath, "25 Tasks"), 0o700)).To(Succeed())
		Expect(os.MkdirAll(goalsDir, 0o700)).To(Succeed())
		Expect(os.MkdirAll(topicsDir, 0o700)).To(Succeed())

		storageConfig := storage.DefaultConfig()
		storageConfig.TasksDir = "25 Tasks"
		storageConfig.GoalsDir = "24 Goals"
		store = storage.NewPageStorage(storageConfig)
		index = runningPresenceIndex(vaultPath)
	})

	AfterEach(func() {
		Expect(os.RemoveAll(vaultPath)).To(Succeed())
	})

	// SC1: an explicit `running: false` and an absent key must round-trip to
	// distinct values. GetBool alone collapses both to false, which is the defect
	// the presence bit removes.
	It("distinguishes an explicit running: false from an absent key on a goal", func() {
		writeFile(
			goalsDir,
			"Stopped Goal",
			"---\npage_type: goal\nstatus: in_progress\nrunning: false\n---\n\nBody\n",
		)
		writeFile(
			goalsDir,
			"Fresh Goal",
			"---\npage_type: goal\nstatus: in_progress\n---\n\nBody\n",
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		stopped, found, _ := index.GetGoal("Stopped Goal")
		Expect(found).To(BeTrue())
		Expect(stopped.Running).To(BeFalse())
		Expect(stopped.RunningSet).To(BeTrue())

		fresh, found, _ := index.GetGoal("Fresh Goal")
		Expect(found).To(BeTrue())
		Expect(fresh.Running).To(BeFalse())
		Expect(fresh.RunningSet).To(BeFalse())
	})

	It("distinguishes an explicit running: false from an absent key on a topic", func() {
		writeFile(
			topicsDir,
			"Stopped Topic",
			"---\npage_type: topic\nstatus: in_progress\nrunning: false\n---\n\nBody\n",
		)
		writeFile(
			topicsDir,
			"Fresh Topic",
			"---\npage_type: topic\nstatus: in_progress\n---\n\nBody\n",
		)
		Expect(index.Build(ctx, store)).To(Succeed())

		stopped, found := index.GetTopic("Stopped Topic")
		Expect(found).To(BeTrue())
		Expect(stopped.Running).To(BeFalse())
		Expect(stopped.RunningSet).To(BeTrue())

		fresh, found := index.GetTopic("Fresh Topic")
		Expect(found).To(BeTrue())
		Expect(fresh.Running).To(BeFalse())
		Expect(fresh.RunningSet).To(BeFalse())
	})
})
