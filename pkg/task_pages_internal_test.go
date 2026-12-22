// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("classifyExportEntry", func() {
	It("captures a top-level markdown page of the tasks dir", func() {
		name, isCapture, isNested := classifyExportEntry("/25 Tasks/Alpha.md", "25 Tasks")
		Expect(isCapture).To(BeTrue())
		Expect(isNested).To(BeFalse())
		Expect(name).To(Equal("Alpha"))
	})

	It("skips nested files and non-markdown files under the tasks dir", func() {
		_, isCapture, isNested := classifyExportEntry("/25 Tasks/sub/Alpha.md", "25 Tasks")
		Expect(isCapture).To(BeFalse())
		Expect(isNested).To(BeTrue())

		_, isCapture, isNested = classifyExportEntry("/25 Tasks/notes.txt", "25 Tasks")
		Expect(isCapture).To(BeFalse())
		Expect(isNested).To(BeTrue())
	})

	It("leaves other page directories to the disk extraction", func() {
		_, isCapture, isNested := classifyExportEntry("/24 Goals/Some Goal.md", "25 Tasks")
		Expect(isCapture).To(BeFalse())
		Expect(isNested).To(BeFalse())
	})

	It("captures nothing when no capture dir is configured", func() {
		_, isCapture, isNested := classifyExportEntry("/25 Tasks/Alpha.md", "")
		Expect(isCapture).To(BeFalse())
		Expect(isNested).To(BeFalse())
	})
})

var _ = Describe("taskPageSet", func() {
	It("orders names like os.ReadDir lists the files, .md suffix included", func() {
		set := newTaskPageSet(time.Now())
		set.addParsed(parsedExportPage{name: "a"})
		set.addParsed(parsedExportPage{name: "a!"})
		set.addParsed(parsedExportPage{name: "a b"})
		set.finish()
		// os.ReadDir sorts full file names: "a b.md" (space) < "a!.md" (!) <
		// "a.md" (.). Sorting the bare names instead would put "a" first.
		names := make([]string, 0, len(set.pages))
		for _, page := range set.pages {
			names = append(names, page.name)
		}
		Expect(names).To(Equal([]string{"a b", "a!", "a"}))
	})
})
