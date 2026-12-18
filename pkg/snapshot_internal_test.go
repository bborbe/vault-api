// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"os/exec"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("waitArchive", func() {
	It("drains the rest of stdout so the writer is not left blocked on a full pipe", func() {
		// The tar reader stops at the end-of-archive marker while git still writes
		// the trailer padding. A writer with more output than the pipe buffer
		// blocks in write() until that remaining stream is read, and Wait blocks
		// for the writer to exit. waitArchive must drain stdout before waiting or
		// both sides wait forever (observed 2026-12-18 on the 37k-page vault).
		cmd := exec.Command("sh", "-c", "head -c 1048576 /dev/zero")
		stdout, err := cmd.StdoutPipe()
		Expect(err).To(BeNil())
		Expect(cmd.Start()).To(Succeed())

		// Stop reading early, the way the tar reader does at the marker.
		buf := make([]byte, 512)
		_, err = stdout.Read(buf)
		Expect(err).To(BeNil())

		done := make(chan error, 1)
		go func() { done <- waitArchive(cmd, stdout) }()
		Eventually(done, 5*time.Second).Should(Receive(BeNil()))
	})
})
