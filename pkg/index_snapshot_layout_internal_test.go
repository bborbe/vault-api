// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"reflect"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("snapshot layout", func() {
	type row struct {
		ID string
		At *time.Time
	}
	type body struct {
		Rows []row
	}
	base := layoutOf(reflect.TypeFor[body]())

	It("is stable for one shape", func() {
		Expect(layoutOf(reflect.TypeFor[body]())).To(Equal(base))
		Expect(SnapshotLayout()).To(Equal(SnapshotLayout()))
		Expect(SnapshotLayout()).To(HaveLen(16))
	})

	// The variants are declared with the same type names on purpose: only the
	// shape may tell them apart.
	It("changes when a nested row gains a field", func() {
		type row struct {
			ID    string
			At    *time.Time
			Extra string
		}
		type body struct {
			Rows []row
		}
		Expect(layoutOf(reflect.TypeFor[body]())).NotTo(Equal(base))
	})

	It("changes when a nested row loses a field", func() {
		type row struct {
			ID string
		}
		type body struct {
			Rows []row
		}
		Expect(layoutOf(reflect.TypeFor[body]())).NotTo(Equal(base))
	})

	It("changes when a nested field is retyped", func() {
		type row struct {
			ID int
			At *time.Time
		}
		type body struct {
			Rows []row
		}
		Expect(layoutOf(reflect.TypeFor[body]())).NotTo(Equal(base))
	})

	It("changes when a nested field is renamed", func() {
		type row struct {
			Key string
			At  *time.Time
		}
		type body struct {
			Rows []row
		}
		Expect(layoutOf(reflect.TypeFor[body]())).NotTo(Equal(base))
	})

	It("ignores unexported fields, which gob never writes", func() {
		type row struct {
			ID     string
			At     *time.Time
			cached string //nolint:unused // its presence is what the spec exercises
		}
		type body struct {
			Rows []row
		}
		Expect(layoutOf(reflect.TypeFor[body]())).To(Equal(base))
	})

	It("covers the persisted rows", func() {
		without := layoutOf(reflect.TypeFor[IndexSnapshotHeader]())
		Expect(SnapshotLayout()).NotTo(Equal(without))
	})
})

var _ = Describe("adopt", func() {
	It("refuses the replacement when a write reached the served index meanwhile", func() {
		served := NewIndex(Config{VaultName: "v"}, NewNoopMetrics())
		served.staleBuild = "older"
		served.tasks = []TaskItem{{ID: "written"}}
		served.generation = 7
		replacement := NewIndex(Config{VaultName: "v"}, NewNoopMetrics())

		Expect(served.adopt(replacement, 6)).To(BeFalse())
		Expect(served.tasks).To(HaveLen(1))
		Expect(served.StaleBuild()).To(Equal("older"))

		Expect(served.adopt(replacement, 7)).To(BeTrue())
		Expect(served.tasks).To(BeEmpty())
		Expect(served.StaleBuild()).To(BeEmpty())
	})
})
