// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"encoding/json"
	"reflect"
	"time"

	"github.com/bborbe/vault/pkg/domain"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

var _ = Describe("listCache task row encoder", func() {
	ptr := func(s string) *string { return &s }
	timePtr := func(t time.Time) *time.Time { return &t }
	zone := time.FixedZone("CET", 3600)
	at := time.Date(2026, 12, 24, 15, 4, 5, 123456789, zone)
	exportTime := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)

	fullItem := func() vaultapi.TaskItem {
		return vaultapi.TaskItem{
			ID:                     "106E7496",
			TaskIdentifierPrevious: "PREV-1",
			Title:                  "A title",
			Path:                   "25 Tasks/A.md",
			Status:                 "in_progress",
			Phase:                  "execution",
			TaskType:               "llm",
			ShortID:                "a1b2c3d4",
			Stage:                  "dev",
			Assignee:               "bborbe",
			Goals:                  []string{"goal-a", "goal-b"},
			Cluster:                ptr("nuke"),
			Flag:                   true,
			FlagYAML:               true,
			Running:                true,
			RunningSet:             true,
			ApprovedAt:             "2026-12-24T00:57:32+01:00",
			ApprovedBy:             "operator",
			CardID:                 "f83d6f47",
			Topics:                 []string{"topic-a"},
			ReapprovedAt:           "2026-12-24T01:00:00+01:00",
			ManagerAtApproval:      "manager",
			Repo:                   "/srv/vault-api",
			Vault:                  "private-personal",
			CurrentJob:             "job-1",
			PRState:                "open",
			UpdatedAt:              timePtr(at),
			DeferDate:              timePtr(exportTime),
			DeferDateRaw:           "2026-12-25",
			DeferDateInvalid:       true,
			CompletedDate:          ptr("2026-12-24"),
			BlockedBy:              []string{"task-a"},
			BlockedByScalar:        true,
			BlockedByRaw:           "task-a",
			Priority:               3,
			PrioritySet:            true,
			DueDate:                ptr("2026-12-25"),
			PlannedDate:            ptr("2026-12-24"),
			ClaudeSessionID:        ptr("4d0d3dc4"),
			ClaudeSessionHost:      "büro & <k8s>",
			Jira:                   ptr("BRO-1"),
			Mode:                   ptr("headless"),
			Role:                   ptr("agent"),
			Stopped:                true,
			StopDate:               timePtr(at),
			FlagSetBy:              "operator",
			FlagSetAt:              timePtr(at),
			OpenQuestions:          []domain.OpenQuestion{{Index: 1, Text: "Why?"}},
			PhaseRaw:               "execution",
			PhaseSet:               true,
			Degraded:               true,
			DegradedReason:         "lock",
			Cwd:                    ptr("/srv/vault-api"),
			ManagedBy:              ptr("manager"),
			Launcher:               ptr("cc-private"),
			GoalLoop:               true,
			Target:                 ptr("sun"),
			Shipping:               true,
			MetricsSessions:        []string{"4d0d3dc4"},
			ProgressHash:           "abc123",
			Met:                    "yes",
			DeclaredWait:           "later",
			TargetVault:            "private-personal",
			CreatedBy:              "recurring-task-creator",
			Recurring:              "daily",
			CreatedDate:            ptr("2026-12-23"),
			JobStartedAt:           ptr("2026-12-24T15:00:00+01:00"),
			TaskIdentifier:         "106E7496-187A-4753-B597-88FF17F084EC",
			RequiredDecision:       "none",
			WideReachDecision:      "none",
			LockCluster:            "nuke",
			LockJob:                "job-1",
			LockID:                 "lock-1",
			LockValidUntil:         "2026-12-24T16:00:00+01:00",
			LockKeys:               []string{"key-a"},
		}
	}

	It("writes the full row byte-for-byte like json.Marshal", func() {
		items := []vaultapi.TaskItem{
			fullItem(),
			{},
			{
				ID:     "id-quote",
				Title:  `quote " backslash \ newline` + "\n" + "tab\t<tag>&amp; é 中",
				Path:   "25 Tasks/Q.md",
				Goals:  []string{},
				Topics: nil,
				Cwd:    ptr(""),
				Target: ptr(""),
				OpenQuestions: []domain.OpenQuestion{
					{Index: 0, Text: `a "quoted" question`},
					{Index: 2, Text: "plain"},
				},
				UpdatedAt: timePtr(time.Date(2026, 12, 24, 15, 4, 5, 0, zone)),
				StopDate:  timePtr(time.Date(2026, 12, 24, 15, 4, 5, 500, time.UTC)),
			},
		}
		for _, item := range items {
			expected, err := json.Marshal(item)
			Expect(err).NotTo(HaveOccurred())
			body, ok := appendTaskRowJSON(nil, &item, nil)
			Expect(ok).To(BeTrue())
			Expect(string(body)).To(Equal(string(expected)))
		}
	})

	It("writes each single-field projection byte-for-byte like the projected map marshal", func() {
		item := fullItem()
		value := reflect.ValueOf(item)
		plan := planFor[vaultapi.TaskItem]()
		for _, field := range taskRowFieldList {
			selected := []projectionField{{name: field.name, index: field.index}}
			expected, err := json.Marshal(projectRowValue(value, selected))
			Expect(err).NotTo(HaveOccurred())
			body, ok := appendTaskRowJSON(nil, &item, selected)
			Expect(ok).To(BeTrue())
			Expect(string(body)).To(Equal(string(expected)))
		}
		Expect(len(taskRowFieldList)).To(Equal(len(plan.fields)))
	})

	It("writes a projection sorted by name byte-for-byte like the projected map marshal", func() {
		item := fullItem()
		value := reflect.ValueOf(item)
		fields := map[string]struct{}{
			"updated_at": {}, "title": {}, "id": {}, "goals": {}, "open_questions": {},
			"priority": {}, "defer_date": {}, "lock_keys": {}, "jira": {}, "running": {},
		}
		encodePlan := newRowEncodePlan(fields)
		expected, err := json.Marshal(projectRowValue(value, encodePlan.selected))
		Expect(err).NotTo(HaveOccurred())
		body, ok := appendTaskRowJSON(nil, &item, encodePlan.selectedSorted)
		Expect(ok).To(BeTrue())
		Expect(string(body)).To(Equal(string(expected)))
	})

	It("writes an archived task row byte-for-byte like json.Marshal", func() {
		archived := []vaultapi.TaskItem{
			{
				ID:            "11111111-2222-3333-4444-555555555555",
				Title:         "Beta",
				Path:          "25 Tasks/archive/2026/12/01/Beta.md",
				Status:        "in_progress",
				Phase:         "execution",
				PhaseSet:      true,
				Vault:         "private-personal",
				Goals:         []string{},
				Topics:        []string{},
				BlockedBy:     []string{},
				OpenQuestions: []domain.OpenQuestion{},
				UpdatedAt:     timePtr(at),
			},
			{
				ID:            "Beta",
				Title:         "Beta",
				Path:          "25 Tasks/archive/2026/12/01/Beta.md",
				Status:        "completed",
				CompletedDate: ptr("2026-12-01"),
				Vault:         "private-personal",
				Goals:         []string{},
				Topics:        []string{},
				BlockedBy:     []string{},
				OpenQuestions: []domain.OpenQuestion{},
				UpdatedAt:     timePtr(exportTime),
			},
		}
		fields := map[string]struct{}{
			"id": {}, "title": {}, "path": {}, "status": {}, "updated_at": {}, "vault": {},
		}
		plan := newRowEncodePlan(fields)
		for _, item := range archived {
			expected, err := json.Marshal(item)
			Expect(err).NotTo(HaveOccurred())
			body, ok := appendTaskRowJSON(nil, &item, nil)
			Expect(ok).To(BeTrue())
			Expect(string(body)).To(Equal(string(expected)))

			value := reflect.ValueOf(item)
			expectedProjected, err := json.Marshal(projectRowValue(value, plan.selected))
			Expect(err).NotTo(HaveOccurred())
			projected, ok := appendTaskRowJSON(nil, &item, plan.selectedSorted)
			Expect(ok).To(BeTrue())
			Expect(string(projected)).To(Equal(string(expectedProjected)))
		}
	})

	It("encodes every served field without the unknown-field fallback", func() {
		before := taskRowUnknownFieldEncodes.Load()
		item := fullItem()
		_, ok := appendTaskRowJSON(nil, &item, nil)
		Expect(ok).To(BeTrue())
		for _, field := range taskRowFieldList {
			selected := []projectionField{{name: field.name, index: field.index}}
			_, ok = appendTaskRowJSON(nil, &item, selected)
			Expect(ok).To(BeTrue())
		}
		Expect(taskRowUnknownFieldEncodes.Load()).To(Equal(before))
	})
})
