// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strings"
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

// fieldNames returns every JSON name one row type serves, sorted.
//
// A name outside this set is refused by parseFields, so a misspelling cannot
// silently yield a row missing the field the caller meant to read.
func fieldNames[T any]() []string {
	rt := reflect.TypeOf((*T)(nil)).Elem()
	names := make([]string, 0, rt.NumField())
	for i := 0; i < rt.NumField(); i++ {
		if name := jsonFieldName(rt.Field(i)); name != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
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
	served := make(map[string]struct{}, len(fieldNames[T]()))
	for _, name := range fieldNames[T]() {
		served[name] = struct{}{}
	}
	wanted := make(map[string]struct{}, len(raw))
	for _, value := range raw {
		for part := range strings.SplitSeq(value, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			if _, ok := served[part]; !ok {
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

// projectRows narrows every row to the named fields, preserving order.
func projectRows[T any](items []T, wanted map[string]struct{}) []any {
	out := make([]any, 0, len(items))
	for _, item := range items {
		out = append(out, projectRow(item, wanted))
	}
	return out
}

// projectRow narrows one row to the named fields.
//
// Only the named fields are copied, which is the point: the decode this exists to
// remove is proportional to the fields served.
func projectRow(item any, wanted map[string]struct{}) map[string]any {
	value := reflect.ValueOf(item)
	kind := value.Type()
	out := make(map[string]any, len(wanted))
	for i := 0; i < kind.NumField(); i++ {
		name := jsonFieldName(kind.Field(i))
		if name == "" {
			continue
		}
		if _, ok := wanted[name]; !ok {
			continue
		}
		out[name] = value.Field(i).Interface()
	}
	return out
}
