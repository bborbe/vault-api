// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	libtime "github.com/bborbe/time"
)

func TestValidateLockConfig(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		wantErr bool
	}{
		{name: "zero", timeout: 0, wantErr: true},
		{name: "negative", timeout: -time.Second, wantErr: true},
		{name: "sixty seconds", timeout: 60 * time.Second, wantErr: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := &application{LockTimeout: libtime.Duration(tc.timeout)}
			err := app.validateLockConfig(ctx)
			if tc.wantErr && err == nil {
				t.Fatalf("expected an error for timeout %s", tc.timeout)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error for timeout %s: %v", tc.timeout, err)
			}
		})
	}
}

// TestLockClientNotInWriteStallTracker guards the requirement that the lock
// client is built without the shared write-stall tracker: a take or release
// lasting up to the lock timeout must never count as a stalled round-trip.
func TestLockClientNotInWriteStallTracker(t *testing.T) {
	raw, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	const marker = "func (a *application) lockClient"
	start := strings.Index(string(raw), marker)
	if start < 0 {
		t.Fatalf("main.go has no %q", marker)
	}
	body := string(raw)[start:]
	if end := strings.Index(body[len(marker):], "\nfunc "); end >= 0 {
		body = body[:len(marker)+end]
	}
	if strings.Contains(body, "gitRestOptions") {
		t.Fatalf("lockClient must not attach gitRestOptions (write-stall tracker)")
	}
}
