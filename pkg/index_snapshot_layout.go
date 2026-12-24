// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"crypto/sha256"
	"encoding"
	"encoding/gob"
	"encoding/hex"
	"fmt"
	"reflect"
	"strings"
	"sync"
)

// SnapshotLayout identifies the shape of a persisted index: every field name and
// type reachable from the header and the body. It is derived from the types
// themselves, so a field that is added, removed, renamed or retyped invalidates
// every existing snapshot without anyone remembering to bump a version. That
// includes the row fields declared in vault-cli, which change with a dependency
// update and no edit in this repository.
//
// It says nothing about how the values were computed. That is what
// IndexSnapshotHeader.Build is for.
func SnapshotLayout() string {
	return snapshotLayout()
}

var snapshotLayout = sync.OnceValue(func() string {
	return layoutOf(
		reflect.TypeFor[IndexSnapshotHeader](),
		reflect.TypeFor[IndexSnapshotBody](),
	)
})

// layoutOf hashes the shape of the given types.
func layoutOf(types ...reflect.Type) string {
	var b strings.Builder
	seen := map[reflect.Type]struct{}{}
	for _, t := range types {
		describeType(&b, t, seen)
		b.WriteByte('\n')
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:8])
}

var opaqueInterfaces = []reflect.Type{
	reflect.TypeFor[gob.GobEncoder](),
	reflect.TypeFor[encoding.BinaryMarshaler](),
}

// describeType writes the parts of a type gob encodes. A type that encodes itself
// (time.Time) is written by name only: its fields are not what lands on disk.
// Unexported fields are skipped for the same reason.
func describeType(b *strings.Builder, t reflect.Type, seen map[reflect.Type]struct{}) {
	for _, opaque := range opaqueInterfaces {
		if t.Implements(opaque) || reflect.PointerTo(t).Implements(opaque) {
			b.WriteString(t.String())
			return
		}
	}
	switch t.Kind() {
	case reflect.Pointer:
		b.WriteByte('*')
		describeType(b, t.Elem(), seen)
	case reflect.Slice:
		b.WriteString("[]")
		describeType(b, t.Elem(), seen)
	case reflect.Array:
		fmt.Fprintf(b, "[%d]", t.Len())
		describeType(b, t.Elem(), seen)
	case reflect.Map:
		b.WriteString("map[")
		describeType(b, t.Key(), seen)
		b.WriteByte(']')
		describeType(b, t.Elem(), seen)
	case reflect.Struct:
		b.WriteString(t.String())
		if _, ok := seen[t]; ok {
			return
		}
		seen[t] = struct{}{}
		b.WriteByte('{')
		for n := 0; n < t.NumField(); n++ {
			field := t.Field(n)
			if !field.IsExported() {
				continue
			}
			b.WriteString(field.Name)
			b.WriteByte(' ')
			describeType(b, field.Type, seen)
			b.WriteByte(';')
		}
		b.WriteByte('}')
	default:
		b.WriteString(t.Kind().String())
	}
}
