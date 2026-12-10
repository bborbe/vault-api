// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"net/http"
	"strconv"
	"sync/atomic"
	"time"
)

// BootRetryAfter is the Retry-After a caller is told to wait while the
// process is still building its first index.
const BootRetryAfter = 5 * time.Second

// StartingStatus is the machine-readable status every gated request answers
// with until the first index is published. A caller reads it to tell a booting
// vault-api from one that is down.
const StartingStatus = "starting"

// BootGate is the HTTP handler a process serves from its first second. Until
// Open hands it the real handler it answers /healthz with 200 — the process is
// alive — and every other path, /readiness included, with 503
// {"status":"starting"} plus Retry-After. Once open it delegates everything.
type BootGate struct {
	next atomic.Pointer[http.Handler]
}

// NewBootGate returns a closed gate.
func NewBootGate() *BootGate {
	return &BootGate{}
}

// Open installs the real handler; every later request is served by it.
func (g *BootGate) Open(next http.Handler) {
	g.next.Store(&next)
}

// ServeHTTP delegates once open, and answers the boot responses until then.
func (g *BootGate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if next := g.next.Load(); next != nil {
		(*next).ServeHTTP(w, r)
		return
	}
	if r.URL.Path == "/healthz" {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK"))
		return
	}
	w.Header().Set("Retry-After", strconv.Itoa(int(BootRetryAfter.Seconds())))
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": StartingStatus})
}
