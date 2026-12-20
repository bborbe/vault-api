// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package vaultapi

import (
	"os"
	"regexp"
	"sync"
	"time"
)

// zoneLessDeferLayouts are the zone-less ISO datetime shapes a defer_date can
// carry — Obsidian's Properties editor writes the "T" separator with no offset
// ("2026-12-19T06:00:00"). Go's time.Parse accepts a fractional second after
// the seconds field even when the layout omits it, so one layout covers both
// "06:00:00" and "06:00:00.520437".
var zoneLessDeferLayouts = []string{
	"2006-01-02T15:04:05",
	"2006-01-02T15:04",
}

// zoneLessDeferPattern matches a zone-less ISO datetime: the "T" separator
// with a time of day and no trailing "Z" or numeric offset.
var zoneLessDeferPattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}(:\d{2}(\.\d+)?)?$`)

// hostLocation returns the machine's wall-clock timezone.
//
// It deliberately does not read time.Local: github.com/bborbe/service's
// service.Main sets time.Local = time.UTC at startup, so inside vault-api
// time.Local is UTC. A zone-less defer_date is the operator's wall clock, so it
// resolves against the host zone instead: TZ when set, else /etc/localtime.
//
// A package variable so tests can pin the host zone.
var hostLocation = sync.OnceValue(loadHostLocation)

func loadHostLocation() *time.Location {
	if tz := os.Getenv("TZ"); tz != "" {
		if loc, err := time.LoadLocation(tz); err == nil {
			return loc
		}
	}
	if data, err := os.ReadFile("/etc/localtime"); err == nil {
		if loc, err := time.LoadLocationFromTZData("Local", data); err == nil {
			return loc
		}
	}
	return time.Local
}

// isZoneLessDeferDate reports whether raw is a zone-less ISO datetime.
func isZoneLessDeferDate(raw string) bool {
	return zoneLessDeferPattern.MatchString(raw)
}

// parseZoneLessDeferDate parses a zone-less ISO datetime in loc. Nil when raw
// matches neither layout.
func parseZoneLessDeferDate(raw string, loc *time.Location) *time.Time {
	for _, layout := range zoneLessDeferLayouts {
		if t, err := time.ParseInLocation(layout, raw, loc); err == nil {
			return &t
		}
	}
	return nil
}
