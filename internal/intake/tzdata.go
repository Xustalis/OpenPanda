// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !lite

package intake

// Embedded tz database: time.LoadLocation resolves through $GOROOT/lib/time or
// the system zoneinfo, and a static binary on a bare host has neither —
// TZID-qualified DTSTARTs would then always take the fallback zone. ~450KB
// once, for RFC 5545 calendar correctness on such hosts.
//
// Reduced-footprint `-tags lite` builds skip it: the binary stays small and a
// TZID that the host cannot resolve falls back to the feed zone, which is the
// same path an unresolvable TZID already takes.
import _ "time/tzdata"
