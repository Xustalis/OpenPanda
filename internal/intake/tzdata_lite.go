// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build lite

package intake

// A lite build deliberately does not embed the tz database: the ~450KB it
// costs is the whole point of the reduced-footprint variant. time.LoadLocation
// then resolves through the host's zoneinfo, and a TZID the host cannot
// resolve falls back to the feed zone — the same path an unresolvable TZID
// already takes (see parseICSTimeIn).
