// SPDX-License-Identifier: AGPL-3.0-or-later

package bus

import (
	"fmt"
	"testing"
	"time"
)

func TestAllowSTUNEvictsExpiredEntries(t *testing.T) {
	u := &UDPConn{stunRate: make(map[string]*stunRateState)}
	expired := time.Now().Add(-time.Second)
	for i := 0; i < stunRateCap; i++ {
		u.stunRate[fmt.Sprintf("192.0.2.%d", i)] = &stunRateState{count: 1, reset: expired}
	}
	if !u.allowSTUN("198.51.100.1") {
		t.Fatal("allowSTUN refused fresh IP when all existing entries were expired")
	}
	if len(u.stunRate) != 1 {
		t.Fatalf("expected expired entries evicted leaving 1 entry, got %d", len(u.stunRate))
	}
}
