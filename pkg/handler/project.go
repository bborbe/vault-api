// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync"
)

// fieldsFilter is the query parameter that narrows each row to the named JSON
// fields.
//
// A list projection serves every field of every row, and the consumers that build
// an INDEX from a list read six or seven of the nineteen a task row carries. The
// payload is the decode cost, so a caller that names the fields it reads stops
// paying for the rest.
//
// It is a projection, never a filter: the row SET is untouched, so a caller
// cannot silently lose a row by naming fewer fields. Only the shape changes.
const fieldsFilter = "fields"

// projectionField is one served JSON name and the struct field index it reads.
type projectionField struct {
	name  string
	index int
}

// projectionPlan is the served field set of one row type, resolved once from its
// struct tags. Reading the tags per row was the hot cost the projection exists to
// avoid: a task row carries ~60 fields, so a list re-walked 60 reflect fields per
// row on every request.
type projectionPlan struct {
	fields []projectionField
	byName map[string]int
}

// projectionPlans caches one plan per row type, keyed by reflect.Type.
var projectionPlans sync.Map

// planForType returns the cached projection plan for rt, building it on first
// use. A row type's JSON tags never change at runtime, so one plan is shared by
// every request.
func planForType(rt reflect.Type) *projectionPlan {
	if cached, ok := projectionPlans.Load(rt); ok {
		if plan, ok := cached.(*projectionPlan); ok {
			return plan
		}
	}
	plan := &projectionPlan{
		fields: make([]projectionField, 0, rt.NumField()),
		byName: make(map[string]int, rt.NumField()),
	}
	for i := 0; i < rt.NumField(); i++ {
		name := jsonFieldName(rt.Field(i))
		if name == "" {
			continue
		}
		plan.byName[name] = len(plan.fields)
		plan.fields = append(plan.fields, projectionField{name: name, index: i})
	}
	actual, loaded := projectionPlans.LoadOrStore(rt, plan)
	if loaded {
		if existing, ok := actual.(*projectionPlan); ok {
			return existing
		}
	}
	return plan
}

// planFor is planForType for one row type parameter.
func planFor[T any]() *projectionPlan {
	return planForType(reflect.TypeOf((*T)(nil)).Elem())
}

// jsonFieldName is the name one struct field is served under, or "" when it is
// not served at all.
func jsonFieldName(field reflect.StructField) string {
	tag := field.Tag.Get("json")
	if tag == "-" {
		return ""
	}
	name := strings.Split(tag, ",")[0]
	if name == "" {
		return field.Name
	}
	return name
}

// parseFields reads the `fields` projection for one list request.
//
// A nil result means "not asked for", which every caller answers with the full
// row. An unknown name is refused rather than dropped: a caller who believes it
// asked for a field it did not get would read the absence as an empty value.
func parseFields[T any](w http.ResponseWriter, query url.Values) (map[string]struct{}, bool) {
	raw, present := query[fieldsFilter]
	if !present {
		return nil, true
	}
	plan := planFor[T]()
	wanted := make(map[string]struct{}, len(raw))
	for _, value := range raw {
		for part := range strings.SplitSeq(value, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			if _, ok := plan.byName[part]; !ok {
				writeJSON(w, http.StatusBadRequest, map[string]string{
					"error":  "unknown_field",
					"field":  part,
					"reason": "a projection must name fields this list serves; omit the parameter to receive every field",
				})
				return nil, false
			}
			wanted[part] = struct{}{}
		}
	}
	// `?fields=` and `?fields=,,` reach here with nothing wanted. Serving every
	// row as `{}` would read as "these rows carry no data" rather than "you asked
	// for nothing", so it is refused, matching the empty-value rule the filter
	// parameters already follow.
	if len(wanted) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error":  "invalid_filter",
			"filter": fieldsFilter,
			"reason": "a projection must name at least one field; omit the parameter to receive every field",
		})
		return nil, false
	}
	return wanted, true
}

// selectedProjectionFields resolves the served fields named by wanted once, so
// a caller encoding many rows reuses one plan instead of walking the struct
// metadata per row.
func selectedProjectionFields[T any](wanted map[string]struct{}) []projectionField {
	plan := planFor[T]()
	selected := make([]projectionField, 0, len(wanted))
	for _, field := range plan.fields {
		if _, ok := wanted[field.name]; ok {
			selected = append(selected, field)
		}
	}
	return selected
}

// projectRows narrows every row to the named fields, preserving order.
//
// The field plan is resolved once per request and reused for every row, and the
// row value is read through the slice element rather than copied into an
// interface, so a list no longer walks the struct metadata per row.
func projectRows[T any](items []T, wanted map[string]struct{}) []any {
	selected := selectedProjectionFields[T](wanted)
	out := make([]any, 0, len(items))
	values := reflect.ValueOf(items)
	for i := 0; i < len(items); i++ {
		out = append(out, projectRowValue(values.Index(i), selected))
	}
	return out
}

// projectRowValue narrows one row to the selected fields.
//
// Only the named fields are copied, which is the point: the decode this exists to
// remove is proportional to the fields served.
func projectRowValue(value reflect.Value, selected []projectionField) map[string]any {
	out := make(map[string]any, len(selected))
	for _, field := range selected {
		out[field.name] = value.Field(field.index).Interface()
	}
	return out
}
