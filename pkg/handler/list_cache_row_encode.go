// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/bborbe/vault/pkg/domain"

	vaultapi "github.com/bborbe/vault-api/pkg"
)

// taskRowUnknownFieldEncodes counts the row fields encoded through the
// unknown-field fallback. Every served TaskItem field has its own encoder, so
// it stays zero; a test asserts that, which fails when a field is added to the
// row type without an encoder.
var taskRowUnknownFieldEncodes atomic.Int64

// taskRowField is one served TaskItem field as the row encoder writes it: its
// JSON name, whether its struct tag carries omitempty, and the struct field
// index the unknown-field fallback reads.
type taskRowField struct {
	name      string
	omitEmpty bool
	index     int
}

// taskRowFieldList mirrors vaultapi.TaskItem's json-tagged fields in struct
// order, resolved once from the type so the row encoder never walks the struct
// metadata per row.
var taskRowFieldList = buildTaskRowFieldList()

func buildTaskRowFieldList() []taskRowField {
	plan := planFor[vaultapi.TaskItem]()
	rt := reflect.TypeOf(vaultapi.TaskItem{})
	out := make([]taskRowField, 0, len(plan.fields))
	for _, field := range plan.fields {
		omitEmpty := false
		if field.index < rt.NumField() {
			omitEmpty = strings.Contains(rt.Field(field.index).Tag.Get("json"), ",omitempty")
		}
		out = append(out, taskRowField{name: field.name, omitEmpty: omitEmpty, index: field.index})
	}
	return out
}

// taskRowFieldEncoders maps each served TaskItem JSON name to its value writer.
// A name without an entry falls back to appendTaskRowUnknownField, so a field
// added to the row type is still served (only slower) until it gets an encoder.
var taskRowFieldEncoders = map[string]func([]byte, *vaultapi.TaskItem) ([]byte, bool){
	"id": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.ID), item.ID == ""
	},
	"task_identifier_previous": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.TaskIdentifierPrevious),
			item.TaskIdentifierPrevious == ""
	},
	"title": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.Title), item.Title == ""
	},
	"path": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.Path), item.Path == ""
	},
	"status": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.Status), item.Status == ""
	},
	"phase": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.Phase), item.Phase == ""
	},
	"task_type": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.TaskType), item.TaskType == ""
	},
	"short_id": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.ShortID), item.ShortID == ""
	},
	"stage": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.Stage), item.Stage == ""
	},
	"assignee": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.Assignee), item.Assignee == ""
	},
	"goals": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONStringSlice(buf, item.Goals)
	},
	"cluster": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONStringPtr(buf, item.Cluster)
	},
	"flag": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONBool(buf, item.Flag)
	},
	"flag_yaml": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONBool(buf, item.FlagYAML)
	},
	"running": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONBool(buf, item.Running)
	},
	"running_set": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONBool(buf, item.RunningSet)
	},
	"approved_at": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.ApprovedAt), item.ApprovedAt == ""
	},
	"approved_by": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.ApprovedBy), item.ApprovedBy == ""
	},
	"card_id": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.CardID), item.CardID == ""
	},
	"topics": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONStringSlice(buf, item.Topics)
	},
	"reapproved_at": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.ReapprovedAt), item.ReapprovedAt == ""
	},
	"manager_at_approval": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.ManagerAtApproval), item.ManagerAtApproval == ""
	},
	"repo": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.Repo), item.Repo == ""
	},
	"vault": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.Vault), item.Vault == ""
	},
	"current_job": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.CurrentJob), item.CurrentJob == ""
	},
	"pr_state": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.PRState), item.PRState == ""
	},
	"updated_at": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONTimePtr(buf, item.UpdatedAt)
	},
	"defer_date": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONTimePtr(buf, item.DeferDate)
	},
	"defer_date_raw": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.DeferDateRaw), item.DeferDateRaw == ""
	},
	"defer_date_invalid": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONBool(buf, item.DeferDateInvalid)
	},
	"completed_date": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONStringPtr(buf, item.CompletedDate)
	},
	"blocked_by": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONStringSlice(buf, item.BlockedBy)
	},
	"blocked_by_scalar": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONBool(buf, item.BlockedByScalar)
	},
	"blocked_by_raw": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.BlockedByRaw), item.BlockedByRaw == ""
	},
	"priority": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return strconv.AppendInt(buf, int64(item.Priority), 10), item.Priority == 0
	},
	"priority_set": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONBool(buf, item.PrioritySet)
	},
	"due_date": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONStringPtr(buf, item.DueDate)
	},
	"planned_date": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONStringPtr(buf, item.PlannedDate)
	},
	"claude_session_id": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONStringPtr(buf, item.ClaudeSessionID)
	},
	"claude_session_host": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.ClaudeSessionHost), item.ClaudeSessionHost == ""
	},
	"jira": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONStringPtr(buf, item.Jira)
	},
	"mode": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONStringPtr(buf, item.Mode)
	},
	"role": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONStringPtr(buf, item.Role)
	},
	"stopped": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONBool(buf, item.Stopped)
	},
	"stop_date": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONTimePtr(buf, item.StopDate)
	},
	"flag_set_by": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.FlagSetBy), item.FlagSetBy == ""
	},
	"flag_set_at": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONTimePtr(buf, item.FlagSetAt)
	},
	"open_questions": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONOpenQuestions(buf, item.OpenQuestions)
	},
	"phase_raw": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.PhaseRaw), item.PhaseRaw == ""
	},
	"phase_set": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONBool(buf, item.PhaseSet)
	},
	"degraded": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONBool(buf, item.Degraded)
	},
	"degraded_reason": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.DegradedReason), item.DegradedReason == ""
	},
	"cwd": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONStringPtr(buf, item.Cwd)
	},
	"managed_by": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONStringPtr(buf, item.ManagedBy)
	},
	"launcher": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONStringPtr(buf, item.Launcher)
	},
	"goal_loop": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONBool(buf, item.GoalLoop)
	},
	"target": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONStringPtr(buf, item.Target)
	},
	"shipping": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONBool(buf, item.Shipping)
	},
	"metrics_sessions": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONStringSlice(buf, item.MetricsSessions)
	},
	"progress_hash": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.ProgressHash), item.ProgressHash == ""
	},
	"met": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.Met), item.Met == ""
	},
	"declared_wait": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.DeclaredWait), item.DeclaredWait == ""
	},
	"target_vault": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.TargetVault), item.TargetVault == ""
	},
	"created_by": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.CreatedBy), item.CreatedBy == ""
	},
	"recurring": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.Recurring), item.Recurring == ""
	},
	"created_date": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONStringPtr(buf, item.CreatedDate)
	},
	"job_started_at": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONStringPtr(buf, item.JobStartedAt)
	},
	"task_identifier": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.TaskIdentifier), item.TaskIdentifier == ""
	},
	"required_decision": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.RequiredDecision), item.RequiredDecision == ""
	},
	"wide_reach_decision": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.WideReachDecision), item.WideReachDecision == ""
	},
	"lock_cluster": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.LockCluster), item.LockCluster == ""
	},
	"lock_job": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.LockJob), item.LockJob == ""
	},
	"lock_id": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.LockID), item.LockID == ""
	},
	"lock_valid_until": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONString(buf, item.LockValidUntil), item.LockValidUntil == ""
	},
	"lock_keys": func(buf []byte, item *vaultapi.TaskItem) ([]byte, bool) {
		return appendJSONStringSlice(buf, item.LockKeys)
	},
}

// appendTaskRowJSON appends one task row's JSON object to buf. A nil selected
// list writes the full row in struct order, honouring omitempty; a selected
// list writes only those fields, in the order given (the caller sorts them by
// name, the order a map marshal serves them in). The bytes are the same
// encoding/json.Marshal produces for the full TaskItem or for the projected
// map[string]any of the selected fields, written directly so a row encode
// allocates neither the projected map nor a marshal buffer it then clones.
func appendTaskRowJSON(
	buf []byte,
	item *vaultapi.TaskItem,
	selected []projectionField,
) ([]byte, bool) {
	buf = append(buf, '{')
	first := true
	if selected == nil {
		for _, field := range taskRowFieldList {
			start := len(buf)
			if !first {
				buf = append(buf, ',')
			}
			buf = appendTaskRowFieldName(buf, field.name)
			var empty, ok bool
			buf, empty, ok = appendTaskRowFieldValue(buf, field.name, item)
			if !ok {
				return nil, false
			}
			if field.omitEmpty && empty {
				buf = buf[:start]
				continue
			}
			first = false
		}
		return append(buf, '}'), true
	}
	for _, field := range selected {
		if !first {
			buf = append(buf, ',')
		}
		buf = appendTaskRowFieldName(buf, field.name)
		var ok bool
		buf, _, ok = appendTaskRowFieldValue(buf, field.name, item)
		if !ok {
			return nil, false
		}
		first = false
	}
	return append(buf, '}'), true
}

func appendTaskRowFieldName(buf []byte, name string) []byte {
	buf = append(buf, '"')
	buf = append(buf, name...)
	return append(buf, '"', ':')
}

// appendTaskRowFieldValue appends one field's JSON value and reports whether
// the value is empty on encoding/json's omitempty terms (empty string, false,
// nil pointer, zero-length slice) and whether the field could be encoded.
func appendTaskRowFieldValue(
	buf []byte,
	name string,
	item *vaultapi.TaskItem,
) ([]byte, bool, bool) {
	if encode, ok := taskRowFieldEncoders[name]; ok {
		buf, empty := encode(buf, item)
		return buf, empty, true
	}
	return appendTaskRowUnknownField(buf, name, item)
}

// appendTaskRowUnknownField encodes a TaskItem field this encoder does not
// name yet through encoding/json, so a field added to the row type is still
// served (only slower) until it gets its own encoder. A test asserts no served
// field reaches this fallback.
func appendTaskRowUnknownField(
	buf []byte,
	name string,
	item *vaultapi.TaskItem,
) ([]byte, bool, bool) {
	taskRowUnknownFieldEncodes.Add(1)
	value := reflect.ValueOf(item).Elem()
	for _, field := range taskRowFieldList {
		if field.name != name {
			continue
		}
		raw, err := json.Marshal(value.Field(field.index).Interface())
		if err != nil {
			return nil, false, false
		}
		return append(buf, raw...), false, true
	}
	return nil, false, false
}

// appendJSONString appends s as a JSON string. A string whose bytes are all
// printable ASCII outside the HTML-escaped and JSON-escaped set is written
// verbatim; anything else goes through encoding/json so the escaping stays
// byte-for-byte what json.Marshal produces.
func appendJSONString(buf []byte, s string) []byte {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c > 0x7e || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			raw, err := json.Marshal(s)
			if err != nil {
				return append(buf, "null"...)
			}
			return append(buf, raw...)
		}
	}
	buf = append(buf, '"')
	buf = append(buf, s...)
	return append(buf, '"')
}

func appendJSONStringPtr(buf []byte, s *string) ([]byte, bool) {
	if s == nil {
		return append(buf, "null"...), true
	}
	// A non-nil pointer is never empty on encoding/json's omitempty terms, even
	// when it points at an empty string: it is served as "".
	return appendJSONString(buf, *s), false
}

func appendJSONStringSlice(buf []byte, items []string) ([]byte, bool) {
	if items == nil {
		return append(buf, "null"...), true
	}
	buf = append(buf, '[')
	for i, item := range items {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = appendJSONString(buf, item)
	}
	return append(buf, ']'), len(items) == 0
}

func appendJSONBool(buf []byte, value bool) ([]byte, bool) {
	if value {
		return append(buf, "true"...), false
	}
	return append(buf, "false"...), true
}

// appendJSONTimePtr appends *time.Time the way encoding/json serves it: null
// when nil, otherwise a quoted RFC3339Nano timestamp. A year outside the range
// time.Time.MarshalJSON accepts falls back to that method so the bytes stay
// identical.
func appendJSONTimePtr(buf []byte, t *time.Time) ([]byte, bool) {
	if t == nil {
		return append(buf, "null"...), true
	}
	return appendJSONTime(buf, *t), false
}

func appendJSONTime(buf []byte, t time.Time) []byte {
	if t.Year() < 0 || t.Year() > 9999 {
		raw, err := t.MarshalJSON()
		if err != nil {
			return append(buf, "null"...)
		}
		return append(buf, raw...)
	}
	buf = append(buf, '"')
	buf = t.AppendFormat(buf, time.RFC3339Nano)
	return append(buf, '"')
}

func appendJSONOpenQuestions(
	buf []byte,
	questions []domain.OpenQuestion,
) ([]byte, bool) {
	if questions == nil {
		return append(buf, "null"...), true
	}
	buf = append(buf, '[')
	for i, question := range questions {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, `{"index":`...)
		buf = strconv.AppendInt(buf, int64(question.Index), 10)
		buf = append(buf, `,"text":`...)
		buf = appendJSONString(buf, question.Text)
		buf = append(buf, '}')
	}
	return append(buf, ']'), len(questions) == 0
}
